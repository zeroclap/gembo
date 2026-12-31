package binance

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
)

// Moves between the spot, funding and USDT-M futures wallets, and between a
// master account and its sub-accounts (issue #384): POST /sapi/v1/asset/transfer,
// which takes no id of ours, and the master account's POST /sapi/v1/sub-account/
// universalTransfer, which takes a clientTranId and names sub-accounts by their
// email. A sub-account's own key is never used: the permission that would let it
// send to its master account is the one that lets it trade.

// transferRefused are Binance's codes that say a transfer was not made. -1006
// and -1007, an unexpected reply and a timeout, say nothing, as Binance states.
var transferRefused = map[string]bool{
	"-1002": true, "-1003": true, "-1013": true, "-1021": true, "-1022": true, "-1100": true, "-1101": true,
	"-1102": true, "-1103": true, "-1104": true, "-1105": true, "-1106": true, "-1111": true, "-1130": true,
	"-2014": true, "-2015": true, "-5013": true,
}

// transferUnsure are codes that say nothing of the call's outcome.
var transferUnsure = map[string]bool{"-1000": true, "-1001": true, "-1006": true, "-1007": true}

// walletMoveType is the transfer type from one wallet to another.
func walletMoveType(from, to string) (string, bool) {
	for _, w := range walletMoves {
		if w.from == from && w.to == to {
			return w.kind, true
		}
	}
	return "", false
}

// subAccountTypes are Binance's names of the wallets that a transfer between
// accounts takes. The funding wallet is none of them.
var subAccountTypes = map[string]string{domain.WalletSpot: "SPOT", domain.WalletTrading: "USDT_FUTURE"}

type sapiCall = func(args ...any) <-chan ccxt.AsyncResult[any]

// send makes one POST that moves money, and reads the id the reply gives it.
func send(ctx context.Context, call sapiCall, params map[string]any) (string, error) {
	if err := pacer.Wait(ctx); err != nil {
		return "", fmt.Errorf("binance transfer: %w: %w", base.ErrNotSent, err)
	}
	res := <-call(params)
	reply, err := base.DecodeReply[struct {
		TranID base.Text `json:"tranId"`
	}](res.Value, res.Err)
	if err == nil && (reply.TranID == "" || reply.TranID == "0") {
		err = fmt.Errorf("%w: no tranId", base.ErrUnreadableReply)
	}
	if err != nil {
		return "", base.MoveError("binance transfer", err, transferRefused, transferUnsure)
	}
	return string(reply.TranID), nil
}

// SubAccount reads GET /sapi/v1/sub-account/list for the email the sub-account
// is named by. Binance states no id of a sub-account that its own accounts can
// be matched with, so the email is the operator's word, checked to be one of the
// master account's.
func (c *Client) SubAccount(ctx context.Context, _, email string) (string, error) {
	if email == "" {
		return "", fmt.Errorf("binance: %w: the sub-account's email is not set (gembo accounts set -venue-name)", base.ErrNoSubAccount)
	}
	if err := pacer.Wait(ctx); err != nil {
		return "", fmt.Errorf("binance sub-accounts: %w", err)
	}
	res := <-c.api.SapiGetSubAccountList(map[string]any{"email": email})
	r, err := base.DecodeReply[struct {
		SubAccounts base.List[struct {
			Email string `json:"email"`
		}] `json:"subAccounts"`
	}](res.Value, res.Err)
	if err != nil {
		return "", fmt.Errorf("binance sub-accounts: %w", err)
	}
	rows, err := r.SubAccounts.All()
	if err != nil {
		return "", fmt.Errorf("binance sub-accounts: %w", err)
	}
	for _, row := range rows {
		if strings.EqualFold(row.Email, email) {
			return row.Email, nil
		}
	}
	return "", fmt.Errorf("binance: %w by that email", base.ErrNoSubAccount)
}

// Move sends one transfer. Binance states no outcome in its reply, so what it
// takes is pending until FindMove reads it.
func (c *Client) Move(ctx context.Context, m domain.InternalMove) (domain.MoveReceipt, error) {
	fail := func(format string, args ...any) (domain.MoveReceipt, error) {
		return domain.MoveReceipt{}, fmt.Errorf("binance transfer: %w: %s", base.ErrNotSent, fmt.Sprintf(format, args...))
	}
	var id string
	var err error
	switch m.Kind {
	case domain.TransferStepWallet:
		kind, ok := walletMoveType(m.FromWallet, m.ToWallet)
		if !ok {
			return fail("there is no transfer from a %q wallet to a %q one", m.FromWallet, m.ToWallet)
		}
		id, err = send(ctx, c.api.SapiPostAssetTransfer, map[string]any{"type": kind, "asset": m.Coin, "amount": m.Amount.String()})
	case domain.TransferStepAccount:
		from, to := subAccountTypes[m.FromWallet], subAccountTypes[m.ToWallet]
		if from == "" || to == "" || from == "USDT_FUTURE" && to == "USDT_FUTURE" {
			return fail("a transfer between accounts goes from or to a spot wallet, not from %q to %q", m.FromWallet, m.ToWallet)
		}
		params := map[string]any{
			"fromAccountType": from, "toAccountType": to, "asset": m.Coin, "amount": m.Amount.String(), "clientTranId": m.ClientID,
		}
		// An end with no email is the master account.
		if !m.FromMaster {
			if m.FromName == "" {
				return fail("the sub-account's email is not set")
			}
			params["fromEmail"] = m.FromName
		}
		if !m.ToMaster {
			if m.ToName == "" {
				return fail("the sub-account's email is not set")
			}
			params["toEmail"] = m.ToName
		}
		id, err = send(ctx, c.api.SapiPostSubAccountUniversalTransfer, params)
	default:
		return fail("a %q step is not one of Binance's", m.Kind)
	}
	if err != nil {
		return domain.MoveReceipt{}, err
	}
	return domain.MoveReceipt{VenueID: id, Status: domain.MovePending}, nil
}

// lookupBefore and lookupAfter bound the time of a transfer that is looked for
// without its tranId.
const (
	lookupBefore = 2 * time.Minute
	lookupAfter  = 10 * time.Minute
)

// FindMove reads a move between wallets back from the history of its type, by
// its tranId, or, when the reply was lost, the one transfer of the same coin and
// amount around the time it was sent that is no other move's. A move between
// accounts is looked up by its clientTranId.
func (c *Client) FindMove(ctx context.Context, m domain.InternalMove) (domain.MoveReceipt, error) {
	if m.Kind == domain.TransferStepAccount {
		return c.findAccountMove(ctx, m)
	}
	kind, ok := walletMoveType(m.FromWallet, m.ToWallet)
	if !ok {
		return domain.MoveReceipt{}, errors.New("binance find transfer: no such type of transfer")
	}
	from, to := m.SentAt.Add(-lookupBefore), m.SentAt.Add(lookupAfter)
	if err := pacer.Wait(ctx); err != nil {
		return domain.MoveReceipt{}, fmt.Errorf("binance find transfer: %w", err)
	}
	res := <-c.api.SapiGetAssetTransfer(map[string]any{
		"type": kind, "startTime": from.UnixMilli(), "endTime": to.UnixMilli(), "size": transferPage,
	})
	reply, err := base.DecodeReply[struct {
		Total base.Text              `json:"total"`
		Rows  base.List[transferRow] `json:"rows"`
	}](res.Value, res.Err)
	if err != nil {
		return domain.MoveReceipt{}, fmt.Errorf("binance find transfer: %w", err)
	}
	// Without a transfer Binance states a total of 0 and no rows.
	if reply.Total == "0" {
		return domain.MoveReceipt{}, base.ErrMoveNotFound
	}
	rows, err := reply.Rows.All()
	if err != nil {
		return domain.MoveReceipt{}, fmt.Errorf("binance find transfer: %w", err)
	}
	var found []transferRow
	for _, r := range rows {
		id := string(r.TranID)
		if m.VenueID != "" {
			if id == m.VenueID {
				found = append(found, r)
			}
			continue
		}
		amount, err := base.Amount(r.Amount)
		if err != nil {
			return domain.MoveReceipt{}, fmt.Errorf("binance find transfer: %w", err)
		}
		if r.Asset == m.Coin && amount.Equal(m.Amount) && !r.Time.Millis().Before(from) && !r.Time.Millis().After(to) &&
			!known(m.Known, id) {
			found = append(found, r)
		}
	}
	switch {
	case len(found) == 0 && len(rows) >= transferPage:
		return domain.MoveReceipt{}, errors.New("binance find transfer: more transfers than one read may take")
	case len(found) == 0:
		return domain.MoveReceipt{}, base.ErrMoveNotFound
	case len(found) > 1:
		return domain.MoveReceipt{}, errors.New("binance find transfer: more than one transfer fits it")
	}
	return domain.MoveReceipt{VenueID: string(found[0].TranID), Status: moveStatus(found[0].Status)}, nil
}

func known(ids []string, id string) bool {
	for _, k := range ids {
		if k == id {
			return true
		}
	}
	return false
}

func moveStatus(s string) domain.MoveStatus {
	switch transferStatus(s) {
	case domain.MovementDone:
		return domain.MoveDone
	case domain.MovementFailed:
		return domain.MoveFailed
	}
	return domain.MovePending
}

func (c *Client) findAccountMove(ctx context.Context, m domain.InternalMove) (domain.MoveReceipt, error) {
	// The master account lists its own transfers out unless an end is named.
	params := map[string]any{
		"clientTranId": m.ClientID, "startTime": m.SentAt.Add(-time.Hour).UnixMilli(),
		"endTime": m.SentAt.Add(6 * 24 * time.Hour).UnixMilli(),
	}
	switch {
	case !m.FromMaster:
		params["fromEmail"] = m.FromName
	case !m.ToMaster:
		params["toEmail"] = m.ToName
	}
	if err := pacer.Wait(ctx); err != nil {
		return domain.MoveReceipt{}, fmt.Errorf("binance find transfer: %w", err)
	}
	res := <-c.api.SapiGetSubAccountUniversalTransfer(params)
	type row struct {
		TranID       base.Text       `json:"tranId"`
		ClientTranID string          `json:"clientTranId"`
		Asset        string          `json:"asset"`
		Amount       decimal.Decimal `json:"amount"`
		Status       string          `json:"status"`
	}
	reply, err := base.DecodeReply[struct {
		Total  base.Text      `json:"totalCount"`
		Result base.List[row] `json:"result"`
	}](res.Value, res.Err)
	if err != nil {
		return domain.MoveReceipt{}, fmt.Errorf("binance find transfer: %w", err)
	}
	if reply.Total == "0" {
		return domain.MoveReceipt{}, base.ErrMoveNotFound
	}
	rows, err := reply.Result.All()
	if err != nil {
		return domain.MoveReceipt{}, fmt.Errorf("binance find transfer: %w", err)
	}
	for _, r := range rows {
		if r.ClientTranID != m.ClientID {
			continue
		}
		if r.Asset != m.Coin || !r.Amount.Equal(m.Amount) {
			return domain.MoveReceipt{}, errors.New("binance find transfer: the transfer of that id is of another coin or amount")
		}
		return domain.MoveReceipt{VenueID: string(r.TranID), Status: moveStatus(r.Status)}, nil
	}
	return domain.MoveReceipt{}, base.ErrMoveNotFound
}
