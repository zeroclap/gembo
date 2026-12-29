package positionmanager

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/pkg/pnl"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// This file reads each venue's own ledger and records the equity of each account,
// so that Gembo's P&L can be reconciled with what the venues say (issue #70). Like
// the fill sync it only reads, through clients that can send nothing.
//
// A ledger is read for every credential a recent or open position used, whole
// positions or not: a transfer or a fee of an order Gembo did not send moves the
// balance too, and the account's equity change is explained only with them.
// What has been read whole is recorded as coverage; a span that could not be
// read whole is not claimed, and the comparison says so.

const (
	// ledgerSyncInterval is how often each account's ledger is read.
	ledgerSyncInterval = 5 * time.Minute
	// equityInterval is how often an account's equity is recorded.
	equityInterval = time.Hour
	// ledgerListingDelay is how long a venue may take to list a row: what is
	// newer than this is read again before it is claimed as covered.
	ledgerListingDelay = 2 * time.Minute
	// ledgerOverlap is how much of what was read before is read again, so that a
	// row at the edge is not missed.
	ledgerOverlap = time.Minute
	// ledgerMinSpan is the shortest span a full page is split into halves for.
	ledgerMinSpan = time.Minute
	// ledgerMaxRequests bounds the requests one read of one account may make.
	ledgerMaxRequests = 24
	// ledgerReadTimeout bounds one read of one account.
	ledgerReadTimeout = 2 * time.Minute
)

// ledgerReader reads a span of one account's ledger, in as many requests as the
// venue's page size needs.
type ledgerReader struct {
	ex       base.PrivateExchange
	requests int
	entries  []base.LedgerEntry
}

// read asks for the rows between since and until. A page the venue says may be
// cut off is asked for again in two halves, so that no direction of paging has to
// be assumed. It reports whether the whole span was read.
func (r *ledgerReader) read(ctx context.Context, since, until time.Time) (bool, error) {
	if r.requests >= ledgerMaxRequests {
		return false, nil
	}
	r.requests++
	page, err := r.ex.FetchLedger(ctx, base.LedgerQuery{Since: since, Until: until})
	if err != nil {
		return false, err
	}
	r.entries = append(r.entries, page.Entries...)
	if !page.Full {
		return true, nil
	}
	if until.Sub(since) <= ledgerMinSpan {
		return false, nil // more rows in a minute than a page holds
	}
	mid := since.Add(until.Sub(since) / 2)
	first, err := r.read(ctx, since, mid)
	if err != nil {
		return false, err
	}
	second, err := r.read(ctx, mid, until)
	if err != nil {
		return false, err
	}
	return first && second, nil
}

// accountExchange is a client of the account that can send nothing.
func (t *Trader) accountExchange(ctx context.Context, a domain.LedgerAccount) (base.PrivateExchange, error) {
	// legExchange builds a client for the credential a position names for a leg.
	stand := &domain.Position{UserID: a.UserID, LongCredentialID: a.CredentialID, LongExchangeID: a.ExchangeID}
	return t.readingExchangeForLeg(ctx, stand, "long")
}

// syncLedger reads what an account's ledger has gained since it was last read and
// records how far it has been read whole.
func (t *Trader) syncLedger(ctx context.Context, a domain.LedgerAccount, now time.Time) error {
	ex, err := t.accountExchange(ctx, a)
	if err != nil {
		return fmt.Errorf("client: %w", err)
	}
	coverage, err := t.ledger.ListLedgerCoverage(ctx, a.UserID)
	if err != nil {
		return fmt.Errorf("list coverage: %w", err)
	}

	// A venue answers for about a week at a time.
	since := now.Add(-tradeLookback)
	for _, c := range coverage {
		if c.CredentialID == a.CredentialID && c.To.Add(-ledgerOverlap).After(since) {
			since = c.To.Add(-ledgerOverlap)
		}
	}
	readTo := now.Add(-ledgerListingDelay)
	if !readTo.After(since) {
		return nil
	}

	readCtx, cancel := context.WithTimeout(ctx, ledgerReadTimeout)
	defer cancel()
	r := &ledgerReader{ex: ex}
	whole, readErr := r.read(readCtx, since, now)

	// What was read is kept, even when the rest was not.
	rows := make([]domain.LedgerEntry, 0, len(r.entries))
	for _, e := range r.entries {
		rows = append(rows, e.Domain(a))
	}
	if err := t.ledger.SaveLedgerEntries(ctx, rows); err != nil {
		return errors.Join(readErr, fmt.Errorf("save rows: %w", err))
	}
	if readErr != nil {
		return fmt.Errorf("read ledger: %w", readErr)
	}
	if !whole {
		t.logger.Warn("ledger not read whole: more rows than the requests allowed",
			"exchange", a.ExchangeID, "credential_id", a.CredentialID, "from", since, "to", now)
		return nil
	}
	err = t.ledger.ExtendLedgerCoverage(ctx, domain.LedgerCoverage{
		UserID: a.UserID, CredentialID: a.CredentialID, ExchangeID: a.ExchangeID, From: since, To: readTo,
	})
	if err != nil {
		return fmt.Errorf("extend coverage: %w", err)
	}
	return nil
}

// snapshotEquity records the balance of an account in each currency its positions
// settle in, with how many of Gembo's positions held exposure on it.
func (t *Trader) snapshotEquity(
	ctx context.Context,
	a domain.LedgerAccount,
	reason domain.EquityReason,
	positionID string,
	now time.Time,
) error {
	ex, err := t.accountExchange(ctx, a)
	if err != nil {
		return fmt.Errorf("client: %w", err)
	}
	readCtx, cancel := context.WithTimeout(ctx, ledgerReadTimeout)
	defer cancel()
	balances, err := ex.FetchBalance(readCtx)
	if err != nil {
		return fmt.Errorf("fetch balance: %w", err)
	}
	open, err := t.ledger.CountOpenPositionsOnCredential(ctx, a.UserID, a.CredentialID)
	if err != nil {
		return fmt.Errorf("count open positions: %w", err)
	}

	currencies := a.Currencies
	if len(currencies) == 0 {
		currencies = []string{ccxtutil.SettleAssetOf(a.ExchangeID)}
	}
	var failed []error
	for _, currency := range currencies {
		var found *base.Balance
		for i := range balances {
			if balances[i].Currency == currency {
				found = &balances[i]
				break
			}
		}
		if found == nil {
			// Nothing held in it, which a venue states by leaving it out.
			continue
		}
		snap := &domain.EquitySnapshot{
			UserID: a.UserID, CredentialID: a.CredentialID, ExchangeID: a.ExchangeID,
			TakenAt: now.UTC(), Reason: reason, PositionID: positionID, Currency: currency,
			Total: found.Total, Free: found.Free, Used: found.Used, OpenPositions: open,
		}
		if err := t.ledger.SaveEquitySnapshot(ctx, snap); err != nil {
			failed = append(failed, fmt.Errorf("save snapshot: %w", err))
		}
	}
	return errors.Join(failed...)
}

// ledgerJob is a position whose accounts are looked at once it has settled.
type ledgerJob struct {
	due time.Time
}

// runLedgerSync keeps the ledgers and the equity snapshots up to date until ctx is
// cancelled: every account on a timer, and the accounts of a position when it
// opens or closes.
func (t *Trader) runLedgerSync(ctx context.Context) error {
	pubsub := t.redis.PSubscribe(ctx, rediskey.UserPositionUpdatesPattern())
	defer func() { _ = pubsub.Close() }()
	ch := pubsub.Channel()

	// Statuses already recorded for a position, so that a close announced three
	// times is recorded once.
	var seen sync.Map
	jobs := map[domain.PositionRef]ledgerJob{}

	t.ledgerSweep(ctx, time.Now(), true)
	sweepTick := time.NewTicker(ledgerSyncInterval)
	defer sweepTick.Stop()
	equityTick := time.NewTicker(equityInterval)
	defer equityTick.Stop()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case msg, ok := <-ch:
			if !ok {
				return nil
			}
			ref := domain.PositionRef{UserID: rediskey.UserIDFromChannel(msg.Channel), PositionID: msg.Payload}
			if ref.UserID != "" && ref.PositionID != "" {
				jobs[ref] = ledgerJob{due: time.Now().Add(fillSyncDelay)}
			}
		case now := <-sweepTick.C:
			t.ledgerSweep(ctx, now, false)
		case now := <-equityTick.C:
			t.equitySweep(ctx, now)
		case now := <-tick.C:
			for ref, job := range jobs {
				if now.Before(job.due) || ctx.Err() != nil {
					continue
				}
				delete(jobs, ref)
				t.positionLedger(ctx, ref, &seen, now)
			}
		}
	}
}

// ledgerAccounts returns the credentials worth reading.
func (t *Trader) ledgerAccounts(ctx context.Context, now time.Time) []domain.LedgerAccount {
	accounts, err := t.ledger.LedgerAccounts(ctx, now.Add(-fillSweepWindow))
	if err != nil {
		t.logger.Warn("ledger sync: list accounts", "error", err)
		return nil
	}
	return accounts
}

// ledgerSweep reads the ledger of every account, and with first set records the
// equity of each too, so that the first comparison has a baseline.
func (t *Trader) ledgerSweep(ctx context.Context, now time.Time, first bool) {
	for _, a := range t.ledgerAccounts(ctx, now) {
		if ctx.Err() != nil {
			return
		}
		if err := t.syncLedger(ctx, a, time.Now()); err != nil {
			t.logger.Warn("ledger sync", "exchange", a.ExchangeID, "credential_id", a.CredentialID, "error", err)
		}
		if first {
			if err := t.snapshotEquity(ctx, a, domain.EquityReasonPeriodic, "", time.Now()); err != nil {
				t.logger.Warn("equity snapshot", "exchange", a.ExchangeID, "credential_id", a.CredentialID, "error", err)
			}
		}
	}
}

// equitySweep records the equity of every account.
func (t *Trader) equitySweep(ctx context.Context, now time.Time) {
	for _, a := range t.ledgerAccounts(ctx, now) {
		if ctx.Err() != nil {
			return
		}
		if err := t.snapshotEquity(ctx, a, domain.EquityReasonPeriodic, "", time.Now()); err != nil {
			t.logger.Warn("equity snapshot", "exchange", a.ExchangeID, "credential_id", a.CredentialID, "error", err)
		}
	}
}

// positionLedger records the equity of both accounts of a position that has just
// opened or closed, and on a close reads their ledgers so that the comparison of
// the position is as new as its close.
func (t *Trader) positionLedger(ctx context.Context, ref domain.PositionRef, seen *sync.Map, now time.Time) {
	p, err := t.store.GetPosition(ctx, ref.UserID, ref.PositionID)
	if err != nil || p == nil {
		if err != nil {
			t.logger.Warn("ledger sync: get position", "position_id", ref.PositionID, "error", err)
		}
		return
	}
	var reason domain.EquityReason
	switch p.Status {
	case domain.PositionStatusOpen:
		reason = domain.EquityReasonOpen
	case domain.PositionStatusClosed:
		reason = domain.EquityReasonClose
	default:
		return
	}
	if _, done := seen.LoadOrStore(p.ID+"/"+string(p.Status), true); done {
		return
	}

	accounts := []domain.LedgerAccount{
		{UserID: p.UserID, CredentialID: p.LongCredentialID, ExchangeID: p.LongExchangeID},
		{UserID: p.UserID, CredentialID: p.ShortCredentialID, ExchangeID: p.ShortExchangeID},
	}
	// Both balances are read before either ledger, and each snapshot carries the
	// time of its own read: reading a ledger takes seconds, in which another
	// position can trade, and a snapshot dated before that trade but holding the
	// balance after it makes the equity comparison report a difference.
	for i := range accounts {
		accounts[i].Currencies = []string{pnl.SettleCurrency(accounts[i].ExchangeID, p.Symbol)}
		if err := t.snapshotEquity(ctx, accounts[i], reason, p.ID, time.Now()); err != nil {
			t.logger.Warn("equity snapshot", "position_id", p.ID, "exchange", accounts[i].ExchangeID, "error", err)
		}
	}
	if reason != domain.EquityReasonClose {
		return
	}
	for _, a := range accounts {
		if err := t.syncLedger(ctx, a, now); err != nil {
			t.logger.Warn("ledger sync", "position_id", p.ID, "exchange", a.ExchangeID, "error", err)
		}
	}
}
