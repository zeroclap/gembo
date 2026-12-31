package okx

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
)

// What a key is, what its account holds and what moved (issue #374). Every call
// is a GET. The replies are read here and not by CCXT, which gives amounts as
// floats.

// recordPage is the most rows OKX's asset records return for one request.
const recordPage = 100

// data decodes the rows of an OKX reply.
func data[T any](raw any, err error) ([]T, error) {
	reply, err := base.DecodeReply[struct {
		Code base.Text    `json:"code"`
		Data base.List[T] `json:"data"`
	}](raw, err)
	if err != nil {
		return nil, err
	}
	if reply.Code != "0" {
		return nil, fmt.Errorf("okx: code %s", reply.Code)
	}
	return reply.Data.All()
}

type assetCall = func(args ...any) <-chan ccxt.AsyncResult[any]

// asset waits its turn and reads the rows of an asset call.
func asset[T any](ctx context.Context, call assetCall, params map[string]any) ([]T, error) {
	if err := pacer.Wait(ctx); err != nil {
		return nil, err
	}
	res := <-call(params)
	return data[T](res.Value, res.Err)
}

// InspectKey reads GET /api/v5/account/config. OKX documents that only a key
// with a permission of its own may move funds between accounts, and a key's list
// of permissions does not name one: so whether a key may is not known, unless it
// can only read. When it expires is not stated either.
func (c *Client) InspectKey(ctx context.Context) (domain.KeyInfo, error) {
	fail := func(err error) (domain.KeyInfo, error) {
		return domain.KeyInfo{}, fmt.Errorf("okx inspect key: %w", err)
	}
	if err := pacer.Wait(ctx); err != nil {
		return fail(err)
	}
	res := <-c.api.PrivateGetAccountConfig()
	rows, err := data[struct {
		UID     string `json:"uid"`
		MainUID string `json:"mainUid"`
		Perm    string `json:"perm"`
		IP      string `json:"ip"`
	}](res.Raw, res.Err)
	if err == nil && (len(rows) != 1 || rows[0].UID == "" || rows[0].Perm == "") {
		err = fmt.Errorf("%w: the account or its permissions", base.ErrUnreadableReply)
	}
	if err != nil {
		return fail(err)
	}
	r := rows[0]
	var perms []string
	for _, p := range strings.Split(r.Perm, ",") {
		if p = strings.TrimSpace(p); p != "" {
			perms = append(perms, p)
		}
	}
	slices.Sort(perms)
	has := func(names ...string) *bool {
		ok := slices.ContainsFunc(names, func(n string) bool { return slices.Contains(perms, n) })
		return &ok
	}
	yes := true
	info := domain.KeyInfo{
		AccountUID: r.UID, Read: &yes, Trade: has("trade"), Withdraw: has("withdraw"), Permissions: perms,
	}
	switch {
	case *has("transfer"):
		info.MoveWallets, info.MoveAccounts = &yes, &yes
	case len(perms) == 1 && perms[0] == "read_only":
		no := false
		info.MoveWallets, info.MoveAccounts = &no, &no
	}
	switch r.MainUID {
	case "":
	case r.UID:
		info.Kind = domain.VenueAccountMaster
	default:
		info.Kind, info.ParentUID = domain.VenueAccountSub, r.MainUID
	}
	restricted := strings.TrimSpace(r.IP) != ""
	info.IPRestricted = &restricted
	return info, nil
}

// Wallets reads the funding and the trading account.
func (c *Client) Wallets(ctx context.Context) []domain.Wallet {
	funding, fundingErr := c.fundingWallet(ctx)
	trading, tradingErr := c.tradingWallet(ctx)
	return []domain.Wallet{
		base.ReadWallet(domain.WalletFunding, funding, fundingErr),
		base.ReadWallet(domain.WalletTrading, trading, tradingErr),
	}
}

func (c *Client) fundingWallet(ctx context.Context) ([]domain.WalletAmount, error) {
	rows, err := asset[struct {
		Coin  string    `json:"ccy"`
		Total base.Text `json:"bal"`
		Free  base.Text `json:"availBal"`
	}](ctx, c.api.PrivateGetAssetBalances, nil)
	if err != nil {
		return nil, err
	}
	out := make([]domain.WalletAmount, 0, len(rows))
	for _, b := range rows {
		total, err := base.Amount(b.Total)
		if err != nil {
			return nil, err
		}
		free, err := b.Free.Dec()
		if err != nil {
			return nil, err
		}
		out = append(out, domain.WalletAmount{Coin: b.Coin, Total: total, Free: free})
	}
	return out, nil
}

// tradingWallet leaves the unrealized P&L out, as the other venues' wallet
// balances do. The margin of an isolated position is held apart from the cash
// balance and belongs to the wallet all the same.
func (c *Client) tradingWallet(ctx context.Context) ([]domain.WalletAmount, error) {
	if err := pacer.Wait(ctx); err != nil {
		return nil, err
	}
	res := <-c.api.PrivateGetAccountBalance()
	accounts, err := data[struct {
		Details base.List[struct {
			Coin     string    `json:"ccy"`
			Cash     base.Text `json:"cashBal"`
			Isolated base.Text `json:"isoEq"`
			IsoUPL   base.Text `json:"isoUpl"`
		}] `json:"details"`
	}](res.Raw, res.Err)
	if err != nil {
		return nil, err
	}
	var out []domain.WalletAmount
	for _, a := range accounts {
		details, err := a.Details.All()
		if err != nil {
			return nil, err
		}
		for _, b := range details {
			total, err := base.Amount(b.Cash)
			if err != nil {
				return nil, err
			}
			var isolated, upl decimal.NullDecimal
			if err := base.Figures(base.Figure{Of: b.Isolated, To: &isolated}, base.Figure{Of: b.IsoUPL, To: &upl}); err != nil {
				return nil, err
			}
			out = append(out, domain.WalletAmount{Coin: b.Coin, Total: total.Add(isolated.Decimal).Sub(upl.Decimal)})
		}
	}
	if len(out) == 0 {
		return out, nil
	}
	// How much may leave is a call of its own. Without it the amount is unknown,
	// and the balance is still good.
	if err := pacer.Wait(ctx); err != nil {
		return nil, err
	}
	max := <-c.api.PrivateGetAccountMaxWithdrawal()
	limits, err := data[struct {
		Coin string    `json:"ccy"`
		Max  base.Text `json:"maxWd"`
	}](max.Raw, max.Err)
	if err != nil {
		c.logger.Debug("read transferable amounts", "error", base.ReadProblem(err))
	}
	for _, l := range limits {
		for i := range out {
			if d, err := l.Max.Dec(); err == nil && out[i].Coin == l.Coin {
				out[i].Free = d
			}
		}
	}
	return out, nil
}

// Networks reads GET /api/v5/asset/currencies.
func (c *Client) Networks(ctx context.Context, coins []string) ([]domain.CoinNetwork, error) {
	params := map[string]any{}
	if len(coins) > 0 {
		params["ccy"] = strings.Join(coins, ",")
	}
	rows, err := asset[struct {
		Coin     string    `json:"ccy"`
		Chain    string    `json:"chain"`
		Contract string    `json:"ctAddr"`
		Deposit  bool      `json:"canDep"`
		Withdraw bool      `json:"canWd"`
		Fee      base.Text `json:"fee"`
		MinFee   base.Text `json:"minFee"` // the name before fee
		FeeRate  base.Text `json:"burningFeeRate"`
		Min      base.Text `json:"minWd"`
		Max      base.Text `json:"maxWd"`
		DepMin   base.Text `json:"minDep"`
		Tag      bool      `json:"needTag"`
	}](ctx, c.api.PrivateGetAssetCurrencies, params)
	if err != nil {
		return nil, fmt.Errorf("okx networks: %w", err)
	}
	out := make([]domain.CoinNetwork, 0, len(rows))
	unread := 0
	for _, r := range rows {
		n := domain.CoinNetwork{Coin: r.Coin, Chain: r.Chain, Contract: r.Contract, Deposit: r.Deposit, Withdraw: r.Withdraw, NeedsTag: r.Tag}
		if err := base.Figures(base.Figure{Of: base.Text(base.FirstNonEmpty(string(r.Fee), string(r.MinFee))), To: &n.WithdrawFee},
			base.Figure{Of: r.FeeRate, To: &n.WithdrawFeeRate}, base.Figure{Of: r.Min, To: &n.WithdrawMin},
			base.Figure{Of: r.Max, To: &n.WithdrawMax}, base.Figure{Of: r.DepMin, To: &n.DepositMin}); err != nil {
			unread++
			continue
		}
		out = append(out, n)
	}
	if unread > 0 {
		c.logger.Warn("networks: chains left out, their figures could not be read", "count", unread)
	}
	return out, nil
}

// Types of the funding account's bills that are read.
var (
	walletBills  = map[string]bool{"130": true, "131": true}                       // from and to the trading account
	accountBills = map[string]bool{"20": true, "21": true, "22": true, "23": true} // between master and sub-accounts
)

// Movements reads the funding account's records of a kind, which OKX keeps for a
// month.
func (c *Client) Movements(ctx context.Context, q base.MovementQuery) ([]domain.Movement, error) {
	var out []domain.Movement
	var err error
	bills := func(types map[string]bool) {
		for _, t := range sortedKeys(types) {
			var got []domain.Movement
			got, err = readRecords(ctx, q, c.api.PrivateGetAssetBills, map[string]any{"type": t},
				func(r assetBill) (domain.Movement, error) { return r.movement(q.Kind) })
			if err != nil {
				return
			}
			out = append(out, got...)
		}
	}
	switch q.Kind {
	case domain.MovementDeposit:
		out, err = readRecords(ctx, q, c.api.PrivateGetAssetDepositHistory, nil, depositRow.movement)
	case domain.MovementWithdrawal:
		out, err = readRecords(ctx, q, c.api.PrivateGetAssetWithdrawalHistory, nil, withdrawalRow.movement)
	case domain.MovementWallet:
		bills(walletBills)
	case domain.MovementAccount:
		bills(accountBills)
	}
	if err == nil {
		out, err = base.UniqueMovements(out)
	}
	if err != nil {
		return nil, fmt.Errorf("okx %s movements: %w", q.Kind, err)
	}
	return out, nil
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// readRecords reads the rows of a span, newest first. OKX's after is "earlier
// than" and before "later than", both exclusive. The time a page ends at is
// asked for again, since a page may end between two rows of one time.
func readRecords[T any](ctx context.Context, q base.MovementQuery, call assetCall, params map[string]any,
	movement func(T) (domain.Movement, error)) ([]domain.Movement, error) {
	var out []domain.Movement
	after := q.Until.UnixMilli() + 1
	err := base.ReadPages(ctx, func() (bool, error) {
		p := map[string]any{
			"before": fmt.Sprint(q.Since.UnixMilli() - 1), "after": fmt.Sprint(after), "limit": fmt.Sprint(recordPage),
		}
		for k, v := range params {
			p[k] = v
		}
		res := <-call(p)
		rows, err := data[T](res.Value, res.Err)
		if err != nil {
			return false, err
		}
		next := after
		for _, row := range rows {
			m, err := movement(row)
			if err != nil {
				return false, err
			}
			next = min(next, m.At.UnixMilli()+1)
			out = append(out, m)
		}
		if len(rows) < recordPage {
			return true, nil
		}
		if next >= after {
			return false, fmt.Errorf("a whole page of records is of one time")
		}
		after = next
		return false, nil
	})
	return out, err
}

type depositRow struct {
	ID     string    `json:"depId"`
	Coin   string    `json:"ccy"`
	Chain  string    `json:"chain"`
	Amount base.Text `json:"amt"`
	To     string    `json:"to"`
	TxID   string    `json:"txId"`
	State  base.Text `json:"state"`
	Time   base.Text `json:"ts"`
}

func (r depositRow) movement() (domain.Movement, error) {
	amount, err := base.Amount(r.Amount)
	m := domain.Movement{
		Kind: domain.MovementDeposit, VenueID: r.ID, Coin: r.Coin, Amount: amount, Chain: r.Chain, Address: r.To, TxID: r.TxID,
		Status: domain.MovementPending, VenueStatus: string(r.State), At: r.Time.Millis(), Raw: base.Raw(r),
	}
	// 1 is credited but not free to leave yet, which 2 follows. The others wait on
	// the venue or the user, and are never taken for an end.
	if r.State == "2" {
		m.Status = domain.MovementDone
	}
	return m, err
}

type withdrawalRow struct {
	ID      string    `json:"wdId"`
	Coin    string    `json:"ccy"`
	Chain   string    `json:"chain"`
	Amount  base.Text `json:"amt"`
	Fee     base.Text `json:"fee"`
	FeeCoin string    `json:"feeCcy"`
	To      string    `json:"to"`
	Tag     string    `json:"tag"`
	TxID    string    `json:"txId"`
	State   base.Text `json:"state"`
	Time    base.Text `json:"ts"`
}

func (r withdrawalRow) movement() (domain.Movement, error) {
	amount, err := base.Amount(r.Amount)
	if err != nil {
		return domain.Movement{}, err
	}
	fee, err := r.Fee.Dec()
	m := domain.Movement{
		Kind: domain.MovementWithdrawal, VenueID: r.ID, Coin: r.Coin, Amount: amount, FromWallet: domain.WalletFunding,
		Fee: fee, Chain: r.Chain, Address: r.To, Tag: r.Tag, TxID: r.TxID,
		Status: domain.MovementPending, VenueStatus: string(r.State), At: r.Time.Millis(), Raw: base.Raw(r),
	}
	if fee.Valid {
		m.FeeCoin = base.FirstNonEmpty(r.FeeCoin, r.Coin)
	}
	switch r.State {
	case "2":
		m.Status = domain.MovementDone
	case "-1", "-2":
		m.Status = domain.MovementFailed
	}
	return m, err
}

type assetBill struct {
	ID     string    `json:"billId"`
	Coin   string    `json:"ccy"`
	Change base.Text `json:"balChg"` // of the funding account
	Type   base.Text `json:"type"`
	Time   base.Text `json:"ts"`
}

func (r assetBill) movement(kind domain.MovementKind) (domain.Movement, error) {
	change, err := base.Amount(r.Change)
	m := domain.Movement{
		Kind: kind, VenueID: r.ID, Coin: r.Coin, Amount: change.Abs(), Fee: decimal.NewNullDecimal(decimal.Zero),
		Status: domain.MovementDone, VenueStatus: "type " + string(r.Type), At: r.Time.Millis(), Raw: base.Raw(r),
	}
	other := ""
	if kind == domain.MovementWallet {
		other = domain.WalletTrading
	}
	m.FromWallet, m.ToWallet = other, domain.WalletFunding
	if change.IsNegative() {
		m.FromWallet, m.ToWallet = domain.WalletFunding, other
	}
	return m, err
}

// Addresses reads GET /api/v5/asset/deposit-address for each coin.
func (c *Client) Addresses(ctx context.Context, q base.AddressQuery) ([]domain.DepositAddress, error) {
	if q.SubUID != "" {
		return nil, base.Unavailable{Reason: "OKX gives a sub-account's addresses to its own key"}
	}
	var out []domain.DepositAddress
	for coin := range q.Chains {
		rows, err := asset[struct {
			Chain    string `json:"chain"`
			Address  string `json:"addr"`
			Tag      string `json:"tag"`
			Memo     string `json:"memo"`
			Contract string `json:"ctAddr"`
		}](ctx, c.api.PrivateGetAssetDepositAddress, map[string]any{"ccy": coin})
		if err != nil {
			return nil, fmt.Errorf("okx addresses: %w", err)
		}
		for _, r := range rows {
			if r.Address != "" {
				out = append(out, domain.DepositAddress{Coin: coin, Chain: r.Chain, Contract: r.Contract, Address: r.Address,
					Tag: base.FirstNonEmpty(r.Tag, r.Memo)})
			}
		}
	}
	return out, nil
}

// transferBill is the type OKX gives a transfer in the trading account's bills.
const transferBill = "1"

// transferBills reads the trading account's transfers of a span. They belong to
// no instrument, so the bills of the swaps do not hold them.
func (c *Client) transferBills(q base.LedgerQuery) ([]ccxt.LedgerEntry, error) {
	params := map[string]any{"type": transferBill, "limit": fmt.Sprint(ledgerFetchLimit)}
	if !q.Since.IsZero() {
		params["begin"] = q.Since.UnixMilli()
	}
	if !q.Until.IsZero() {
		params["end"] = q.Until.UnixMilli()
	}
	res := <-c.api.PrivateGetAccountBills(params)
	rows, err := data[map[string]any](res.Raw, res.Err)
	if err != nil {
		return nil, err
	}
	out := make([]ccxt.LedgerEntry, 0, len(rows))
	for _, info := range rows {
		at, err := time.ParseDuration(base.InfoString(info, "ts") + "ms")
		if err != nil {
			return nil, fmt.Errorf("%w: a transfer's time", base.ErrUnreadableReply)
		}
		ms := at.Milliseconds()
		out = append(out, ccxt.LedgerEntry{Info: info, Timestamp: &ms})
	}
	return out, nil
}
