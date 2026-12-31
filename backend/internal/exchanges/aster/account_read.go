package aster

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
)

// What a key is, what its account holds and what moved (issue #374). An account
// is a wallet on a chain, so its id is the main wallet's address and there is no
// address book: a deposit goes through Aster's own contract. Every call only
// reads; the history of deposits is a POST because Aster made it one.

const (
	incomeTransfer = "TRANSFER"
	incomeWindow   = 7 * 24 * time.Hour
	// depositHistory is not among the calls CCXT generates.
	depositHistory = "v3/aster/deposit-withdraw-history"
)

// InspectKey reads GET /fapi/v3/agent. Aster takes a request only from an API
// wallet that the main wallet approved, so an answer shows whose key it is. The
// reply is not documented: what is not found in it is not stated.
func (c *Client) InspectKey(ctx context.Context) (domain.KeyInfo, error) {
	if err := pacer.Wait(ctx); err != nil {
		return domain.KeyInfo{}, fmt.Errorf("aster inspect key: %w", err)
	}
	res := <-c.api.FapiPrivateGetV3Agent()
	agents, err := base.DecodeReply[[]struct {
		Address  string    `json:"agentAddress"`
		Expired  base.Text `json:"expired"`
		Perp     *bool     `json:"canPerpTrade"`
		Withdraw *bool     `json:"canWithdraw"`
		IPs      *string   `json:"ipWhitelist"`
	}](res.Raw, res.Err)
	if err != nil {
		return domain.KeyInfo{}, fmt.Errorf("aster inspect key: %w", err)
	}
	yes := true
	info := domain.KeyInfo{
		AccountUID: strings.ToLower(c.account), Kind: domain.VenueAccountWallet, Read: &yes, Permissions: []string{},
	}
	for _, a := range agents {
		if !strings.EqualFold(a.Address, c.agent) {
			continue
		}
		info.Trade, info.Withdraw = a.Perp, a.Withdraw
		if a.Perp != nil && *a.Perp {
			info.Permissions = append(info.Permissions, "canPerpTrade")
		}
		if a.Withdraw != nil && *a.Withdraw {
			info.Permissions = append(info.Permissions, "canWithdraw")
		}
		if a.IPs != nil {
			restricted := strings.TrimSpace(*a.IPs) != ""
			info.IPRestricted = &restricted
		}
		if at := a.Expired.Millis(); !at.IsZero() {
			info.ExpiresAt = &at
		}
	}
	return info, nil
}

// Wallets reads the spot and the perpetuals wallet.
func (c *Client) Wallets(ctx context.Context) []domain.Wallet {
	spot, spotErr := c.spotWallet(ctx)
	perp, perpErr := c.perpWallet(ctx)
	return []domain.Wallet{
		base.ReadWallet(domain.WalletSpot, spot, spotErr),
		base.ReadWallet(domain.WalletTrading, perp, perpErr),
	}
}

func (c *Client) spotWallet(ctx context.Context) ([]domain.WalletAmount, error) {
	if err := pacer.Wait(ctx); err != nil {
		return nil, err
	}
	res := <-c.api.SapiPrivateGetV3Account()
	reply, err := base.DecodeReply[struct {
		Balances base.List[struct {
			Asset  string    `json:"asset"`
			Free   base.Text `json:"free"`
			Locked base.Text `json:"locked"`
		}] `json:"balances"`
	}](res.Raw, res.Err)
	if err != nil {
		return nil, err
	}
	rows, err := reply.Balances.All()
	if err != nil {
		return nil, err
	}
	out := make([]domain.WalletAmount, 0, len(rows))
	for _, b := range rows {
		free, err := base.Amount(b.Free)
		if err != nil {
			return nil, err
		}
		locked, err := base.Amount(b.Locked)
		if err != nil {
			return nil, err
		}
		out = append(out, domain.WalletAmount{Coin: b.Asset, Total: free.Add(locked), Free: decimal.NewNullDecimal(free)})
	}
	return out, nil
}

// perpWallet reads the wallet balance, without the unrealized P&L.
func (c *Client) perpWallet(ctx context.Context) ([]domain.WalletAmount, error) {
	if err := pacer.Wait(ctx); err != nil {
		return nil, err
	}
	res := <-c.api.FapiPrivateGetV3Balance()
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

// Networks is not served: money goes in and out through Aster's contracts.
func (c *Client) Networks(context.Context, []string) ([]domain.CoinNetwork, error) {
	return nil, base.Unavailable{Reason: "Aster moves money through its own contracts, which are not covered yet"}
}

// Addresses is not served, for the same reason.
func (c *Client) Addresses(context.Context, base.AddressQuery) ([]domain.DepositAddress, error) {
	return nil, base.Unavailable{Reason: "Aster takes deposits through its own contracts, not at an address of the account"}
}

// Movements reads the deposits and withdrawals, or the transfers in and out of
// the perpetuals wallet. The income history does not say what is at the other end
// of such a transfer, so that end is left empty; a deposit made straight to that
// wallet may be in both lists.
func (c *Client) Movements(ctx context.Context, q base.MovementQuery) ([]domain.Movement, error) {
	var out []domain.Movement
	var err error
	switch q.Kind {
	case domain.MovementDeposit, domain.MovementWithdrawal:
		out, err = c.onChain(ctx, q)
	case domain.MovementWallet:
		out, err = c.perpTransfers(ctx, q)
	case domain.MovementAccount:
		return nil, base.Unavailable{Reason: "Aster lists no transfers between accounts"}
	}
	if err == nil {
		out, err = base.UniqueMovements(out)
	}
	if err != nil {
		return nil, fmt.Errorf("aster %s movements: %w", q.Kind, err)
	}
	return out, nil
}

type onChainRow struct {
	ID      base.Text `json:"id"`
	Type    string    `json:"type"`
	Asset   string    `json:"asset"`
	Amount  base.Text `json:"amount"`
	State   string    `json:"state"`
	TxHash  string    `json:"txHash"`
	Time    base.Text `json:"time"`
	ChainID base.Text `json:"chainId"`
	Account string    `json:"accountType"`
}

// onChain reads the whole history, which Aster gives in one reply and takes no
// span for, and keeps what was asked for.
func (c *Client) onChain(ctx context.Context, q base.MovementQuery) ([]domain.Movement, error) {
	if err := pacer.Wait(ctx); err != nil {
		return nil, err
	}
	res := <-c.api.Fetch2Async(depositHistory, []string{"fapiPrivate"}, "POST", map[string]any{})
	rows, err := base.DecodeReply[[]onChainRow](res.Value, res.Err)
	if err != nil {
		return nil, err
	}
	kinds := map[string]domain.MovementKind{"DEPOSIT": domain.MovementDeposit, "WITHDRAW": domain.MovementWithdrawal}
	var out []domain.Movement
	for _, r := range rows {
		kind, ok := kinds[r.Type]
		if !ok {
			return nil, fmt.Errorf("%w: a row's type", base.ErrUnreadableReply)
		}
		at := r.Time.Millis()
		if kind != q.Kind || (!at.IsZero() && (at.Before(q.Since) || at.After(q.Until))) {
			continue
		}
		amount, err := base.Amount(r.Amount)
		if err != nil {
			return nil, err
		}
		m := domain.Movement{
			Kind: kind, VenueID: string(r.ID), Coin: r.Asset, Amount: amount, TxID: r.TxHash,
			Status: domain.MovementPending, VenueStatus: r.State, At: at, Raw: base.Raw(r),
		}
		if r.ChainID != "" {
			m.Chain = "chain " + string(r.ChainID)
		}
		wallet := map[string]string{"spot": domain.WalletSpot, "perp": domain.WalletTrading}[r.Account]
		if kind == domain.MovementDeposit {
			m.ToWallet = wallet
		} else {
			m.FromWallet = wallet
		}
		switch r.State {
		case "SUCCESS":
			m.Status = domain.MovementDone
		case "FAILED":
			m.Status = domain.MovementFailed
		}
		out = append(out, m)
	}
	return out, nil
}

type incomeRow struct {
	Type   string    `json:"incomeType"`
	Income base.Text `json:"income"`
	Asset  string    `json:"asset"`
	TranID base.Text `json:"tranId"`
	Time   base.Text `json:"time"`
}

func (c *Client) perpTransfers(ctx context.Context, q base.MovementQuery) ([]domain.Movement, error) {
	var out []domain.Movement
	err := base.EachWindow(q.Since, q.Until, incomeWindow, func(from, to time.Time) error {
		return base.ReadPages(ctx, func() (bool, error) {
			res := <-c.api.FapiPrivateGetV3Income(map[string]any{
				"incomeType": incomeTransfer, "startTime": from.UnixMilli(), "endTime": to.UnixMilli(), "limit": ledgerFetchLimit,
			})
			rows, err := base.DecodeReply[[]incomeRow](res.Raw, res.Err)
			if err != nil {
				return false, err
			}
			for _, r := range rows {
				change, err := base.Amount(r.Income)
				if err != nil {
					return false, err
				}
				m := domain.Movement{
					Kind: domain.MovementWallet, VenueID: string(r.TranID), Coin: r.Asset, Amount: change.Abs(),
					Status: domain.MovementDone, VenueStatus: r.Type, At: r.Time.Millis(), Raw: base.Raw(r),
				}
				if change.IsNegative() {
					m.FromWallet = domain.WalletTrading
				} else {
					m.ToWallet = domain.WalletTrading
				}
				out = append(out, m)
			}
			if len(rows) < ledgerFetchLimit {
				return true, nil
			}
			// Oldest first: the next page starts at the last time of this one.
			last := slices.MaxFunc(rows, func(a, b incomeRow) int { return a.Time.Millis().Compare(b.Time.Millis()) }).Time.Millis()
			if !last.After(from) {
				return false, fmt.Errorf("a whole page of records is of one time")
			}
			from = last
			return false, nil
		})
	})
	return out, err
}
