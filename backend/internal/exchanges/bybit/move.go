package bybit

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
)

// Moves between the funding and the unified trading account, and between a master
// account and its sub-accounts (issue #384): POST /v5/asset/transfer/
// inter-transfer and universal-transfer, each with a transferId of ours, by which
// it is looked up.

// transferIDInUse is a transferId that was used already, which says nothing of
// what became of that call.
var transferIDInUse = map[string]bool{"131214": true}

// transferRefused are Bybit's codes that say a transfer was not made.
var transferRefused = map[string]bool{
	"10003": true, "10005": true, "10006": true, "131202": true, "131203": true, "131206": true,
	"131207": true, "131208": true, "131209": true, "131210": true, "131211": true, "131212": true,
	"131215": true, "131227": true, "131228": true, "131229": true, "131231": true, "131232": true,
	"141004": true, "500010": true,
}

// accountTypes are Bybit's names of Gembo's wallets.
var accountTypes = map[string]string{domain.WalletFunding: "FUND", domain.WalletTrading: "UNIFIED"}

// transferID is our 32 hex digits in the form of a UUID, which Bybit asks for.
func transferID(clientID string) (string, error) {
	if len(clientID) != 32 {
		return "", errors.New("a transfer id is 32 hex digits")
	}
	return strings.Join([]string{clientID[:8], clientID[8:12], clientID[12:16], clientID[16:20], clientID[20:]}, "-"), nil
}

// SubAccount takes the sub-account by its UID, which is all a universal transfer
// names.
func (c *Client) SubAccount(_ context.Context, uid, _ string) (string, error) {
	if _, err := strconv.ParseInt(uid, 10, 64); err != nil {
		return "", errors.New("bybit: the sub-account's UID is not a number")
	}
	return "", nil
}

// Move sends one transfer.
func (c *Client) Move(ctx context.Context, m domain.InternalMove) (domain.MoveReceipt, error) {
	fail := func(err error) (domain.MoveReceipt, error) {
		return domain.MoveReceipt{}, fmt.Errorf("bybit transfer: %w: %w", base.ErrNotSent, err)
	}
	id, err := transferID(m.ClientID)
	if err != nil {
		return fail(err)
	}
	from, to := accountTypes[m.FromWallet], accountTypes[m.ToWallet]
	if from == "" || to == "" {
		return fail(fmt.Errorf("there is no transfer from a %q wallet to a %q one", m.FromWallet, m.ToWallet))
	}
	params := map[string]any{
		"transferId": id, "coin": m.Coin, "amount": m.Amount.String(), "fromAccountType": from, "toAccountType": to,
	}
	call := c.api.PrivatePostV5AssetTransferInterTransfer
	if m.Kind == domain.TransferStepAccount {
		call = c.api.PrivatePostV5AssetTransferUniversalTransfer
		for name, uid := range map[string]string{"fromMemberId": m.FromUID, "toMemberId": m.ToUID} {
			member, err := strconv.ParseInt(uid, 10, 64)
			if err != nil {
				return fail(errors.New("an account's UID is not a number"))
			}
			params[name] = member
		}
	}
	type result struct {
		TransferID string `json:"transferId"`
		Status     string `json:"status"`
	}
	if err := pacer.Wait(ctx); err != nil {
		return fail(err)
	}
	r, err := askNow[result](call, params)
	if err != nil {
		return domain.MoveReceipt{}, base.MoveError("bybit transfer", err, transferRefused, transferIDInUse)
	}
	receipt := domain.MoveReceipt{VenueID: r.TransferID, Status: moveStatus(r.Status)}
	if receipt.VenueID == "" {
		receipt.VenueID = id
	}
	return receipt, nil
}

func moveStatus(s string) domain.MoveStatus {
	switch strings.ToUpper(s) {
	case "SUCCESS":
		return domain.MoveDone
	case "FAILED":
		return domain.MoveFailed
	}
	return domain.MovePending
}

// FindMove reads the transfer back by its transferId.
func (c *Client) FindMove(ctx context.Context, m domain.InternalMove) (domain.MoveReceipt, error) {
	id, err := transferID(m.ClientID)
	if err != nil {
		return domain.MoveReceipt{}, fmt.Errorf("bybit find transfer: %w", err)
	}
	call := c.api.PrivateGetV5AssetTransferQueryInterTransferList
	if m.Kind == domain.TransferStepAccount {
		call = c.api.PrivateGetV5AssetTransferQueryUniversalTransferList
	}
	// The list reaches back 7 days unless told, and takes a span of 7 days at
	// most.
	from := m.SentAt.Add(-time.Hour)
	to := from.Add(7*24*time.Hour - time.Minute)
	if now := time.Now(); to.After(now) {
		to = now
	}
	type row struct {
		TransferID string          `json:"transferId"`
		Coin       string          `json:"coin"`
		Amount     decimal.Decimal `json:"amount"`
		Status     string          `json:"status"`
	}
	r, err := ask[struct {
		List base.List[row] `json:"list"`
	}](ctx, call, map[string]any{"transferId": id, "coin": m.Coin, "startTime": from.UnixMilli(), "endTime": to.UnixMilli()})
	if err != nil {
		return domain.MoveReceipt{}, fmt.Errorf("bybit find transfer: %w", err)
	}
	rows, err := r.List.All()
	if err != nil {
		return domain.MoveReceipt{}, fmt.Errorf("bybit find transfer: %w", err)
	}
	for _, row := range rows {
		if row.TransferID != id {
			continue
		}
		if row.Coin != m.Coin || !row.Amount.Equal(m.Amount) {
			return domain.MoveReceipt{}, errors.New("bybit find transfer: the transfer of that id is of another coin or amount")
		}
		return domain.MoveReceipt{VenueID: id, Status: moveStatus(row.Status)}, nil
	}
	return domain.MoveReceipt{}, base.ErrMoveNotFound
}
