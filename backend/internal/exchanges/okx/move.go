package okx

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
)

// Moves between the funding and the trading account, and between a master account
// and its sub-accounts (issue #384): POST /api/v5/asset/transfer with a clientId
// of ours, by which GET /api/v5/asset/transfer-state looks it up.

// transferRefused are OKX's codes that say a transfer was not made, beyond those
// CCXT types as a refusal.
var transferRefused = map[string]bool{"50011": true, "50014": true}

// transferUnsure are OKX's codes that say nothing of the call's outcome: the
// service is unavailable or busy, or the request timed out.
var transferUnsure = map[string]bool{"50001": true, "50004": true, "50013": true, "50026": true}

// accountCodes are OKX's numbers of Gembo's wallets.
var accountCodes = map[string]string{domain.WalletFunding: "6", domain.WalletTrading: "18"}

// The transfer types.
const (
	withinAccount  = "0"
	masterToSub    = "1" // the master account's key
	subToMaster    = "2" // the master account's key
	subToMasterOwn = "3" // the sub-account's own key
)

// transferType is the type a move is, and the name of the sub-account it names.
func transferType(m domain.InternalMove) (string, string, error) {
	switch {
	case m.Kind == domain.TransferStepWallet:
		return withinAccount, "", nil
	case m.Kind != domain.TransferStepAccount:
		return "", "", fmt.Errorf("a %q step is not one of OKX's", m.Kind)
	case m.FromMaster && !m.ToMaster && m.ByMaster:
		return masterToSub, m.ToName, nil
	case m.ToMaster && !m.FromMaster && m.ByMaster:
		return subToMaster, m.FromName, nil
	case m.ToMaster && !m.FromMaster:
		return subToMasterOwn, "", nil
	}
	return "", "", errors.New("a transfer between accounts goes between a master account and a sub-account of it")
}

// SubAccount finds the sub-account of the master account whose key this is, by
// its name, or by its UID when no name is set.
func (c *Client) SubAccount(ctx context.Context, uid, name string) (string, error) {
	params := map[string]any{"limit": "100"}
	if name != "" {
		params["subAcct"] = name
	}
	if err := pacer.Wait(ctx); err != nil {
		return "", fmt.Errorf("okx sub-accounts: %w", err)
	}
	res := <-c.api.PrivateGetUsersSubaccountList(params)
	rows, err := data[struct {
		Name string    `json:"subAcct"`
		UID  base.Text `json:"uid"`
	}](res.Raw, res.Err)
	if err != nil {
		return "", fmt.Errorf("okx sub-accounts: %w", err)
	}
	for _, r := range rows {
		listed := string(r.UID)
		switch {
		case name != "" && r.Name == name:
			if listed != "" && uid != "" && listed != uid {
				return "", fmt.Errorf("okx: %w: the sub-account of that name has another UID", base.ErrNoSubAccount)
			}
			return r.Name, nil
		case name == "" && uid != "" && listed == uid && r.Name != "":
			return r.Name, nil
		}
	}
	if name == "" {
		return "", fmt.Errorf("okx: %w by its UID: set its name (gembo accounts set -venue-name)", base.ErrNoSubAccount)
	}
	return "", fmt.Errorf("okx: %w by that name", base.ErrNoSubAccount)
}

// Move sends one transfer.
func (c *Client) Move(ctx context.Context, m domain.InternalMove) (domain.MoveReceipt, error) {
	fail := func(err error) (domain.MoveReceipt, error) {
		return domain.MoveReceipt{}, fmt.Errorf("okx transfer: %w: %w", base.ErrNotSent, err)
	}
	kind, sub, err := transferType(m)
	if err != nil {
		return fail(err)
	}
	from, to := accountCodes[m.FromWallet], accountCodes[m.ToWallet]
	if from == "" || to == "" {
		return fail(fmt.Errorf("there is no transfer from a %q wallet to a %q one", m.FromWallet, m.ToWallet))
	}
	params := map[string]any{"ccy": m.Coin, "amt": m.Amount.String(), "from": from, "to": to, "type": kind, "clientId": m.ClientID}
	if kind == masterToSub || kind == subToMaster {
		if sub == "" {
			return fail(errors.New("the sub-account's name is not known"))
		}
		params["subAcct"] = sub
	}
	if err := pacer.Wait(ctx); err != nil {
		return fail(err)
	}
	res := <-c.api.PrivatePostAssetTransfer(params)
	rows, err := data[struct {
		TransID base.Text `json:"transId"`
	}](res.Raw, res.Err)
	if err == nil && (len(rows) != 1 || rows[0].TransID == "") {
		err = fmt.Errorf("%w: no transId", base.ErrUnreadableReply)
	}
	if err != nil {
		return domain.MoveReceipt{}, base.MoveError("okx transfer", err, transferRefused, transferUnsure)
	}
	// The reply states no outcome: FindMove reads it.
	return domain.MoveReceipt{VenueID: string(rows[0].TransID), Status: domain.MovePending}, nil
}

// FindMove reads the state of a transfer by our clientId.
func (c *Client) FindMove(ctx context.Context, m domain.InternalMove) (domain.MoveReceipt, error) {
	kind, _, err := transferType(m)
	if err != nil {
		return domain.MoveReceipt{}, fmt.Errorf("okx find transfer: %w", err)
	}
	if err := pacer.Wait(ctx); err != nil {
		return domain.MoveReceipt{}, fmt.Errorf("okx find transfer: %w", err)
	}
	res := <-c.api.PrivateGetAssetTransferState(map[string]any{"clientId": m.ClientID, "type": kind})
	rows, err := data[struct {
		TransID  base.Text       `json:"transId"`
		ClientID string          `json:"clientId"`
		Coin     string          `json:"ccy"`
		Amount   decimal.Decimal `json:"amt"`
		State    string          `json:"state"`
	}](res.Raw, res.Err)
	if err != nil {
		return domain.MoveReceipt{}, fmt.Errorf("okx find transfer: %w", err)
	}
	if len(rows) == 0 {
		return domain.MoveReceipt{}, base.ErrMoveNotFound
	}
	r := rows[0]
	if len(rows) != 1 || r.ClientID != m.ClientID || r.Coin != m.Coin || !r.Amount.Equal(m.Amount) {
		return domain.MoveReceipt{}, errors.New("okx find transfer: the reply is not of this transfer")
	}
	status := domain.MovePending
	switch strings.ToLower(r.State) {
	case "success":
		status = domain.MoveDone
	case "failed":
		status = domain.MoveFailed
	}
	return domain.MoveReceipt{VenueID: string(r.TransID), Status: status}, nil
}
