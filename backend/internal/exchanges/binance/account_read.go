package binance

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
)

// What a key is, what its account holds and what moved (issue #374). Every call
// only reads; the funding wallet's is a POST because Binance made it one. The
// replies are read here and not by CCXT, which gives amounts as floats.

const (
	depositPage    = 1000 // the most deposits or withdrawals one request returns
	transferPage   = 100  // and transfers between wallets
	subHistoryPage = 500  // and transfers of a sub-account
	recordWindow   = 29 * 24 * time.Hour
)

// InspectKey reads GET /sapi/v1/account/apiRestrictions, and the account's id
// from the spot account, which is the one place that states it. Binance does not
// say whether the account is a master or a sub-account.
func (c *Client) InspectKey(ctx context.Context) (domain.KeyInfo, error) {
	fail := func(err error) (domain.KeyInfo, error) {
		return domain.KeyInfo{}, fmt.Errorf("binance inspect key: %w", err)
	}
	if err := pacer.Wait(ctx); err != nil {
		return fail(err)
	}
	res := <-c.api.SapiGetAccountApiRestrictions()
	r, err := base.DecodeReply[struct {
		IPRestrict       *bool     `json:"ipRestrict"`
		Reading          *bool     `json:"enableReading"`
		Withdrawals      *bool     `json:"enableWithdrawals"`
		InternalTransfer *bool     `json:"enableInternalTransfer"`
		Universal        *bool     `json:"permitsUniversalTransfer"`
		Futures          *bool     `json:"enableFutures"`
		Spot             *bool     `json:"enableSpotAndMarginTrading"`
		Expires          base.Text `json:"tradingAuthorityExpirationTime"`
	}](res.Value, res.Err)
	if err == nil && r.Reading == nil {
		err = fmt.Errorf("%w: what the key may do", base.ErrUnreadableReply)
	}
	if err != nil {
		return fail(err)
	}
	spot, err := c.spotAccount(ctx)
	if err == nil && (spot.UID == "" || spot.UID == "0") {
		err = fmt.Errorf("%w: the account's id", base.ErrUnreadableReply)
	}
	if err != nil {
		return fail(err)
	}
	info := domain.KeyInfo{
		AccountUID: string(spot.UID), Read: r.Reading, Trade: r.Futures,
		MoveWallets: r.Universal, MoveAccounts: r.InternalTransfer, Withdraw: r.Withdrawals,
		IPRestricted: r.IPRestrict, Permissions: []string{},
	}
	for _, p := range []struct {
		name string
		on   *bool
	}{
		{"enableReading", r.Reading}, {"enableFutures", r.Futures}, {"enableSpotAndMarginTrading", r.Spot},
		{"permitsUniversalTransfer", r.Universal},
		{"enableInternalTransfer", r.InternalTransfer}, {"enableWithdrawals", r.Withdrawals},
	} {
		if p.on != nil && *p.on {
			info.Permissions = append(info.Permissions, p.name)
		}
	}
	if at := r.Expires.Millis(); !at.IsZero() {
		info.ExpiresAt = &at
	}
	return info, nil
}

type spotAccount struct {
	UID      base.Text `json:"uid"`
	Balances base.List[struct {
		Asset  string    `json:"asset"`
		Free   base.Text `json:"free"`
		Locked base.Text `json:"locked"`
	}] `json:"balances"`
}

func (c *Client) spotAccount(ctx context.Context) (spotAccount, error) {
	if err := pacer.Wait(ctx); err != nil {
		return spotAccount{}, err
	}
	res := <-c.api.PrivateGetAccount(map[string]any{"omitZeroBalances": "true"})
	return base.DecodeReply[spotAccount](res.Raw, res.Err)
}

// Wallets reads the spot, funding and USDⓈ-M futures wallets.
func (c *Client) Wallets(ctx context.Context) []domain.Wallet {
	spot, spotErr := c.spotWallet(ctx)
	funding, fundingErr := c.fundingWallet(ctx)
	futures, futuresErr := c.futuresWallet(ctx)
	return []domain.Wallet{
		base.ReadWallet(domain.WalletFunding, funding, fundingErr),
		base.ReadWallet(domain.WalletSpot, spot, spotErr),
		base.ReadWallet(domain.WalletTrading, futures, futuresErr),
	}
}

// walletAmount is a balance stated as what is free and what is not.
func walletAmount(coin string, free base.Text, held ...base.Text) (domain.WalletAmount, error) {
	f, err := base.Amount(free)
	if err != nil {
		return domain.WalletAmount{}, err
	}
	total := f
	for _, h := range held {
		d, err := h.Dec()
		if err != nil {
			return domain.WalletAmount{}, err
		}
		total = total.Add(d.Decimal)
	}
	return domain.WalletAmount{Coin: coin, Total: total, Free: decimal.NewNullDecimal(f)}, nil
}

func (c *Client) spotWallet(ctx context.Context) ([]domain.WalletAmount, error) {
	account, err := c.spotAccount(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := account.Balances.All()
	if err != nil {
		return nil, err
	}
	out := make([]domain.WalletAmount, 0, len(rows))
	for _, b := range rows {
		a, err := walletAmount(b.Asset, b.Free, b.Locked)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

func (c *Client) fundingWallet(ctx context.Context) ([]domain.WalletAmount, error) {
	if err := pacer.Wait(ctx); err != nil {
		return nil, err
	}
	res := <-c.api.SapiPostAssetGetFundingAsset()
	rows, err := base.DecodeReply[[]struct {
		Asset       string    `json:"asset"`
		Free        base.Text `json:"free"`
		Locked      base.Text `json:"locked"`
		Freeze      base.Text `json:"freeze"`
		Withdrawing base.Text `json:"withdrawing"`
	}](res.Value, res.Err)
	if err != nil {
		return nil, err
	}
	out := make([]domain.WalletAmount, 0, len(rows))
	for _, b := range rows {
		a, err := walletAmount(b.Asset, b.Free, b.Locked, b.Freeze, b.Withdrawing)
		if err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, nil
}

// futuresWallet reads the wallet balance, without the unrealized P&L.
func (c *Client) futuresWallet(ctx context.Context) ([]domain.WalletAmount, error) {
	if err := pacer.Wait(ctx); err != nil {
		return nil, err
	}
	res := <-c.api.FapiPrivateV3GetBalance()
	rows, err := base.DecodeReply[[]struct {
		Asset   string    `json:"asset"`
		Balance base.Text `json:"balance"`
		Max     base.Text `json:"maxWithdrawAmount"`
	}](res.Raw, res.Err)
	if err != nil {
		return nil, err
	}
	out := make([]domain.WalletAmount, 0, len(rows))
	for _, b := range rows {
		total, err := base.Amount(b.Balance)
		if err != nil {
			return nil, err
		}
		free, err := b.Max.Dec()
		if err != nil {
			return nil, err
		}
		out = append(out, domain.WalletAmount{Coin: b.Asset, Total: total, Free: free})
	}
	return out, nil
}

// Networks reads GET /sapi/v1/capital/config/getall, which holds every coin.
func (c *Client) Networks(ctx context.Context, coins []string) ([]domain.CoinNetwork, error) {
	if err := pacer.Wait(ctx); err != nil {
		return nil, fmt.Errorf("binance networks: %w", err)
	}
	res := <-c.api.SapiGetCapitalConfigGetall()
	rows, err := base.DecodeReply[[]struct {
		Coin     string `json:"coin"`
		Networks base.List[struct {
			Network  string    `json:"network"`
			Contract string    `json:"contractAddress"`
			Deposit  bool      `json:"depositEnable"`
			Withdraw bool      `json:"withdrawEnable"`
			Fee      base.Text `json:"withdrawFee"`
			Min      base.Text `json:"withdrawMin"`
			Max      base.Text `json:"withdrawMax"`
			DepMin   base.Text `json:"depositDust"`
			Tag      bool      `json:"withdrawTag"`
		}] `json:"networkList"`
	}](res.Raw, res.Err)
	if err != nil {
		return nil, fmt.Errorf("binance networks: %w", err)
	}
	wanted := map[string]bool{}
	for _, coin := range coins {
		wanted[coin] = true
	}
	var out []domain.CoinNetwork
	unread := 0
	for _, row := range rows {
		if len(coins) > 0 && !wanted[row.Coin] {
			continue
		}
		networks, err := row.Networks.All()
		if err != nil {
			return nil, fmt.Errorf("binance networks: %w", err)
		}
		for _, w := range networks {
			n := domain.CoinNetwork{
				Coin: row.Coin, Chain: w.Network, Contract: w.Contract, Deposit: w.Deposit, Withdraw: w.Withdraw, NeedsTag: w.Tag,
			}
			if err := base.Figures(base.Figure{Of: w.Fee, To: &n.WithdrawFee}, base.Figure{Of: w.Min, To: &n.WithdrawMin},
				base.Figure{Of: w.Max, To: &n.WithdrawMax}, base.Figure{Of: w.DepMin, To: &n.DepositMin}); err != nil {
				unread++
				continue
			}
			out = append(out, n)
		}
	}
	if unread > 0 {
		c.logger.Warn("networks: chains left out, their figures could not be read", "count", unread)
	}
	return out, nil
}

// Movements reads the capital and asset records of a kind.
func (c *Client) Movements(ctx context.Context, q base.MovementQuery) ([]domain.Movement, error) {
	var out []domain.Movement
	err := base.EachWindow(q.Since, q.Until, recordWindow, func(from, to time.Time) error {
		var got []domain.Movement
		var err error
		switch q.Kind {
		case domain.MovementDeposit:
			got, err = c.deposits(ctx, from, to)
		case domain.MovementWithdrawal:
			got, err = c.withdrawals(ctx, from, to)
		case domain.MovementWallet:
			got, err = c.walletTransfers(ctx, from, to)
		case domain.MovementAccount:
			got, err = c.subTransfers(ctx, from, to)
		}
		out = append(out, got...)
		return err
	})
	if err == nil {
		out, err = base.UniqueMovements(out)
	}
	if err != nil {
		return nil, fmt.Errorf("binance %s movements: %w", q.Kind, err)
	}
	return out, nil
}

// capitalWallet is the wallet a deposit or a withdrawal states by its number.
func capitalWallet(code base.Text) string {
	switch code {
	case "0":
		return domain.WalletSpot
	case "1":
		return domain.WalletFunding
	}
	return ""
}

type depositRow struct {
	ID       base.Text `json:"id"`
	Amount   base.Text `json:"amount"`
	Coin     string    `json:"coin"`
	Network  string    `json:"network"`
	Status   base.Text `json:"status"`
	Address  string    `json:"address"`
	Tag      string    `json:"addressTag"`
	TxID     string    `json:"txId"`
	Inserted base.Text `json:"insertTime"`
	Wallet   base.Text `json:"walletType"`
}

func (c *Client) deposits(ctx context.Context, from, to time.Time) ([]domain.Movement, error) {
	var out []domain.Movement
	offset := 0
	err := base.ReadPages(ctx, func() (bool, error) {
		res := <-c.api.SapiGetCapitalDepositHisrec(map[string]any{
			"startTime": from.UnixMilli(), "endTime": to.UnixMilli(), "limit": depositPage, "offset": offset,
		})
		rows, err := base.DecodeReply[[]depositRow](res.Value, res.Err)
		if err != nil {
			return false, err
		}
		for _, r := range rows {
			amount, err := base.Amount(r.Amount)
			if err != nil {
				return false, err
			}
			m := domain.Movement{
				Kind: domain.MovementDeposit, VenueID: base.FirstNonEmpty(string(r.ID), r.TxID), Coin: r.Coin, Amount: amount,
				ToWallet: capitalWallet(r.Wallet), Chain: r.Network, Address: r.Address, Tag: r.Tag, TxID: r.TxID,
				Status: domain.MovementPending, VenueStatus: string(r.Status), At: r.Inserted.Millis(), Raw: base.Raw(r),
			}
			// 6 is credited but not free to leave yet, which 1 follows.
			switch r.Status {
			case "1":
				m.Status = domain.MovementDone
			case "2", "7":
				m.Status = domain.MovementFailed
			}
			out = append(out, m)
		}
		offset += len(rows)
		return len(rows) < depositPage, nil
	})
	return out, err
}

type withdrawalRow struct {
	ID      base.Text `json:"id"`
	Amount  base.Text `json:"amount"`
	Fee     base.Text `json:"transactionFee"`
	Coin    string    `json:"coin"`
	Network string    `json:"network"`
	Status  base.Text `json:"status"`
	Address string    `json:"address"`
	Tag     string    `json:"addressTag"`
	TxID    string    `json:"txId"`
	Applied string    `json:"applyTime"` // "2019-10-12 11:12:02", UTC
	Wallet  base.Text `json:"walletType"`
}

func (c *Client) withdrawals(ctx context.Context, from, to time.Time) ([]domain.Movement, error) {
	var out []domain.Movement
	offset := 0
	err := base.ReadPages(ctx, func() (bool, error) {
		res := <-c.api.SapiGetCapitalWithdrawHistory(map[string]any{
			"startTime": from.UnixMilli(), "endTime": to.UnixMilli(), "limit": depositPage, "offset": offset,
		})
		rows, err := base.DecodeReply[[]withdrawalRow](res.Raw, res.Err)
		if err != nil {
			return false, err
		}
		for _, r := range rows {
			amount, err := base.Amount(r.Amount)
			if err != nil {
				return false, err
			}
			fee, err := r.Fee.Dec()
			if err != nil {
				return false, err
			}
			at, err := time.Parse(time.DateTime, r.Applied)
			if err != nil {
				return false, fmt.Errorf("%w: a withdrawal's time", base.ErrUnreadableReply)
			}
			m := domain.Movement{
				Kind: domain.MovementWithdrawal, VenueID: string(r.ID), Coin: r.Coin, Amount: amount, Fee: fee,
				FromWallet: capitalWallet(r.Wallet), Chain: r.Network, Address: r.Address, Tag: r.Tag, TxID: r.TxID,
				Status: domain.MovementPending, VenueStatus: string(r.Status), At: at.UTC(), Raw: base.Raw(r),
			}
			if fee.Valid {
				m.FeeCoin = r.Coin
			}
			switch r.Status {
			case "6":
				m.Status = domain.MovementDone
			case "1", "3", "5":
				m.Status = domain.MovementFailed
			}
			out = append(out, m)
		}
		offset += len(rows)
		return len(rows) < depositPage, nil
	})
	return out, err
}

// walletMoves are the transfers read: between the three wallets that Wallets
// reads. Binance answers for one direction of one pair at a time.
var walletMoves = []struct{ kind, from, to string }{
	{"MAIN_UMFUTURE", domain.WalletSpot, domain.WalletTrading},
	{"UMFUTURE_MAIN", domain.WalletTrading, domain.WalletSpot},
	{"MAIN_FUNDING", domain.WalletSpot, domain.WalletFunding},
	{"FUNDING_MAIN", domain.WalletFunding, domain.WalletSpot},
	{"FUNDING_UMFUTURE", domain.WalletFunding, domain.WalletTrading},
	{"UMFUTURE_FUNDING", domain.WalletTrading, domain.WalletFunding},
}

type transferRow struct {
	Asset  string    `json:"asset"`
	Amount base.Text `json:"amount"`
	Type   string    `json:"type"`
	Status string    `json:"status"`
	TranID base.Text `json:"tranId"`
	Time   base.Text `json:"timestamp"`
}

func (c *Client) walletTransfers(ctx context.Context, from, to time.Time) ([]domain.Movement, error) {
	var out []domain.Movement
	for _, move := range walletMoves {
		page := 0
		err := base.ReadPages(ctx, func() (bool, error) {
			page++
			res := <-c.api.SapiGetAssetTransfer(map[string]any{
				"type": move.kind, "startTime": from.UnixMilli(), "endTime": to.UnixMilli(), "size": transferPage, "current": page,
			})
			reply, err := base.DecodeReply[struct {
				Total base.Text              `json:"total"`
				Rows  base.List[transferRow] `json:"rows"`
			}](res.Value, res.Err)
			if err != nil {
				return false, err
			}
			// Without a transfer Binance states a total of 0 and no rows.
			if reply.Total == "0" {
				return true, nil
			}
			rows, err := reply.Rows.All()
			if err != nil {
				return false, err
			}
			for _, r := range rows {
				amount, err := base.Amount(r.Amount)
				if err != nil {
					return false, err
				}
				out = append(out, domain.Movement{
					Kind: domain.MovementWallet, VenueID: string(r.TranID), Coin: r.Asset, Amount: amount,
					FromWallet: move.from, ToWallet: move.to, Fee: decimal.NewNullDecimal(decimal.Zero),
					Status: transferStatus(r.Status), VenueStatus: r.Status, At: r.Time.Millis(), Raw: base.Raw(r),
				})
			}
			return len(rows) < transferPage, nil
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func transferStatus(s string) domain.MovementStatus {
	switch strings.ToUpper(s) {
	case "CONFIRMED", "SUCCESS":
		return domain.MovementDone
	case "FAILED", "FAILURE":
		return domain.MovementFailed
	}
	return domain.MovementPending
}

type subTransferRow struct {
	Asset       string    `json:"asset"`
	Quantity    base.Text `json:"qty"`
	Type        base.Text `json:"type"` // 1 in, 2 out
	FromAccount string    `json:"fromAccountType"`
	ToAccount   string    `json:"toAccountType"`
	Status      string    `json:"status"`
	TranID      base.Text `json:"tranId"`
	Time        base.Text `json:"time"`
}

func accountWallet(accountType string) string {
	switch accountType {
	case "SPOT":
		return domain.WalletSpot
	case "USDT_FUTURE":
		return domain.WalletTrading
	}
	return strings.ToLower(accountType)
}

// subTransfers reads the transfers between a sub-account and others, which
// Binance serves to the sub-account's own key only.
func (c *Client) subTransfers(ctx context.Context, from, to time.Time) ([]domain.Movement, error) {
	var out []domain.Movement
	// Each direction by itself: asked for neither, Binance gives one of them.
	for _, direction := range []string{"1", "2"} {
		if err := pacer.Wait(ctx); err != nil {
			return nil, err
		}
		res := <-c.api.SapiGetSubAccountTransferSubUserHistory(map[string]any{
			"type": direction, "startTime": from.UnixMilli(), "endTime": to.UnixMilli(), "limit": subHistoryPage, "returnFailHistory": "true",
		})
		rows, err := base.DecodeReply[[]subTransferRow](res.Value, res.Err)
		if err != nil {
			return nil, err
		}
		if len(rows) >= subHistoryPage {
			return nil, errors.New("more transfers than one read may take")
		}
		for _, r := range rows {
			amount, err := base.Amount(r.Quantity)
			if err != nil {
				return nil, err
			}
			m := domain.Movement{
				Kind: domain.MovementAccount, VenueID: string(r.TranID), Coin: r.Asset, Amount: amount, Fee: decimal.NewNullDecimal(decimal.Zero),
				Status: transferStatus(r.Status), VenueStatus: r.Status, At: r.Time.Millis(), Raw: base.Raw(r),
			}
			if direction == "1" {
				m.ToWallet = accountWallet(r.ToAccount)
			} else {
				m.FromWallet = accountWallet(r.FromAccount)
			}
			out = append(out, m)
		}
	}
	return out, nil
}

// Addresses reads the list of the account's deposit addresses. The call that
// gives one address is not used, since it makes the venue create a missing one.
func (c *Client) Addresses(ctx context.Context, q base.AddressQuery) ([]domain.DepositAddress, error) {
	if q.SubUID != "" {
		return nil, base.Unavailable{Reason: "Binance gives a sub-account's addresses to its own key"}
	}
	var out []domain.DepositAddress
	for coin, chains := range q.Chains {
		for _, chain := range chains {
			if err := pacer.Wait(ctx); err != nil {
				return nil, fmt.Errorf("binance addresses: %w", err)
			}
			res := <-c.api.SapiGetCapitalDepositAddressList(map[string]any{"coin": coin, "network": chain})
			rows, err := base.DecodeReply[[]struct {
				Address string `json:"address"`
				Tag     string `json:"tag"`
			}](res.Raw, res.Err)
			if err != nil {
				return nil, fmt.Errorf("binance addresses: %w", err)
			}
			for _, r := range rows {
				if r.Address != "" {
					out = append(out, domain.DepositAddress{Coin: coin, Chain: chain, Address: r.Address, Tag: r.Tag})
				}
			}
		}
	}
	return out, nil
}
