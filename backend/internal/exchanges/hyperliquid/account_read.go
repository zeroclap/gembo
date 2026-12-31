package hyperliquid

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
)

// What a key is, what its account holds and what moved (issue #374). An account
// is a wallet on a chain, so its id is the main wallet's address. Every read is
// an unsigned request about it.

// role is what an address is on Hyperliquid (userRole).
type role struct {
	Role string `json:"role"`
	Data struct {
		User   string `json:"user"`   // the account an API wallet acts for
		Master string `json:"master"` // of a sub-account
	} `json:"data"`
}

func (c *Client) roleOf(ctx context.Context, address string) (role, error) {
	var r role
	if err := pacer.Wait(ctx); err != nil {
		return r, err
	}
	err := c.askAccount("userRole", map[string]any{"user": strings.ToLower(address)}, &r)
	if err == nil && r.Role == "" {
		err = fmt.Errorf("userRole: %w: it states no role", errUnreadable)
	}
	return r, err
}

// InspectKey asks what the API wallet and the account are. An API wallet may
// trade and never withdraw; what else it may do is not stated.
func (c *Client) InspectKey(ctx context.Context) (domain.KeyInfo, error) {
	fail := func(err error) (domain.KeyInfo, error) {
		return domain.KeyInfo{}, fmt.Errorf("hyperliquid inspect key: %w", err)
	}
	if !c.HasCredentials() {
		return fail(errNoCredential)
	}
	account, err := c.roleOf(ctx, c.account)
	if err != nil {
		return fail(err)
	}
	agent, err := c.roleOf(ctx, c.agent)
	if err != nil {
		return fail(err)
	}
	// An API wallet of a master account acts for its sub-accounts too.
	owner := agent.Data.User
	if agent.Role != "agent" || (!strings.EqualFold(owner, c.account) &&
		(account.Role != "subAccount" || !strings.EqualFold(owner, account.Data.Master))) {
		return fail(base.Unavailable{Reason: "Hyperliquid does not know the API wallet as one of this account"})
	}
	yes, no := true, false
	info := domain.KeyInfo{
		AccountUID: strings.ToLower(c.account), Kind: domain.VenueAccountWallet,
		Read: &yes, Trade: &yes, Withdraw: &no, Permissions: []string{"agent"},
	}
	if account.Role == "subAccount" {
		info.Kind, info.ParentUID = domain.VenueAccountSub, strings.ToLower(account.Data.Master)
	}
	return info, nil
}

// Wallets reads the spot and the perpetuals balance, which are one wallet on an
// account that keeps them together.
func (c *Client) Wallets(ctx context.Context) []domain.Wallet {
	both := func(err error) []domain.Wallet {
		return []domain.Wallet{base.ReadWallet(domain.WalletSpot, nil, err), base.ReadWallet(domain.WalletTrading, nil, err)}
	}
	if err := pacer.Wait(ctx); err != nil {
		return both(err)
	}
	shared, err := c.oneBalance()
	if err != nil {
		return both(err)
	}
	spot, spotErr := c.spotWallet(ctx)
	if shared {
		return []domain.Wallet{base.ReadWallet(domain.WalletTrading, spot, spotErr)}
	}
	var perp []domain.WalletAmount
	perpErr := pacer.Wait(ctx)
	if perpErr == nil {
		var total, free decimal.Decimal
		total, free, perpErr = c.perpBalance()
		perp = []domain.WalletAmount{{Coin: settleCoin, Total: total, Free: decimal.NewNullDecimal(free)}}
	}
	return []domain.Wallet{
		base.ReadWallet(domain.WalletSpot, spot, spotErr),
		base.ReadWallet(domain.WalletTrading, perp, perpErr),
	}
}

func (c *Client) spotWallet(ctx context.Context) ([]domain.WalletAmount, error) {
	if err := pacer.Wait(ctx); err != nil {
		return nil, err
	}
	var state struct {
		Balances base.List[struct {
			Coin  string    `json:"coin"`
			Total base.Text `json:"total"`
			Hold  base.Text `json:"hold"`
		}] `json:"balances"`
	}
	if err := c.askAccount("spotClearinghouseState", nil, &state); err != nil {
		return nil, err
	}
	rows, err := state.Balances.All()
	if err != nil {
		return nil, err
	}
	out := make([]domain.WalletAmount, 0, len(rows))
	for _, b := range rows {
		total, err := base.Amount(b.Total)
		if err != nil {
			return nil, err
		}
		hold, err := base.Amount(b.Hold)
		if err != nil {
			return nil, err
		}
		out = append(out, domain.WalletAmount{Coin: b.Coin, Total: total, Free: decimal.NewNullDecimal(total.Sub(hold))})
	}
	return out, nil
}

// Networks is not served: money goes in and out through the venue's bridges.
func (c *Client) Networks(context.Context, []string) ([]domain.CoinNetwork, error) {
	return nil, base.Unavailable{Reason: "Hyperliquid moves money through its own bridges, which are not covered yet"}
}

// Addresses is not served, for the same reason.
func (c *Client) Addresses(context.Context, base.AddressQuery) ([]domain.DepositAddress, error) {
	return nil, base.Unavailable{Reason: "Hyperliquid credits the wallet that paid its bridge: the account has no deposit address of its own"}
}

// walletOfDex is the wallet a "send" names by a dex.
func walletOfDex(dex string, shared bool) string {
	switch {
	case dex == "" || shared:
		return domain.WalletTrading
	case dex == "spot":
		return domain.WalletSpot
	}
	return "dex " + dex
}

// movement is what the transfer was to account, and false when it was no movement
// of money: a reward, or a row of another kind.
func (t transfer) movement(account string, shared bool) (domain.Movement, bool) {
	sent, received := strings.EqualFold(t.User, account), strings.EqualFold(t.Destination, account)
	spot := walletOfDex("spot", shared)
	m := domain.Movement{Coin: settleCoin, Amount: t.USDC, Address: t.Destination}
	if t.Fee.IsPositive() {
		m.Fee, m.FeeCoin = decimal.NewNullDecimal(t.Fee), base.FirstNonEmpty(t.FeeToken, settleCoin)
	}
	between := func(from, to string) {
		m.Kind = domain.MovementAccount
		if sent && received {
			m.Kind, m.Address = domain.MovementWallet, ""
		}
		if sent {
			m.FromWallet = from
		}
		if received {
			m.ToWallet = to
		}
	}
	switch t.Type {
	case "deposit":
		m.Kind, m.ToWallet = domain.MovementDeposit, domain.WalletTrading
	case "withdraw":
		m.Kind, m.FromWallet = domain.MovementWithdrawal, domain.WalletTrading
	case "accountClassTransfer":
		m.Kind, m.FromWallet, m.ToWallet = domain.MovementWallet, spot, domain.WalletTrading
		if !t.ToPerp {
			m.FromWallet, m.ToWallet = domain.WalletTrading, spot
		}
	case "internalTransfer", "subAccountTransfer":
		between(domain.WalletTrading, domain.WalletTrading)
	case "spotTransfer":
		m.Coin, m.Amount = t.Token, t.Amount
		between(spot, spot)
	case "send":
		m.Coin, m.Amount = t.Token, t.Amount
		between(walletOfDex(t.SourceDex, shared), walletOfDex(t.DestinationDex, shared))
	case "vaultDeposit":
		m.Kind, m.FromWallet, m.ToWallet = domain.MovementWallet, domain.WalletTrading, "vault"
	case "vaultWithdraw":
		m.Kind, m.FromWallet, m.ToWallet, m.Amount = domain.MovementWallet, "vault", domain.WalletTrading, t.NetWithdrawnUSD
	default:
		return m, false
	}
	return m, true
}

// Movements reads userNonFundingLedgerUpdates, oldest first, which holds every
// kind. A movement's id is the key its row has in the ledger.
func (c *Client) Movements(ctx context.Context, q base.MovementQuery) ([]domain.Movement, error) {
	fail := func(err error) ([]domain.Movement, error) {
		return nil, fmt.Errorf("hyperliquid %s movements: %w", q.Kind, err)
	}
	if err := pacer.Wait(ctx); err != nil {
		return fail(err)
	}
	shared, err := c.oneBalance()
	if err != nil {
		return fail(err)
	}
	var out []domain.Movement
	s := span{since: q.Since, until: q.Until}
	err = base.ReadPages(ctx, func() (bool, error) {
		var reply []json.RawMessage
		if err := c.askAccount("userNonFundingLedgerUpdates", s.params(), &reply); err != nil {
			return false, err
		}
		last := s.since
		for _, raw := range reply {
			var row struct {
				Time  int64           `json:"time"`
				Hash  string          `json:"hash"`
				Delta json.RawMessage `json:"delta"`
			}
			var t transfer
			var info map[string]any
			err := json.Unmarshal(raw, &row)
			if err == nil {
				err = json.Unmarshal(row.Delta, &t)
			}
			if err == nil {
				err = json.Unmarshal(raw, &info)
			}
			if err != nil || row.Time <= 0 || t.Type == "" {
				return false, fmt.Errorf("userNonFundingLedgerUpdates: %w: a row lacks its time or type", errUnreadable)
			}
			at := time.UnixMilli(row.Time).UTC()
			if at.After(last) {
				last = at
			}
			m, ok := t.movement(c.account, shared)
			if !ok || m.Kind != q.Kind {
				continue
			}
			m.VenueID, m.TxID, m.At, m.Raw = base.LedgerKey(info), row.Hash, at, raw
			m.Status, m.VenueStatus = domain.MovementDone, t.Type
			out = append(out, m)
		}
		if len(reply) < fundingPageMax {
			return true, nil
		}
		if !last.After(s.since) {
			return false, fmt.Errorf("a whole page of records is of one time")
		}
		s.since = last
		return false, nil
	})
	if err == nil {
		out, err = base.UniqueMovements(out)
	}
	if err != nil {
		return fail(err)
	}
	return out, nil
}
