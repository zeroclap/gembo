package bybit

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
// floats and reads a missing list as an empty one.

type endpoint = func(args ...any) <-chan ccxt.EndpointResult[map[string]any]

// ask waits its turn, sends one request and decodes the result of its reply.
func ask[T any](ctx context.Context, call endpoint, params map[string]any) (T, error) {
	if err := pacer.Wait(ctx); err != nil {
		var none T
		return none, err
	}
	return askNow[T](call, params)
}

// askNow is ask for a caller that has waited.
func askNow[T any](call endpoint, params map[string]any) (T, error) {
	type reply struct {
		Code   base.Text `json:"retCode"`
		Result T         `json:"result"`
	}
	res := <-call(params)
	out, err := base.DecodeReply[reply](res.Raw, res.Err)
	if err == nil && out.Code != "0" {
		err = fmt.Errorf("bybit: code %s", out.Code)
	}
	return out.Result, err
}

// InspectKey reads GET /v5/user/query-api.
func (c *Client) InspectKey(ctx context.Context) (domain.KeyInfo, error) {
	type result struct {
		ReadOnly    base.Text           `json:"readOnly"`
		Permissions map[string][]string `json:"permissions"`
		IPs         []string            `json:"ips"`
		ExpiredAt   string              `json:"expiredAt"`
		UserID      base.Text           `json:"userID"`
		IsMaster    *bool               `json:"isMaster"`
		ParentUID   base.Text           `json:"parentUid"`
	}
	r, err := ask[result](ctx, c.api.PrivateGetV5UserQueryApi, nil)
	if err != nil {
		return domain.KeyInfo{}, fmt.Errorf("bybit inspect key: %w", err)
	}
	if r.UserID == "" || r.UserID == "0" || r.ReadOnly == "" || r.IsMaster == nil || r.Permissions == nil {
		return domain.KeyInfo{}, fmt.Errorf("bybit inspect key: %w: the account or its permissions", base.ErrUnreadableReply)
	}
	writes := r.ReadOnly != "1"
	may := func(group string, names ...string) *bool {
		ok := writes && slices.ContainsFunc(names, func(n string) bool { return slices.Contains(r.Permissions[group], n) })
		return &ok
	}
	yes := true
	info := domain.KeyInfo{
		AccountUID: string(r.UserID), Kind: domain.VenueAccountSub, Read: &yes,
		Trade:        may("ContractTrade", "Order"),
		MoveWallets:  may("Wallet", "AccountTransfer"),
		MoveAccounts: may("Wallet", "SubMemberTransfer", "SubMemberTransferList"),
		Withdraw:     may("Wallet", "Withdraw"),
		Permissions:  []string{},
	}
	if *r.IsMaster {
		info.Kind = domain.VenueAccountMaster
	} else if r.ParentUID != "0" {
		info.ParentUID = string(r.ParentUID)
	}
	if !writes {
		info.Permissions = append(info.Permissions, "read-only")
	}
	for group, names := range r.Permissions {
		for _, n := range names {
			info.Permissions = append(info.Permissions, group+":"+n)
		}
	}
	slices.Sort(info.Permissions)
	// Bybit states a key bound to no address with "*" or with nothing.
	restricted := len(r.IPs) > 0 && !slices.Contains(r.IPs, "*")
	info.IPRestricted = &restricted
	// A key that does not expire is given the first day of 1970.
	if at, err := time.Parse(time.RFC3339, r.ExpiredAt); err == nil && at.Year() > 1970 {
		info.ExpiresAt = &at
	}
	return info, nil
}

// Wallets reads the funding and the unified trading account.
func (c *Client) Wallets(ctx context.Context) []domain.Wallet {
	funding, fundingErr := c.fundingWallet(ctx)
	trading, tradingErr := c.unifiedWallet(ctx)
	return []domain.Wallet{
		base.ReadWallet(domain.WalletFunding, funding, fundingErr),
		base.ReadWallet(domain.WalletTrading, trading, tradingErr),
	}
}

func (c *Client) fundingWallet(ctx context.Context) ([]domain.WalletAmount, error) {
	type row struct {
		Coin     string    `json:"coin"`
		Wallet   base.Text `json:"walletBalance"`
		Transfer base.Text `json:"transferBalance"`
	}
	r, err := ask[struct {
		Balance base.List[row] `json:"balance"`
	}](ctx, c.api.PrivateGetV5AssetTransferQueryAccountCoinsBalance, map[string]any{"accountType": "FUND"})
	if err != nil {
		return nil, err
	}
	rows, err := r.Balance.All()
	if err != nil {
		return nil, err
	}
	out := make([]domain.WalletAmount, 0, len(rows))
	for _, b := range rows {
		total, err := base.Amount(b.Wallet)
		if err != nil {
			return nil, err
		}
		free, err := b.Transfer.Dec()
		if err != nil {
			return nil, err
		}
		out = append(out, domain.WalletAmount{Coin: b.Coin, Total: total, Free: free})
	}
	return out, nil
}

// transferableCoins is the most coins one request for transferable amounts takes.
const transferableCoins = 20

func (c *Client) unifiedWallet(ctx context.Context) ([]domain.WalletAmount, error) {
	type coin struct {
		Coin   string    `json:"coin"`
		Wallet base.Text `json:"walletBalance"`
	}
	type account struct {
		Coins base.List[coin] `json:"coin"`
	}
	r, err := ask[struct {
		List base.List[account] `json:"list"`
	}](ctx, c.api.PrivateGetV5AccountWalletBalance, map[string]any{"accountType": "UNIFIED"})
	if err != nil {
		return nil, err
	}
	accounts, err := r.List.All()
	if err != nil {
		return nil, err
	}
	var out []domain.WalletAmount
	for _, a := range accounts {
		coins, err := a.Coins.All()
		if err != nil {
			return nil, err
		}
		for _, b := range coins {
			total, err := base.Amount(b.Wallet)
			if err != nil {
				return nil, err
			}
			out = append(out, domain.WalletAmount{Coin: b.Coin, Total: total})
		}
	}
	// How much may leave is a call of its own. Without it the amount is unknown,
	// and the balance is still good.
	for chunk := range slices.Chunk(out, transferableCoins) {
		names := make([]string, len(chunk))
		for i, a := range chunk {
			names[i] = a.Coin
		}
		free, err := ask[struct {
			Map map[string]base.Text `json:"availableWithdrawalMap"`
		}](ctx, c.api.PrivateGetV5AccountWithdrawal, map[string]any{"coinName": strings.Join(names, ",")})
		if err != nil {
			c.logger.Debug("read transferable amounts", "error", base.ReadProblem(err))
			continue
		}
		for i := range chunk {
			if d, err := free.Map[chunk[i].Coin].Dec(); err == nil {
				chunk[i].Free = d
			}
		}
	}
	return out, nil
}

// Networks reads GET /v5/asset/coin/query-info: once for every coin, or once
// for each named one.
func (c *Client) Networks(ctx context.Context, coins []string) ([]domain.CoinNetwork, error) {
	type chain struct {
		Chain    string    `json:"chain"`
		Contract string    `json:"contractAddress"`
		Deposit  base.Text `json:"chainDeposit"`
		Withdraw base.Text `json:"chainWithdraw"`
		Fee      base.Text `json:"withdrawFee"`
		FeeRate  base.Text `json:"withdrawPercentageFee"`
		Min      base.Text `json:"withdrawMin"`
		Max      base.Text `json:"withdrawMax"`
		DepMin   base.Text `json:"depositMin"`
	}
	type row struct {
		Coin   string           `json:"coin"`
		Chains base.List[chain] `json:"chains"`
	}
	var out []domain.CoinNetwork
	unread := 0
	requests := make([]map[string]any, 0, len(coins))
	for _, coin := range coins {
		requests = append(requests, map[string]any{"coin": coin})
	}
	if len(requests) == 0 {
		requests = []map[string]any{{}}
	}
	for _, params := range requests {
		r, err := ask[struct {
			Rows base.List[row] `json:"rows"`
		}](ctx, c.api.PrivateGetV5AssetCoinQueryInfo, params)
		if err != nil {
			return nil, fmt.Errorf("bybit networks: %w", err)
		}
		rows, err := r.Rows.All()
		if err != nil {
			return nil, fmt.Errorf("bybit networks: %w", err)
		}
		for _, row := range rows {
			chains, err := row.Chains.All()
			if err != nil {
				return nil, fmt.Errorf("bybit networks: %w", err)
			}
			for _, ch := range chains {
				n := domain.CoinNetwork{
					Coin: row.Coin, Chain: ch.Chain, Contract: ch.Contract, Deposit: ch.Deposit == "1",
					// An empty fee is a chain that takes no withdrawal.
					Withdraw: ch.Withdraw == "1" && ch.Fee != "",
				}
				if err := base.Figures(
					base.Figure{Of: ch.Fee, To: &n.WithdrawFee}, base.Figure{Of: ch.FeeRate, To: &n.WithdrawFeeRate},
					base.Figure{Of: ch.Min, To: &n.WithdrawMin}, base.Figure{Of: ch.Max, To: &n.WithdrawMax},
					base.Figure{Of: ch.DepMin, To: &n.DepositMin}); err != nil {
					unread++
					continue
				}
				out = append(out, n)
			}
		}
	}
	if unread > 0 {
		c.logger.Warn("networks: chains left out, their figures could not be read", "count", unread)
	}
	return out, nil
}

const (
	movementWindow = 29 * 24 * time.Hour // deposits and withdrawals: under 30 days a request
	transferWindow = 7 * 24 * time.Hour
	movementPage   = 50
)

// Movements reads the asset records of a kind.
func (c *Client) Movements(ctx context.Context, q base.MovementQuery) ([]domain.Movement, error) {
	var out []domain.Movement
	var err error
	switch q.Kind {
	case domain.MovementDeposit:
		if out, err = readRecords(ctx, q, movementWindow, c.api.PrivateGetV5AssetDepositQueryRecord, nil, depositRecord.movement); err == nil {
			var internal []domain.Movement
			internal, err = readRecords(ctx, q, movementWindow, c.api.PrivateGetV5AssetDepositQueryInternalRecord, nil, internalDeposit.movement)
			out = append(out, internal...)
		}
	case domain.MovementWithdrawal:
		// 2: on chain and within Bybit.
		out, err = readRecords(ctx, q, movementWindow, c.api.PrivateGetV5AssetWithdrawQueryRecord, map[string]any{"withdrawType": 2}, withdrawalRecord.movement)
	case domain.MovementWallet:
		out, err = readRecords(ctx, q, transferWindow, c.api.PrivateGetV5AssetTransferQueryInterTransferList, nil, transferRecord.betweenWallets)
	case domain.MovementAccount:
		if q.AccountUID == "" {
			return nil, base.Unavailable{Reason: "the account is not known yet"}
		}
		out, err = readRecords(ctx, q, transferWindow, c.api.PrivateGetV5AssetTransferQueryUniversalTransferList, nil,
			func(r transferRecord) (domain.Movement, error) { return r.betweenAccounts(q.AccountUID) })
	}
	if err == nil {
		// A transfer between two other accounts, which a master account's key lists
		// too, came back empty.
		out = slices.DeleteFunc(out, func(m domain.Movement) bool { return m.Kind == "" })
		out, err = base.UniqueMovements(out)
	}
	if err != nil {
		return nil, fmt.Errorf("bybit %s movements: %w", q.Kind, err)
	}
	return out, nil
}

// readRecords reads every page of a span of records.
func readRecords[T any](ctx context.Context, q base.MovementQuery, window time.Duration, call endpoint, params map[string]any,
	movement func(T) (domain.Movement, error)) ([]domain.Movement, error) {
	var out []domain.Movement
	err := base.EachWindow(q.Since, q.Until, window, func(from, to time.Time) error {
		cursor := ""
		return base.ReadPages(ctx, func() (bool, error) {
			p := map[string]any{"startTime": from.UnixMilli(), "endTime": to.UnixMilli(), "limit": movementPage}
			for k, v := range params {
				p[k] = v
			}
			if cursor != "" {
				p["cursor"] = cursor
			}
			r, err := askNow[struct {
				Rows   base.List[T] `json:"rows"` // deposits and withdrawals
				List   base.List[T] `json:"list"` // transfers
				Cursor string       `json:"nextPageCursor"`
			}](call, p)
			if err != nil {
				return false, err
			}
			list := r.Rows
			if !list.Stated {
				list = r.List
			}
			rows, err := list.All()
			if err != nil {
				return false, err
			}
			for _, row := range rows {
				m, err := movement(row)
				if err != nil {
					return false, err
				}
				out = append(out, m)
			}
			done := r.Cursor == "" || r.Cursor == cursor || len(rows) == 0
			cursor = r.Cursor
			return done, nil
		})
	})
	return out, err
}

type depositRecord struct {
	ID        base.Text `json:"id"`
	Coin      string    `json:"coin"`
	Chain     string    `json:"chain"`
	Amount    base.Text `json:"amount"`
	TxID      string    `json:"txID"`
	TxIndex   base.Text `json:"txIndex"`
	Status    base.Text `json:"status"`
	To        string    `json:"toAddress"`
	Tag       string    `json:"tag"`
	Fee       base.Text `json:"depositFee"`
	SuccessAt base.Text `json:"successAt"`
}

// depositStatus says how far a deposit has come. A status it does not know is
// one that can still change.
func depositStatus(code base.Text) domain.MovementStatus {
	switch code {
	case "3", "10012", "70012":
		return domain.MovementDone
	case "4", "70011":
		return domain.MovementFailed
	}
	return domain.MovementPending
}

func (r depositRecord) movement() (domain.Movement, error) {
	amount, err := base.Amount(r.Amount)
	if err != nil {
		return domain.Movement{}, err
	}
	fee, err := r.Fee.Dec()
	if err != nil {
		return domain.Movement{}, err
	}
	m := domain.Movement{
		Kind: domain.MovementDeposit, VenueID: base.FirstNonEmpty(string(r.ID), r.TxID+":"+string(r.TxIndex)),
		Coin: r.Coin, Amount: amount, Fee: fee, Chain: r.Chain, Address: r.To, Tag: r.Tag, TxID: r.TxID,
		Status: depositStatus(r.Status), VenueStatus: string(r.Status), At: r.SuccessAt.Millis(), Raw: base.Raw(r),
	}
	if fee.Valid {
		m.FeeCoin = r.Coin
	}
	// One that is not credited yet has no time of its own.
	if m.At.IsZero() && !m.Status.Final() {
		m.At = time.Now().UTC()
	}
	return m, nil
}

type internalDeposit struct {
	ID      base.Text `json:"id"`
	Coin    string    `json:"coin"`
	Amount  base.Text `json:"amount"`
	Status  base.Text `json:"status"`
	Created base.Text `json:"createdTime"` // in seconds, unlike every other time
	TxID    string    `json:"txID"`
}

func (r internalDeposit) movement() (domain.Movement, error) {
	amount, err := base.Amount(r.Amount)
	if err != nil {
		return domain.Movement{}, err
	}
	created, err := r.Created.Dec()
	if err != nil {
		return domain.Movement{}, err
	}
	m := domain.Movement{
		Kind: domain.MovementDeposit, Coin: r.Coin, Amount: amount, Chain: "internal", TxID: r.TxID,
		Status: domain.MovementPending, VenueStatus: string(r.Status), Raw: base.Raw(r),
	}
	if r.ID != "" {
		m.VenueID = "internal:" + string(r.ID)
	}
	if created.Decimal.IsPositive() {
		m.At = time.Unix(created.Decimal.IntPart(), 0).UTC()
	}
	switch r.Status {
	case "2":
		m.Status = domain.MovementDone
	case "3":
		m.Status = domain.MovementFailed
	}
	return m, nil
}

type withdrawalRecord struct {
	ID      base.Text `json:"withdrawId"`
	Coin    string    `json:"coin"`
	Chain   string    `json:"chain"`
	Amount  base.Text `json:"amount"`
	Fee     base.Text `json:"withdrawFee"`
	To      string    `json:"toAddress"`
	Tag     string    `json:"tag"`
	TxID    string    `json:"txID"`
	Status  string    `json:"status"`
	Created base.Text `json:"createTime"`
}

func (r withdrawalRecord) movement() (domain.Movement, error) {
	amount, err := base.Amount(r.Amount)
	if err != nil {
		return domain.Movement{}, err
	}
	fee, err := r.Fee.Dec()
	if err != nil {
		return domain.Movement{}, err
	}
	m := domain.Movement{
		Kind: domain.MovementWithdrawal, VenueID: string(r.ID), Coin: r.Coin, Amount: amount, Fee: fee,
		Chain: r.Chain, Address: r.To, Tag: r.Tag, TxID: r.TxID,
		Status: domain.MovementPending, VenueStatus: r.Status, At: r.Created.Millis(), Raw: base.Raw(r),
	}
	if fee.Valid {
		m.FeeCoin = r.Coin
	}
	switch strings.ToLower(r.Status) {
	case "success":
		m.Status = domain.MovementDone
	case "cancelbyuser", "reject", "fail":
		m.Status = domain.MovementFailed
	}
	return m, nil
}

type transferRecord struct {
	ID          string    `json:"transferId"`
	Coin        string    `json:"coin"`
	Amount      base.Text `json:"amount"`
	FromMember  base.Text `json:"fromMemberId"`
	ToMember    base.Text `json:"toMemberId"`
	FromAccount string    `json:"fromAccountType"`
	ToAccount   string    `json:"toAccountType"`
	Timestamp   base.Text `json:"timestamp"`
	Status      string    `json:"status"`
}

func walletName(accountType string) string {
	switch accountType {
	case "UNIFIED":
		return domain.WalletTrading
	case "FUND":
		return domain.WalletFunding
	}
	return strings.ToLower(accountType)
}

func (r transferRecord) movement(kind domain.MovementKind) (domain.Movement, error) {
	amount, err := base.Amount(r.Amount)
	if err != nil {
		return domain.Movement{}, err
	}
	m := domain.Movement{
		Kind: kind, VenueID: r.ID, Coin: r.Coin, Amount: amount, Status: domain.MovementPending, VenueStatus: r.Status,
		Fee: decimal.NewNullDecimal(decimal.Zero), At: r.Timestamp.Millis(), Raw: base.Raw(r),
	}
	switch r.Status {
	case "SUCCESS":
		m.Status = domain.MovementDone
	case "FAILED":
		m.Status = domain.MovementFailed
	}
	return m, nil
}

func (r transferRecord) betweenWallets() (domain.Movement, error) {
	m, err := r.movement(domain.MovementWallet)
	m.FromWallet, m.ToWallet = walletName(r.FromAccount), walletName(r.ToAccount)
	return m, err
}

// betweenAccounts is the transfer as the account uid sees it, and an empty
// movement when it is neither side of it.
func (r transferRecord) betweenAccounts(uid string) (domain.Movement, error) {
	m, err := r.movement(domain.MovementAccount)
	from, to := string(r.FromMember) == uid, string(r.ToMember) == uid
	if from {
		m.FromWallet = walletName(r.FromAccount)
	}
	if to {
		m.ToWallet = walletName(r.ToAccount)
	}
	if err != nil || (!from && !to) {
		return domain.Movement{}, err
	}
	return m, nil
}

// Addresses reads the account's deposit addresses. Bybit serves those of a
// sub-account to its master account's key only, one chain at a time.
func (c *Client) Addresses(ctx context.Context, q base.AddressQuery) ([]domain.DepositAddress, error) {
	type chain struct {
		Chain    string `json:"chain"`
		Address  string `json:"addressDeposit"`
		Tag      string `json:"tagDeposit"`
		Contract string `json:"contractAddress"`
	}
	var out []domain.DepositAddress
	add := func(coin string, ch chain) {
		if ch.Address != "" {
			out = append(out, domain.DepositAddress{Coin: coin, Chain: ch.Chain, Contract: ch.Contract, Address: ch.Address, Tag: ch.Tag})
		}
	}
	for coin, names := range q.Chains {
		if q.SubUID != "" {
			for _, name := range names {
				r, err := ask[struct {
					Chains *chain `json:"chains"` // one, where the other call has a list
				}](ctx, c.api.PrivateGetV5AssetDepositQuerySubMemberAddress,
					map[string]any{"coin": coin, "chainType": name, "subMemberId": q.SubUID})
				if err == nil && r.Chains == nil {
					err = base.ErrUnreadableReply
				}
				if err != nil {
					return nil, fmt.Errorf("bybit sub-account addresses: %w", err)
				}
				add(coin, *r.Chains)
			}
			continue
		}
		r, err := ask[struct {
			Chains base.List[chain] `json:"chains"`
		}](ctx, c.api.PrivateGetV5AssetDepositQueryAddress, map[string]any{"coin": coin})
		if err != nil {
			return nil, fmt.Errorf("bybit addresses: %w", err)
		}
		chains, err := r.Chains.All()
		if err != nil {
			return nil, fmt.Errorf("bybit addresses: %w", err)
		}
		for _, ch := range chains {
			add(coin, ch)
		}
	}
	return out, nil
}
