package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/pkg/depth"
)

// The depth mode (issue #175) reads order books from public endpoints and says
// what is in them: how deep they are, what an order of a size would cost in
// price, and how long a read takes. It sends nothing and uses no keys.

var (
	bandsPct  = []decimal.Decimal{decimal.RequireFromString("0.1"), decimal.RequireFromString("0.5"), decimal.NewFromInt(1)}
	sizesUSD  = []decimal.Decimal{decimal.NewFromInt(10), decimal.NewFromInt(100), decimal.NewFromInt(1000)}
	readPause = 500 * time.Millisecond // between reads, so that no rate limit is what gets timed
)

// depthOptions is what the depth mode was asked for.
type depthOptions struct {
	venues  []string
	symbols []string // read on every venue
	top     int      // and both legs of this many of the API's opportunities
	list    string   // funding or spread
	api     string
	email   string
	levels  int
	reads   int
	timeout time.Duration // for each request
	quality domain.QualityPolicy
}

// bookTarget is one market whose book is read.
type bookTarget struct{ venue, symbol string }

// venueReader is what the depth mode needs of a venue's public adapter.
type venueReader interface {
	Markets(ctx context.Context) ([]domain.Market, error)
	base.DepthReader
}

// bookReport is what the reads of one market's book found.
type bookReport struct {
	bookTarget
	err error // why there is nothing else to report

	book         base.OrderBook // the last one read
	contractSize decimal.Decimal
	latencies    []time.Duration // of the reads that succeeded
	ages         []time.Duration // venue time to receipt, of those that carry a venue time
	refused      map[string]int  // why books were not usable, by reason
	failed       int             // reads that returned an error
}

// runDepth is the depth mode. It reports on w and returns an error when a
// market could not be read.
func runDepth(ctx context.Context, w io.Writer, o depthOptions, cfg []config.ExchangeCfg, logger *slog.Logger, password io.Reader) error {
	if o.levels <= 0 || o.reads <= 0 {
		return errors.New("-depth-levels and -depth-reads must be positive")
	}
	targets, err := depthTargets(ctx, o, password)
	if err != nil {
		return err
	}
	if len(targets) == 0 {
		return errors.New("no market to read: give -symbols, or -depth-top with a running API that has opportunities")
	}

	byID := map[string]config.ExchangeCfg{}
	for _, ex := range cfg {
		byID[ex.ID] = ex
	}
	open := func(venue string) (venueReader, error) {
		ex, err := newExchangeClient(venue, logger, byID[venue], false)
		if err != nil {
			return nil, err
		}
		r, ok := ex.(venueReader)
		if !ok {
			return nil, fmt.Errorf("%s reads no order book", venue)
		}
		return r, nil
	}
	reports := measureBooks(ctx, o, targets, open)
	writeDepthReport(w, o, reports)

	failed := 0
	for _, r := range reports {
		if r.err != nil {
			failed++
		}
	}
	if failed > 0 {
		return fmt.Errorf("%d of %d markets could not be read", failed, len(reports))
	}
	return nil
}

// depthTargets lists the books to read, each once: every symbol on every venue,
// then both legs of the API's top opportunities, on the venues asked for.
func depthTargets(ctx context.Context, o depthOptions, password io.Reader) ([]bookTarget, error) {
	var targets []bookTarget
	add := func(venue, symbol string) {
		t := bookTarget{venue, symbol}
		if slices.Contains(o.venues, venue) && !slices.Contains(targets, t) {
			targets = append(targets, t)
		}
	}
	for _, symbol := range o.symbols {
		for _, venue := range o.venues {
			add(venue, symbol)
		}
	}
	if o.top <= 0 {
		return targets, nil
	}

	pairs, err := topPairs(ctx, o, password)
	if err != nil {
		return nil, fmt.Errorf("read the top %d %s opportunities: %w", o.top, o.list, err)
	}
	for _, p := range pairs {
		add(p.ExchangeA, p.Symbol)
		add(p.ExchangeB, p.Symbol)
	}
	return targets, nil
}

// pair is what the probe reads of one opportunity.
type pair struct {
	Symbol    string `json:"symbol"`
	ExchangeA string `json:"exchange_a"`
	ExchangeB string `json:"exchange_b"`
}

// topPairs signs in to the API, reads the first o.top opportunities of o.list,
// which the API serves best first, and signs out again. The password is the
// first line of password, and goes nowhere but to the API's login.
func topPairs(ctx context.Context, o depthOptions, password io.Reader) ([]pair, error) {
	if o.list != "funding" && o.list != "spread" {
		return nil, fmt.Errorf("-depth-list %q is neither funding nor spread", o.list)
	}
	root, err := apiBase(o.api)
	if err != nil {
		return nil, err
	}
	if o.email == "" {
		return nil, errors.New("-email is required")
	}
	line, err := bufio.NewReader(password).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("read the password: %w", err)
	}
	secret := strings.TrimRight(line, "\r\n")
	if secret == "" {
		return nil, errors.New("no password on stdin")
	}

	client := &http.Client{
		Timeout: o.timeout,
		// A redirect would send the password or the token to wherever the
		// reply says.
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	call := func(method, path, token string, body, into any) error {
		var reader io.Reader
		if body != nil {
			data, err := json.Marshal(body)
			if err != nil {
				return err
			}
			reader = bytes.NewReader(data)
		}
		req, err := http.NewRequestWithContext(ctx, method, root+path, reader)
		if err != nil {
			return err
		}
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := client.Do(req)
		if err != nil {
			return err
		}
		defer func() { _ = resp.Body.Close() }()
		var envelope struct {
			Data  json.RawMessage `json:"data"`
			Error *struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		if err := json.NewDecoder(resp.Body).Decode(&envelope); err != nil {
			return fmt.Errorf("%s %s: status %d, and the reply is not the API's: %w", method, path, resp.StatusCode, err)
		}
		if resp.StatusCode != http.StatusOK || envelope.Error != nil {
			if envelope.Error != nil {
				return fmt.Errorf("%s %s: status %d %s: %s", method, path, resp.StatusCode, envelope.Error.Code, envelope.Error.Message)
			}
			return fmt.Errorf("%s %s: status %d", method, path, resp.StatusCode)
		}
		if into == nil {
			return nil
		}
		return json.Unmarshal(envelope.Data, into)
	}

	var login struct {
		Token string `json:"token"`
	}
	if err := call(http.MethodPost, "/v1/auth/login", "", map[string]string{"email": o.email, "password": secret}, &login); err != nil {
		return nil, err
	}
	// The token was only for this read.
	defer func() {
		if err := call(http.MethodPost, "/v1/auth/logout", login.Token, nil, nil); err != nil {
			fmt.Fprintf(os.Stderr, "sign out: %v\n", err)
		}
	}()

	var pairs []pair
	if err := call(http.MethodGet, "/v1/arbitrage/"+o.list, login.Token, nil, &pairs); err != nil {
		return nil, err
	}
	return pairs[:min(o.top, len(pairs))], nil
}

// apiBase checks the API address: https, or plain http to this machine only, as
// a password goes to it.
func apiBase(raw string) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.User != nil {
		return "", fmt.Errorf("-api %q is not an address such as http://localhost:8080", raw)
	}
	ip := net.ParseIP(u.Hostname())
	local := u.Hostname() == "localhost" || (ip != nil && ip.IsLoopback())
	if u.Scheme != "https" && (u.Scheme != "http" || !local) {
		return "", fmt.Errorf("-api %q must be https: plain http is accepted only to this machine", raw)
	}
	return strings.TrimRight(u.Scheme+"://"+u.Host+u.Path, "/"), nil
}

// measureBooks reads each target o.reads times, one venue's adapter for all its
// markets. The reports are in the order of targets.
func measureBooks(ctx context.Context, o depthOptions, targets []bookTarget, open func(venue string) (venueReader, error)) []bookReport {
	type venue struct {
		reader  venueReader
		markets map[string]domain.Market
		err     error
	}
	venues := map[string]*venue{}
	load := func(id string) *venue {
		if v, ok := venues[id]; ok {
			return v
		}
		v := &venue{markets: map[string]domain.Market{}}
		venues[id] = v
		if v.reader, v.err = open(id); v.err != nil {
			return v
		}
		requestCtx, cancel := context.WithTimeout(ctx, o.timeout)
		defer cancel()
		markets, err := ccxtutil.WatchWithContext(requestCtx, func() ([]domain.Market, error) { return v.reader.Markets(requestCtx) })
		if err != nil {
			v.err = fmt.Errorf("markets: %w", err)
			return v
		}
		for _, m := range markets {
			v.markets[m.Symbol] = m
		}
		return v
	}
	read := func(v *venue, symbol string) (base.OrderBook, error) {
		requestCtx, cancel := context.WithTimeout(ctx, o.timeout)
		defer cancel()
		return ccxtutil.WatchWithContext(requestCtx, func() (base.OrderBook, error) {
			return v.reader.FetchOrderBook(requestCtx, symbol, o.levels)
		})
	}

	warm := map[string]bool{}
	reports := make([]bookReport, 0, len(targets))
	for _, t := range targets {
		r := bookReport{bookTarget: t, refused: map[string]int{}}
		v := load(t.venue)
		m, listed := v.markets[t.symbol]
		switch {
		case v.err != nil:
			r.err = v.err
		case !listed:
			r.err = errors.New("the venue lists no such market")
		case m.SettleAsset != m.QuoteAsset:
			r.err = errors.New("not a linear contract: its sizes are not in the base asset")
		case !m.ContractSize.IsPositive():
			// Never taken as 1: see internal/pkg/depth.
			r.err = errors.New("the market states no contract size")
		}
		if r.err != nil {
			reports = append(reports, r)
			continue
		}
		r.contractSize = m.ContractSize

		// The first request of an adapter connects and loads its markets, so it
		// is not timed.
		if !warm[t.venue] {
			warm[t.venue] = true
			_, _ = read(v, t.symbol)
		}
		var lastErr error
		for range o.reads {
			select {
			case <-ctx.Done():
			case <-time.After(readPause):
			}
			start := time.Now()
			book, err := read(v, t.symbol)
			elapsed := time.Since(start)
			if err != nil {
				r.failed++
				lastErr = err
				continue
			}
			r.book = book
			r.latencies = append(r.latencies, elapsed)
			if !book.SourceTime.IsZero() {
				r.ages = append(r.ages, book.ReceivedAt.Sub(book.SourceTime))
			}
			if err := book.CheckUsable(book.ReceivedAt, o.quality); err != nil {
				r.refused[refusal(err)]++
			}
		}
		if len(r.latencies) == 0 {
			r.err = lastErr
		}
		reports = append(reports, r)
	}
	return reports
}

// refusal is the short name of why a book was not usable.
func refusal(err error) string {
	switch {
	case errors.Is(err, domain.ErrStaleQuote):
		return "stale"
	case errors.Is(err, domain.ErrMissingSource):
		return "no venue time"
	case errors.Is(err, domain.ErrSourceInFuture):
		return "venue time ahead"
	default:
		return "invalid book"
	}
}

// writeDepthReport writes the reports as markdown tables, to be pasted into an
// issue as they are.
func writeDepthReport(w io.Writer, o depthOptions, reports []bookReport) {
	p := func(format string, args ...any) { _, _ = fmt.Fprintf(w, format, args...) }
	p("Order books, %d levels asked, %d timed reads of each, %s\n\n", o.levels, o.reads, time.Now().UTC().Format("2006-01-02 15:04 UTC"))

	p("**Depth** (value resting within a band of the best price, bid / ask; `≥`: the levels read end inside the band)\n\n")
	p("| venue | symbol | levels | reach %% |")
	for _, band := range bandsPct {
		p(" within %s%% |", band)
	}
	p("\n|---|---|---|---|%s\n", strings.Repeat("---|", len(bandsPct)))
	for _, r := range reports {
		if r.err != nil {
			continue
		}
		b := r.book
		p("| %s | %s | %d / %d | %s / %s |", r.venue, r.symbol, len(b.Bids), len(b.Asks), reach(b.Bids), reach(b.Asks))
		for _, band := range bandsPct {
			p(" %s / %s |", within(depth.Bids, b.Bids, r.contractSize, band), within(depth.Asks, b.Asks, r.contractSize, band))
		}
		p("\n")
	}

	p("\n**Impact** of a market order, from the mid (buy / sell; `>`: the levels read hold less than the size)\n\n")
	p("| venue | symbol |")
	for _, usd := range sizesUSD {
		p(" $%s |", usd)
	}
	p("\n|---|---|%s\n", strings.Repeat("---|", len(sizesUSD)))
	for _, r := range reports {
		if r.err != nil {
			continue
		}
		p("| %s | %s |", r.venue, r.symbol)
		for _, usd := range sizesUSD {
			buy, sell := impacts(r, usd)
			p(" %s / %s |", buy, sell)
		}
		p("\n")
	}

	p("\n**Reads** (age is from the venue's time on the book to its receipt; a book older than %s is refused)\n\n", o.quality.MaxTickerAge)
	p("| venue | symbol | latency p50 | p95 | age p50 | age max | refused | failed |\n|---|---|---|---|---|---|---|---|\n")
	var venues []string
	perVenue := map[string][]time.Duration{}
	for _, r := range reports {
		if r.err != nil {
			continue
		}
		if !slices.Contains(venues, r.venue) {
			venues = append(venues, r.venue)
		}
		perVenue[r.venue] = append(perVenue[r.venue], r.latencies...)

		p50, p95, _ := agePercentiles(r.latencies)
		ageP50, ageMax := "-", "-"
		if len(r.ages) > 0 {
			mid, _, oldest := agePercentiles(r.ages)
			ageP50, ageMax = seconds(mid), seconds(oldest)
		}
		var refused []string
		for why, n := range r.refused {
			refused = append(refused, fmt.Sprintf("%d %s", n, why))
		}
		slices.Sort(refused)
		p("| %s | %s | %s | %s | %s | %s | %s | %d |\n", r.venue, r.symbol,
			millis(p50), millis(p95), ageP50, ageMax, orDash(strings.Join(refused, ", ")), r.failed)
	}

	p("\n**Latency by venue**, over every market\n\n| venue | reads | p50 | p95 | max |\n|---|---|---|---|---|\n")
	for _, venue := range venues {
		p50, p95, slowest := agePercentiles(perVenue[venue])
		p("| %s | %d | %s | %s | %s |\n", venue, len(perVenue[venue]), millis(p50), millis(p95), millis(slowest))
	}

	for _, r := range reports {
		if r.err != nil {
			p("\nFAIL %s %s: %v", r.venue, r.symbol, r.err)
		}
	}
	p("\n")
}

// reach is how far from the best price the deepest level read is, in percent.
func reach(levels []base.BookLevel) string {
	if len(levels) == 0 {
		return "-"
	}
	best := levels[0].Price
	return levels[len(levels)-1].Price.Sub(best).Abs().Div(best).Mul(decimal.NewFromInt(100)).StringFixed(3)
}

// within is the value resting within bandPct of the best price, marked as a
// lower bound when the levels read end inside the band: there may be more. A
// venue can give fewer levels than were asked for and still hold more (Gate
// gives at most 300), so the count of them does not say.
func within(side depth.Side, levels []base.BookLevel, contractSize, bandPct decimal.Decimal) string {
	if len(levels) == 0 {
		return "-"
	}
	value := money(depth.Within(side, levels, contractSize, bandPct))
	best := levels[0].Price
	band := best.Mul(bandPct).Div(decimal.NewFromInt(100))
	if levels[len(levels)-1].Price.Sub(best).Abs().LessThanOrEqual(band) {
		return "≥" + value
	}
	return value
}

// impacts is what buying and selling usd of the market would cost in price.
func impacts(r bookReport, usd decimal.Decimal) (buy, sell string) {
	book := r.book.Depth(r.contractSize)
	mid, ok := book.Mid()
	if !ok || !mid.IsPositive() {
		return "-", "-"
	}
	side := func(levels []base.BookLevel) string {
		res, err := depth.Fill(levels, mid, r.contractSize, usd.Div(mid))
		switch {
		case err != nil || (res.Exhausted && !res.ImpactOverPct.Valid):
			return "-"
		case res.Exhausted:
			return ">" + res.ImpactOverPct.Decimal.StringFixed(4) + "%"
		}
		return res.ImpactPct.Decimal.StringFixed(4) + "%"
	}
	return side(book.Asks), side(book.Bids)
}

// money is a value in USD, short enough for a table.
func money(v decimal.Decimal) string {
	million, thousand := decimal.NewFromInt(1_000_000), decimal.NewFromInt(1000)
	switch {
	case v.GreaterThanOrEqual(million):
		return "$" + v.Div(million).StringFixed(1) + "M"
	case v.GreaterThanOrEqual(thousand):
		return "$" + v.Div(thousand).StringFixed(1) + "k"
	}
	return "$" + v.StringFixed(0)
}

func millis(d time.Duration) string { return fmt.Sprintf("%dms", d.Milliseconds()) }

func seconds(d time.Duration) string { return fmt.Sprintf("%.1fs", d.Seconds()) }

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return s
}
