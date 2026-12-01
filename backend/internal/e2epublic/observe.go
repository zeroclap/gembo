package e2epublic

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

const (
	fundingPollEvery   = time.Second
	readbackAttempts   = 20
	readbackRetryDelay = 50 * time.Millisecond
	maxAPIErrorSamples = 5
)

// Reader is the part of the Redis store the readback needs: the values the
// collector stored, read directly rather than through the API.
type Reader interface {
	GetMarket(ctx context.Context, exchangeID, symbol string) (*domain.Market, error)
	GetTicker(ctx context.Context, exchangeID, symbol string) (*domain.Ticker, error)
	GetFundingRate(ctx context.Context, exchangeID, symbol string) (*domain.FundingRate, error)
}

// Gather observes the API for the spec's window and then reads the rest of
// the evidence (markets, exchange-wide totals, API-versus-store readback). It
// only gathers; Evaluate judges.
//
// alive, if non-nil, is polled every cycle; when it reports an error (a
// process under test died) gathering stops early and the error is recorded.
func Gather(ctx context.Context, spec Spec, api *APIClient, rd Reader, alive func() error) Data {
	d := Data{
		Markets:      map[string]*domain.Market{},
		Tickers:      map[string][]TickerObs{},
		TickerMisses: map[string]int{},
		Funding:      map[string][]FundingObs{},
		FundingMiss:  map[string]int{},
	}
	g := &gatherer{spec: spec, api: api, rd: rd, d: &d}

	if g.poll(ctx, alive) || ctx.Err() != nil {
		return d
	}
	if alive != nil {
		// A process that died after the last poll still invalidates the run.
		if err := alive(); err != nil {
			g.processExited(err)
			return d
		}
	}
	g.finish(ctx)
	return d
}

type gatherer struct {
	spec Spec
	api  *APIClient
	rd   Reader
	d    *Data
}

func (g *gatherer) apiError(err error) {
	g.d.APIErrCount++
	if len(g.d.APIErrors) < maxAPIErrorSamples {
		g.d.APIErrors = append(g.d.APIErrors, err.Error())
	}
}

func (g *gatherer) processExited(err error) {
	g.d.Extra = append(g.d.Extra, violation(AreaStack, "", KindProcessExited, "%v", err))
}

// poll reads every required ticker each PollInterval and every required
// funding rate each second, until the window closes. It reports true if a
// process under test exited, which has already been recorded.
func (g *gatherer) poll(ctx context.Context, alive func() error) (exited bool) {
	deadline := time.Now().Add(g.spec.Window)
	tick := time.NewTicker(g.spec.PollInterval)
	defer tick.Stop()
	nextFunding := time.Now()

	for {
		select {
		case <-ctx.Done():
			return false
		case <-tick.C:
		}
		if !time.Now().Before(deadline) {
			return false
		}
		if alive != nil {
			if err := alive(); err != nil {
				g.processExited(err)
				return true
			}
		}
		g.d.Polls++
		for _, sym := range g.spec.Symbols {
			g.pollTicker(ctx, sym)
		}
		if !time.Now().Before(nextFunding) {
			nextFunding = time.Now().Add(fundingPollEvery)
			for _, sym := range g.spec.Symbols {
				g.pollFunding(ctx, sym)
			}
		}
	}
}

func (g *gatherer) pollTicker(ctx context.Context, sym string) {
	v, err := g.api.Ticker(ctx, g.spec.Exchange, sym)
	switch {
	case errors.Is(err, ErrNotFound):
		g.d.TickerMisses[sym]++
	case err != nil:
		if ctx.Err() == nil {
			g.apiError(err)
		}
	default:
		g.d.Tickers[sym] = append(g.d.Tickers[sym], TickerObs{Symbol: sym, At: time.Now().UTC(), View: v})
	}
}

func (g *gatherer) pollFunding(ctx context.Context, sym string) {
	v, err := g.api.FundingRate(ctx, g.spec.Exchange, sym)
	switch {
	case errors.Is(err, ErrNotFound):
		g.d.FundingMiss[sym]++
	case err != nil:
		if ctx.Err() == nil {
			g.apiError(err)
		}
	default:
		g.d.Funding[sym] = append(g.d.Funding[sym], FundingObs{Symbol: sym, At: time.Now().UTC(), View: v})
	}
}

// finish reads what is judged once, after the window: the markets, the final
// ticker and funding readings (which double as the readback), and the
// exchange-wide totals.
func (g *gatherer) finish(ctx context.Context) {
	ex := g.spec.Exchange

	for _, sym := range g.spec.Symbols {
		m, err := g.api.Market(ctx, ex, sym)
		switch {
		case errors.Is(err, ErrNotFound):
			g.d.Markets[sym] = nil
		case err != nil:
			g.apiError(err)
		default:
			mk := m
			g.d.Markets[sym] = &mk
		}

		g.d.Readback = append(g.d.Readback,
			compare(ctx, "market", sym,
				func() (domain.Market, error) { return g.api.Market(ctx, ex, sym) },
				func() (*domain.Market, error) { return g.rd.GetMarket(ctx, ex, sym) }))

		var lastTicker TickerView
		g.d.Readback = append(g.d.Readback,
			compare(ctx, "ticker", sym,
				func() (domain.Ticker, error) {
					v, err := g.api.Ticker(ctx, ex, sym)
					lastTicker = v
					return v.Ticker, err
				},
				func() (*domain.Ticker, error) { return g.rd.GetTicker(ctx, ex, sym) }))
		if lastTicker.Symbol != "" {
			// The reading the readback ended on is also a fresh observation:
			// the feed must still be alive at the end of the window.
			g.d.Tickers[sym] = append(g.d.Tickers[sym], TickerObs{Symbol: sym, At: time.Now().UTC(), View: lastTicker})
		}

		var lastFunding FundingView
		g.d.Readback = append(g.d.Readback,
			compare(ctx, "funding", sym,
				func() (domain.FundingRate, error) {
					v, err := g.api.FundingRate(ctx, ex, sym)
					lastFunding = v
					return v.FundingRate, err
				},
				func() (*domain.FundingRate, error) { return g.rd.GetFundingRate(ctx, ex, sym) }))
		if lastFunding.Symbol != "" {
			g.d.Funding[sym] = append(g.d.Funding[sym], FundingObs{Symbol: sym, At: time.Now().UTC(), View: lastFunding})
		}
	}

	g.totals(ctx)
}

// totals reads the exchange-wide lists. They are evidence of how much of the
// exchange is served and in what state; only a half-known funding row (an
// interval without a next funding time) is a violation.
func (g *gatherer) totals(ctx context.Context) {
	ex := g.spec.Exchange
	var errs []string

	markets, err := g.api.Markets(ctx, ex)
	if err != nil {
		errs = append(errs, "markets: "+err.Error())
	}
	g.d.Totals.Markets = len(markets)

	tickers, err := g.api.Tickers(ctx, ex)
	if err != nil {
		errs = append(errs, "tickers: "+err.Error())
	}
	now := time.Now().UTC()
	for _, tk := range tickers {
		g.d.Totals.classifyTicker(g.spec, tk.Ticker, now)
	}

	rates, err := g.api.FundingRates(ctx, ex)
	if err != nil {
		errs = append(errs, "funding: "+err.Error())
	}
	var half *Violation
	halfCount := 0
	sort.Slice(rates, func(i, j int) bool { return rates[i].Symbol < rates[j].Symbol })
	listed := make(map[string]*domain.Market, len(markets))
	for i := range markets {
		listed[markets[i].Symbol] = &markets[i]
	}
	for _, fr := range rates {
		if v := g.d.Totals.classifyFunding(fr.FundingRate, listed[fr.Symbol]); v != nil {
			halfCount++
			if half == nil {
				half = v
			}
		}
	}
	if half != nil {
		half.Symbol = "" // exchange-wide: one merged violation, first example kept
		half.Count = halfCount
		half.Detail = fmt.Sprintf("%d funding rows have an interval but no next funding time, e.g. %s", halfCount, half.Detail)
		g.d.Extra = append(g.d.Extra, *half)
	}
	if len(errs) > 0 {
		g.d.TotalsErr = fmt.Sprint(errs)
	}
}

// compare checks that the API serves what the store holds. The two reads race
// the collector, so each attempt reads the store before and after the API and
// accepts the API value if it equals either: a value stored at some point
// while the API was being asked. T is the stored (domain) type.
func compare[T any](ctx context.Context, kind, symbol string,
	fetchAPI func() (T, error), fetchStore func() (*T, error)) ReadbackResult {

	res := ReadbackResult{Kind: kind, Symbol: symbol}
	for attempt := 1; attempt <= readbackAttempts; attempt++ {
		res.Attempts = attempt

		before, err := fetchStore()
		if err != nil {
			res.Err = "store read: " + err.Error()
			return res
		}
		got, apiErr := fetchAPI()
		after, err := fetchStore()
		if err != nil {
			res.Err = "store read: " + err.Error()
			return res
		}

		switch {
		case apiErr != nil && !errors.Is(apiErr, ErrNotFound):
			res.Err = "API read: " + apiErr.Error()
			return res
		case errors.Is(apiErr, ErrNotFound) && before == nil && after == nil:
			res.Err = "absent from both the API and the store"
			return res
		case errors.Is(apiErr, ErrNotFound):
			res.Diff = []string{"API has no row but the store does"}
		default:
			if before != nil && len(jsonDiff(got, *before)) == 0 {
				res.Equal, res.Diff = true, nil
				return res
			}
			if after != nil && len(jsonDiff(got, *after)) == 0 {
				res.Equal, res.Diff = true, nil
				return res
			}
			if after == nil {
				res.Diff = []string{"store has no row but the API does"}
			} else {
				res.Diff = jsonDiff(got, *after)
			}
		}

		select {
		case <-ctx.Done():
			return res
		case <-time.After(readbackRetryDelay):
		}
	}
	return res
}

// jsonDiff lists the JSON fields in which a and b differ, as "name: a != b".
// Comparing the serialized form compares exactly what crosses the wire and
// what the store holds, including decimals and timestamps.
func jsonDiff(a, b any) []string {
	toMap := func(v any) map[string]json.RawMessage {
		raw, err := json.Marshal(v)
		if err != nil {
			return nil
		}
		m := map[string]json.RawMessage{}
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil
		}
		return m
	}
	ma, mb := toMap(a), toMap(b)
	if ma == nil || mb == nil {
		return []string{"value is not a JSON object"}
	}
	keys := map[string]struct{}{}
	for k := range ma {
		keys[k] = struct{}{}
	}
	for k := range mb {
		keys[k] = struct{}{}
	}
	var diff []string
	for k := range keys {
		if string(ma[k]) != string(mb[k]) {
			diff = append(diff, fmt.Sprintf("%s: api=%s store=%s", k, ma[k], mb[k]))
		}
	}
	sort.Strings(diff)
	return diff
}
