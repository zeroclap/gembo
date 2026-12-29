package ccxtutil

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/pkg/pacer"
)

// fundingHistoryFields names, for each venue whose funding history Gembo reads,
// the fields of the venue's own reply (CCXT's Info) that it takes.
var fundingHistoryFields = map[string]struct {
	rate string // the rate that was paid
	// kind tells apart two payments of one second, "" where a venue has one
	// kind. Binance pays a "Special" rate on top of the "Regular" one for a
	// stock dividend.
	kind string
}{
	"aster":   {rate: "fundingRate"},
	"binance": {rate: "fundingRate", kind: "rateType"},
	"bitget":  {rate: "fundingRate"},
	"bybit":   {rate: "fundingRate"},
	"gate":    {rate: "r"},
	// HTX pays a "dividend_settlement" beside the "normal" one of a stock.
	"htx": {rate: "funding_rate", kind: "funding_fee_type"},
	// Hyperliquid's rows are at the settlement's milliseconds, a few after the
	// hour; they are kept to the second.
	"hyperliquid": {rate: "fundingRate"},
	"kucoin":      {rate: "fundingRate"},
	// OKX's fundingRate is the rate it announced; realizedRate is what was paid.
	"okx":      {rate: "realizedRate"},
	"whitebit": {rate: "fundingRate"},
}

// HasFundingHistory reports whether Gembo reads this venue's funding history.
func HasFundingHistory(exchangeID string) bool {
	_, ok := fundingHistoryFields[exchangeID]
	return ok
}

// HistoryWindow is the span of one funding history read, in the milliseconds
// venues take. It covers whole seconds, which settlements are kept in.
type HistoryWindow struct {
	SinceMs, UntilMs int64
}

// NewHistoryWindow is the window from the second of since through the second of
// until.
func NewHistoryWindow(since, until time.Time) (HistoryWindow, error) {
	if since.IsZero() || until.IsZero() {
		return HistoryWindow{}, errors.New("both since and until are required")
	}
	if until.Before(since) {
		return HistoryWindow{}, fmt.Errorf("until %s is before since %s", until.UTC(), since.UTC())
	}
	return HistoryWindow{SinceMs: since.Unix() * 1000, UntilMs: until.Unix()*1000 + 999}, nil
}

// ReadNewestFirst reads every row of w from a venue that answers with the
// newest rows of a window holding more than one page (Bybit, OKX, Gate). page
// reads at most pageSize rows from w.SinceMs through untilMs, and is called
// with an earlier untilMs until a page comes back short. Each call is one
// request and waits for its turn on the context's pacer (pacer.With).
func ReadNewestFirst(ctx context.Context, w HistoryWindow, pageSize int,
	page func(untilMs int64) ([]ccxt.FundingRateHistory, error),
) ([]ccxt.FundingRateHistory, error) {
	var all []ccxt.FundingRateHistory
	until := w.UntilMs
	for {
		if err := pacer.Wait(ctx); err != nil {
			return nil, err
		}
		rows, err := page(until)
		if err != nil {
			return nil, err
		}
		all = append(all, rows...)
		if len(rows) < pageSize {
			return all, nil
		}
		oldest, _, err := timeRange(rows)
		if err != nil {
			return nil, err
		}
		if oldest <= w.SinceMs {
			return all, nil
		}
		// A venue that stopped honouring the end of the window would answer
		// with the same page for ever.
		if oldest > until {
			return nil, fmt.Errorf("a page asked to end at %d begins at %d", until, oldest)
		}
		until = oldest - 1
	}
}

// ReadOldestFirst is ReadNewestFirst for a venue that answers with the oldest
// rows of a window (Binance). page reads at most pageSize rows from sinceMs
// through w.UntilMs. A page starts at the time the one before ended at, not
// after it: rows of several contracts share a time, and a page can end among
// them. The rows of that time are therefore read twice.
//
// A time whose rows fill a whole page cannot be got past that way. instant is
// then called with that time and the page, and returns the rows of the time that
// the page may not hold. It must fail unless the two are known to be all of
// them: reading goes on after the time, so a row missed here is never read. Its
// call is one request and waits for its turn like a page.
func ReadOldestFirst(ctx context.Context, w HistoryWindow, pageSize int,
	page func(sinceMs int64) ([]ccxt.FundingRateHistory, error),
	instant func(atMs int64, page []ccxt.FundingRateHistory) ([]ccxt.FundingRateHistory, error),
) ([]ccxt.FundingRateHistory, error) {
	var all []ccxt.FundingRateHistory
	since := w.SinceMs
	for {
		if err := pacer.Wait(ctx); err != nil {
			return nil, err
		}
		rows, err := page(since)
		if err != nil {
			return nil, err
		}
		all = append(all, rows...)
		if len(rows) < pageSize {
			return all, nil
		}
		oldest, newest, err := timeRange(rows)
		if err != nil {
			return nil, err
		}
		switch {
		case newest > since:
			since = newest
		// A venue that stopped honouring the start of the window would answer
		// with the same page for ever.
		case oldest < since:
			return nil, fmt.Errorf("a page asked to start at %d holds rows from %d to %d", since, oldest, newest)
		// Every row of the page is of since.
		default:
			if err := pacer.Wait(ctx); err != nil {
				return nil, err
			}
			rest, err := instant(since, rows)
			if err != nil {
				return nil, fmt.Errorf("a full page of %d rows at %d: %w", len(rows), since, err)
			}
			all = append(all, rest...)
			if since >= w.UntilMs {
				return all, nil
			}
			since++
		}
	}
}

// PageOrder remembers, from one read to the next, that a venue's numbered pages
// have been seen to go back in time. Its zero value has seen nothing.
type PageOrder struct{ seen atomic.Bool }

// ReadNumberedPages is ReadNewestFirst for a venue that takes no span, only the
// number of a page (Bitget): page 1 holds the newest rows, page 2 the ones
// before them, and so on. page reads one. It is called for pages 1, 2 and on,
// until one holds nothing or reaches back to w.SinceMs.
//
// One page cannot show that page 1 is the newest. A venue that paged from the
// oldest would answer page 1 with rows that reach back past any window, and the
// settlements after them would read as never paid. So until order has seen a
// page older than the one before it, the first page is never the last one read,
// and a page that is not older than the one before is an error. That also stops
// a venue that ignores the number and answers with the same page for ever.
//
// A page shorter than asked for does not end the read: a venue that capped the
// page lower would cut the history short without a sign.
func ReadNumberedPages(ctx context.Context, w HistoryWindow, order *PageOrder,
	page func(pageNo int) ([]ccxt.FundingRateHistory, error),
) ([]ccxt.FundingRateHistory, error) {
	var all []ccxt.FundingRateHistory
	var before int64 // the oldest time of the page before
	for pageNo := 1; ; pageNo++ {
		if err := pacer.Wait(ctx); err != nil {
			return nil, err
		}
		rows, err := page(pageNo)
		if err != nil {
			return nil, err
		}
		if len(rows) == 0 {
			return all, nil
		}
		all = append(all, rows...)
		oldest, newest, err := timeRange(rows)
		if err != nil {
			return nil, err
		}
		if pageNo > 1 {
			// A settlement paid between two requests moves every row along by
			// one, so a page may begin with the row the one before ended with.
			if newest > before || oldest >= before {
				return nil, fmt.Errorf("page %d holds rows from %d to %d, which are not older than the page before, from %d", pageNo, oldest, newest, before)
			}
			order.seen.Store(true)
		}
		if oldest <= w.SinceMs && order.seen.Load() {
			return all, nil
		}
		before = oldest
	}
}

// timeRange is the oldest and newest time of a page, which paging goes by.
func timeRange(rows []ccxt.FundingRateHistory) (oldest, newest int64, err error) {
	for i, row := range rows {
		if row.Timestamp == nil || *row.Timestamp <= 0 {
			return 0, 0, fmt.Errorf("a row of %q has no settlement time", DerefString(row.Symbol))
		}
		if i == 0 || *row.Timestamp < oldest {
			oldest = *row.Timestamp
		}
		if i == 0 || *row.Timestamp > newest {
			newest = *row.Timestamp
		}
	}
	return oldest, newest, nil
}

// StatedNumber reads a number of a venue's raw reply (CCXT's Info) as the venue
// wrote it, not from the float CCXT parses it into. A venue that sends numbers
// as text gives a string. A venue that sends JSON numbers (KuCoin) gives what
// CCXT keeps of them: a string for a number written with an exponent, an int64
// for a whole number and a float64 for the rest, whose shortest form is the
// venue's text again.
func StatedNumber(v any) (decimal.Decimal, error) {
	switch n := v.(type) {
	case string:
		d, err := decimal.NewFromString(n)
		if err != nil {
			return decimal.Zero, fmt.Errorf("is %q, not a number", n)
		}
		return d, nil
	case float64:
		return decimal.NewFromFloat(n), nil
	case int64:
		return decimal.NewFromInt(n), nil
	case int:
		return decimal.NewFromInt(int64(n)), nil
	}
	return decimal.Zero, fmt.Errorf("is %v (%T), not a number", v, v)
}

// MapFundingHistory maps CCXT's rows to the settlements inside w: oldest first
// and then by symbol, one per symbol and second. The same payment read twice
// counts once, and two kinds of payment at one second are added up. A row that
// states no paid rate is an error: leaving it out would read as nothing paid.
func MapFundingHistory(rows []ccxt.FundingRateHistory, exchangeID string, w HistoryWindow) ([]domain.FundingSettlement, error) {
	fields, ok := fundingHistoryFields[exchangeID]
	if !ok {
		return nil, fmt.Errorf("no funding history mapping for %q", exchangeID)
	}
	type settlement struct {
		symbol string
		second int64
	}
	paid := map[settlement]map[string]decimal.Decimal{} // by kind
	for _, row := range rows {
		symbol := DerefString(row.Symbol)
		if symbol == "" {
			return nil, errors.New("a row has no symbol")
		}
		if row.Timestamp == nil || *row.Timestamp <= 0 {
			return nil, fmt.Errorf("a row of %s has no settlement time", symbol)
		}
		if *row.Timestamp < w.SinceMs || *row.Timestamp > w.UntilMs {
			continue
		}
		rate, err := StatedNumber(row.Info[fields.rate])
		if err != nil {
			return nil, fmt.Errorf("%s at %d: %s %w", symbol, *row.Timestamp, fields.rate, err)
		}
		var kind string
		if fields.kind != "" {
			kind, _ = row.Info[fields.kind].(string)
		}
		key := settlement{symbol, *row.Timestamp / 1000}
		if paid[key] == nil {
			paid[key] = map[string]decimal.Decimal{}
		}
		paid[key][kind] = rate
	}

	out := make([]domain.FundingSettlement, 0, len(paid))
	for key, kinds := range paid {
		var total decimal.Decimal
		for _, rate := range kinds {
			total = total.Add(rate)
		}
		out = append(out, domain.FundingSettlement{
			ExchangeID: exchangeID,
			Symbol:     key.symbol,
			SettledAt:  time.Unix(key.second, 0).UTC(),
			Rate:       total,
		})
	}
	slices.SortFunc(out, func(a, b domain.FundingSettlement) int {
		if c := a.SettledAt.Compare(b.SettledAt); c != 0 {
			return c
		}
		return strings.Compare(a.Symbol, b.Symbol)
	})
	return out, nil
}
