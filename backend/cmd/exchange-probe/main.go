package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sort"
	"strings"
	"time"

	"github.com/joho/godotenv"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	asterex "github.com/zeroclap/gembo/internal/exchanges/aster"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	binanceex "github.com/zeroclap/gembo/internal/exchanges/binance"
	bitgetex "github.com/zeroclap/gembo/internal/exchanges/bitget"
	bybitex "github.com/zeroclap/gembo/internal/exchanges/bybit"
	gateex "github.com/zeroclap/gembo/internal/exchanges/gate"
	htxex "github.com/zeroclap/gembo/internal/exchanges/htx"
	hyperliquidex "github.com/zeroclap/gembo/internal/exchanges/hyperliquid"
	kucoinex "github.com/zeroclap/gembo/internal/exchanges/kucoin"
	okxex "github.com/zeroclap/gembo/internal/exchanges/okx"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/pkg/quotecadence"
)

type checkResult struct {
	name   string
	ok     bool
	detail string
}

func main() {
	_ = godotenv.Load()

	var (
		cfgPath       string
		exchangeList  string
		symbolList    string
		timeout       time.Duration
		marketSample  int
		fundingSample int
		withWS        bool
		tickerSamples int
		withPrivate   bool
		printEgress   bool
		egressURL     string
		withDepth     bool
		depthOpts     depthOptions
		withCadence   bool
		cadenceOpts   cadenceOptions
	)

	flag.StringVar(&cfgPath, "config", os.Getenv("CONFIG_PATH"), "path to config file")
	flag.StringVar(&exchangeList, "exchanges", "bybit,okx,binance,gate,kucoin,aster,htx,bitget", "comma-separated exchange IDs")
	flag.StringVar(&symbolList, "symbols", "BTC/USDT:USDT", "comma-separated symbols; when given on the command line, the funding check fails unless every one has a funding row")
	flag.DurationVar(&timeout, "timeout", 15*time.Second, "per-check timeout")
	flag.IntVar(&marketSample, "market-sample", 5, "number of markets to print")
	flag.IntVar(&fundingSample, "funding-sample", 5, "number of funding rows to read when -symbols is not given")
	flag.BoolVar(&withWS, "ws", false, "run one websocket ticker check")
	flag.IntVar(&tickerSamples, "ticker-samples", 1, "with -ws: bid/ask quotes to collect; reports source->receive age p50/p95/max and fails if source time is missing")
	flag.BoolVar(&withPrivate, "private", false, "run authenticated checks (balances/positions)")
	flag.BoolVar(&printEgress, "print-egress", false, "print the public-IP egress country and fail if it is US (non-US CI egress, issue #4)")
	flag.StringVar(&egressURL, "egress-url", "https://ifconfig.co/country-iso", "URL returning the 2-letter egress country code as plain text")
	flag.BoolVar(&withDepth, "depth", false, "instead of the checks: read order books of -symbols and print their depth, impact and latency (public, no keys)")
	flag.IntVar(&depthOpts.top, "depth-top", 0, "with -depth, or alone: also read both legs of the top N pairs of a running API's opportunities; needs -api and -email, and the password on stdin")
	flag.StringVar(&depthOpts.list, "depth-list", "funding", "with -depth-top: the opportunity list, funding or spread")
	flag.StringVar(&depthOpts.api, "api", "", "with -depth-top: the API's address, such as http://localhost:8080")
	flag.StringVar(&depthOpts.email, "email", "", "with -depth-top: who signs in to the API")
	flag.IntVar(&depthOpts.levels, "depth-levels", 50, "with -depth: levels asked for on each side")
	flag.IntVar(&depthOpts.reads, "depth-reads", 5, "with -depth: timed reads of each book")
	flag.BoolVar(&withCadence, "cadence", false, "instead of the checks: listen to each venue's tickers through its adapter and print messages per second, the gap between bid/ask changes and exchange time to receipt (public, no keys); -symbols names the symbols, otherwise every USDT perpetual is read and BTC, ETH, SOL, XRP and DOGE are printed")
	flag.DurationVar(&cadenceOpts.duration, "duration", time.Minute, "with -cadence: how long to listen, from each venue's first ticker")
	flag.Parse()
	withDepth = withDepth || depthOpts.top > 0
	if withDepth && (withWS || withPrivate) {
		fmt.Fprintln(os.Stderr, "-depth reads public order books only: it does not go with -ws or -private")
		os.Exit(1)
	}
	if withCadence && (withWS || withPrivate || withDepth) {
		fmt.Fprintln(os.Stderr, "-cadence reads public tickers only: it does not go with -ws, -private or -depth")
		os.Exit(1)
	}

	if printEgress {
		country, err := fetchEgressCountry(context.Background(), egressURL, timeout)
		if err != nil {
			fmt.Fprintf(os.Stderr, "egress country check: %v\n", err)
			os.Exit(1)
		}
		fmt.Printf("egress_country=%s\n", country)
		if strings.EqualFold(country, "US") {
			fmt.Fprintln(os.Stderr, "egress country is US; Bybit/Binance require non-US CI egress")
			os.Exit(1)
		}
	}

	if cfgPath == "" {
		cfgPath = "configs/config.yaml"
	}

	cfg, err := config.Load(cfgPath)
	if err != nil {
		fmt.Fprintf(os.Stderr, "load config: %v\n", err)
		os.Exit(1)
	}

	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))

	wantedExchanges := parseCSV(exchangeList)
	if len(wantedExchanges) == 0 {
		fmt.Fprintln(os.Stderr, "no exchanges requested")
		os.Exit(1)
	}

	symbols := parseCSV(symbolList)
	if len(symbols) == 0 {
		fmt.Fprintln(os.Stderr, "no symbols requested")
		os.Exit(1)
	}

	// -symbols has a default that the markets and ticker checks use. Funding is
	// required per symbol only for symbols the operator named, so a bare run
	// still reads the first rows as it always did.
	var fundingSymbols []string
	if flagWasSet(flag.CommandLine, "symbols") {
		fundingSymbols = symbols
	}

	if withCadence {
		// With no -symbols the venue's whole market list is read: the default
		// symbol is for the checks.
		if flagWasSet(flag.CommandLine, "symbols") {
			cadenceOpts.symbols = symbols
		}
		cadenceOpts.venues = wantedExchanges
		cadenceOpts.timeout = timeout
		cadenceOpts.filter = cfg.MarketFilter.ToDomain()
		cadenceOpts.filterFor = func(venue string) domain.MarketFilter { return cfg.MarketFilterFor(venue).ToDomain() }
		if err := runCadenceMode(cadenceOpts, cfg, logger); err != nil {
			fmt.Fprintf(os.Stderr, "cadence: %v\n", err)
			os.Exit(1)
		}
		return
	}

	if withDepth {
		// With -depth-top and no -symbols, only the pairs are read: the default
		// symbol is for the checks.
		if depthOpts.top == 0 || flagWasSet(flag.CommandLine, "symbols") {
			depthOpts.symbols = symbols
		}
		depthOpts.venues = wantedExchanges
		depthOpts.timeout = timeout
		depthOpts.quality = cfg.QuoteQuality.ToDomain()
		if err := runDepthMode(depthOpts, cfg.Exchanges, logger); err != nil {
			fmt.Fprintf(os.Stderr, "depth: %v\n", err)
			os.Exit(1)
		}
		return
	}

	byID := make(map[string]config.ExchangeCfg, len(cfg.Exchanges))
	for _, ex := range cfg.Exchanges {
		byID[ex.ID] = ex
	}

	fmt.Printf("exchange probe: exchanges=%s symbols=%s timeout=%s ws=%v private=%v\n\n",
		strings.Join(wantedExchanges, ","), strings.Join(symbols, ","), timeout, withWS, withPrivate)

	failed := false
	for _, id := range wantedExchanges {
		ex, err := newExchangeClient(id, logger, byID[id], withPrivate)
		if err != nil {
			failed = true
			fmt.Printf("[%s] init: FAIL (%v)\n\n", id, err)
			continue
		}

		checked := symbols
		if !flagWasSet(flag.CommandLine, "symbols") {
			// The default is a USDT contract, which a venue of another asset has none of.
			checked = []string{ccxtutil.PerpetualSymbol(id, "BTC")}
		}
		results := runChecks(ex, id, checked, fundingSymbols, timeout, marketSample, fundingSample, tickerSamples, withWS, withPrivate)
		printResults(id, results)
		if hasFailure(results) {
			failed = true
		}
	}

	if failed {
		os.Exit(1)
	}
}

// runDepthMode runs the depth mode on the terminal's streams. The password is
// read from stdin only when it is a pipe or a file: a terminal would show it.
func runDepthMode(o depthOptions, exchanges []config.ExchangeCfg, logger *slog.Logger) error {
	if o.top > 0 {
		if info, err := os.Stdin.Stat(); err != nil || info.Mode()&os.ModeCharDevice != 0 {
			return errors.New("-depth-top reads the password from stdin: pipe it in, see cmd/exchange-probe/README.md")
		}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return runDepth(ctx, os.Stdout, o, exchanges, logger, os.Stdin)
}

// runCadenceMode runs the cadence mode on the terminal's streams, until it is
// done or interrupted.
func runCadenceMode(o cadenceOptions, cfg *config.Config, logger *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	return runCadence(ctx, os.Stdout, o, cfg, logger)
}

func newExchangeClient(id string, logger *slog.Logger, cfg config.ExchangeCfg, withPrivate bool) (base.Exchange, error) {
	switch id {
	case "bybit":
		opts := []bybitex.Option{}
		if withPrivate {
			opts = append(opts,
				bybitex.WithAPIKey(cfg.APIKey),
				bybitex.WithSecret(cfg.Secret),
			)
		}
		return bybitex.New(logger, opts...), nil
	case "okx":
		opts := []okxex.Option{}
		if withPrivate {
			opts = append(opts,
				okxex.WithAPIKey(cfg.APIKey),
				okxex.WithSecret(cfg.Secret),
				okxex.WithPassphrase(cfg.Passphrase),
			)
		}
		return okxex.New(logger, opts...), nil
	case "binance":
		opts := []binanceex.Option{}
		if withPrivate {
			opts = append(opts,
				binanceex.WithAPIKey(cfg.APIKey),
				binanceex.WithSecret(cfg.Secret),
			)
		}
		return binanceex.New(logger, opts...), nil
	case "gate":
		if withPrivate {
			return nil, fmt.Errorf("gate private checks are not implemented in this repo")
		}
		return gateex.New(logger), nil
	case "kucoin":
		if withPrivate {
			return nil, fmt.Errorf("kucoin private checks are not implemented in this repo")
		}
		return kucoinex.New(logger), nil
	case "aster":
		// ASTER_API_KEY is the main wallet's address and ASTER_API_SECRET the
		// private key of an API wallet made for it.
		opts := []asterex.Option{}
		if withPrivate {
			opts = append(opts,
				asterex.WithAPIKey(cfg.APIKey),
				asterex.WithSecret(cfg.Secret),
			)
		}
		return asterex.New(logger, opts...), nil
	case "htx":
		if withPrivate {
			return nil, fmt.Errorf("htx private checks are not implemented in this repo")
		}
		return htxex.New(logger), nil
	case "hyperliquid":
		if withPrivate {
			return nil, fmt.Errorf("hyperliquid private checks are not implemented in this repo")
		}
		return hyperliquidex.New(logger), nil
	case "bitget":
		if withPrivate {
			return nil, fmt.Errorf("bitget private checks are not implemented in this repo")
		}
		return bitgetex.New(logger), nil
	default:
		return nil, fmt.Errorf("unsupported exchange %q", id)
	}
}

func runChecks(
	ex base.Exchange,
	id string,
	symbols []string,
	fundingSymbols []string,
	timeout time.Duration,
	marketSample int,
	fundingSample int,
	tickerSamples int,
	withWS bool,
	withPrivate bool,
) []checkResult {
	results := make([]checkResult, 0, 5)

	results = append(results, checkMarkets(ex, symbols, timeout, marketSample))
	results = append(results, checkFunding(ex, fundingSymbols, timeout, fundingSample))
	if withWS {
		results = append(results, checkTickers(ex, symbols, timeout, tickerSamples))
	}
	if withPrivate {
		if px, ok := ex.(base.PrivateExchange); ok {
			// The probe only reads: with no order guard the client sends nothing.
			results = append(results, checkPrivate(orderguard.Wrap(px, nil), id, symbols, timeout)...)
		} else {
			results = append(results, checkResult{
				name:   "private",
				ok:     false,
				detail: "exchange does not implement private interface",
			})
		}
	}

	return results
}

func checkMarkets(ex base.Exchange, symbols []string, timeout time.Duration, sample int) checkResult {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	markets, err := ex.Markets(ctx)
	if err != nil {
		return checkResult{name: "markets", ok: false, detail: err.Error()}
	}
	if len(markets) == 0 {
		return checkResult{name: "markets", ok: false, detail: "empty response"}
	}

	available := make(map[string]struct{}, len(markets))
	for _, m := range markets {
		available[m.Symbol] = struct{}{}
	}

	missing := make([]string, 0)
	for _, s := range symbols {
		if _, ok := available[s]; !ok {
			missing = append(missing, s)
		}
	}

	shown := sample
	if shown <= 0 || shown > len(markets) {
		shown = len(markets)
	}
	parts := make([]string, 0, shown)
	for i := 0; i < shown; i++ {
		parts = append(parts, markets[i].Symbol)
	}

	detail := fmt.Sprintf("count=%d sample=%s", len(markets), strings.Join(parts, ","))
	if len(missing) > 0 {
		detail += fmt.Sprintf(" missing_symbols=%s", strings.Join(missing, ","))
	}

	return checkResult{name: "markets", ok: true, detail: detail}
}

// checkFunding reads funding rows from ex.
//
// With wanted symbols it keeps reading until every one of them has a row, and
// fails, naming the missing ones, if the stream ends or the timeout expires
// first. The adapters emit rows for every market in exchange order, so the
// first rows say nothing about the symbols the operator asked for.
//
// Without wanted symbols it reads the first sample rows, whichever symbols
// they are for.
func checkFunding(ex base.Exchange, wanted []string, timeout time.Duration, sample int) checkResult {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ch, err := ex.FundingRates(ctx)
	if err != nil {
		return checkResult{name: "funding", ok: false, detail: err.Error()}
	}

	if len(wanted) > 0 {
		return checkWantedFunding(ctx, ch, wanted)
	}

	if sample <= 0 {
		sample = 1
	}

	rows := make([]domain.FundingRate, 0, sample)
	for len(rows) < sample {
		select {
		case <-ctx.Done():
			if len(rows) == 0 {
				return checkResult{name: "funding", ok: false, detail: "no rows before timeout"}
			}
			return checkResult{name: "funding", ok: true, detail: summarizeFunding(rows)}
		case fr, ok := <-ch:
			if !ok {
				if len(rows) == 0 {
					return checkResult{name: "funding", ok: false, detail: "channel closed without data"}
				}
				return checkResult{name: "funding", ok: true, detail: summarizeFunding(rows)}
			}
			rows = append(rows, fr)
		}
	}

	return checkResult{name: "funding", ok: true, detail: summarizeFunding(rows)}
}

// checkWantedFunding reads ch until every wanted symbol has a funding row.
func checkWantedFunding(ctx context.Context, ch <-chan domain.FundingRate, wanted []string) checkResult {
	want := make(map[string]struct{}, len(wanted))
	for _, s := range wanted {
		want[s] = struct{}{}
	}

	var (
		found  = make(map[string]domain.FundingRate, len(want))
		rows   int
		reason string
	)
	for len(found) < len(want) && reason == "" {
		select {
		case <-ctx.Done():
			reason = "not seen before timeout"
		case fr, ok := <-ch:
			if !ok {
				reason = "channel closed"
				continue
			}
			rows++
			if _, isWanted := want[fr.Symbol]; isWanted {
				found[fr.Symbol] = fr
			}
		}
	}

	return wantedFundingResult(wanted, found, rows, reason)
}

// wantedFundingResult builds the funding check result for requested symbols.
// It passes only if every wanted symbol is in found, and then reports each
// one's rate and settlement interval. An interval the exchange did not report
// is shown as "unknown", not guessed.
func wantedFundingResult(wanted []string, found map[string]domain.FundingRate, rows int, reason string) checkResult {
	var seen, missing []string
	for _, s := range wanted {
		fr, ok := found[s]
		if !ok {
			missing = append(missing, s)
			continue
		}
		interval := "unknown"
		if fr.HasKnownInterval() {
			interval = fmt.Sprintf("%dh", fr.IntervalHours)
		}
		seen = append(seen, fmt.Sprintf("%s rate=%s interval=%s", s, fr.Rate, interval))
	}

	if len(missing) == 0 {
		return checkResult{name: "funding", ok: true, detail: fmt.Sprintf("rows=%d %s", rows, strings.Join(seen, "; "))}
	}

	detail := fmt.Sprintf("missing_symbols=%s (%s) rows=%d", strings.Join(missing, ","), reason, rows)
	if len(seen) > 0 {
		detail += " got: " + strings.Join(seen, "; ")
	}
	return checkResult{name: "funding", ok: false, detail: detail}
}

func checkTickers(ex base.Exchange, symbols []string, timeout time.Duration, samples int) checkResult {
	if samples <= 0 {
		samples = 1
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	ch, err := ex.Tickers(ctx, symbols)
	if err != nil {
		return checkResult{name: "tickers", ok: false, detail: err.Error()}
	}

	var (
		received      int
		last          domain.Ticker
		ages          []time.Duration
		missingSource int
	)
	for len(ages)+missingSource < samples {
		select {
		case <-ctx.Done():
			return tickerResult(received, last, ages, missingSource, "no ticker before timeout")
		case t, ok := <-ch:
			if !ok {
				return tickerResult(received, last, ages, missingSource, "channel closed without ticker")
			}
			received++
			last = t
			// Partial updates without a bid/ask are not arbitrage quotes.
			if !t.Bid.IsPositive() || !t.Ask.IsPositive() {
				continue
			}
			if t.SourceTime.IsZero() {
				missingSource++
				continue
			}
			ages = append(ages, t.ReceivedAt.Sub(t.SourceTime))
		}
	}
	return tickerResult(received, last, ages, missingSource, "")
}

// tickerResult builds the tickers check result. Any quote without an exchange
// timestamp fails the check: such quotes are rejected by the arbitrage worker.
func tickerResult(received int, last domain.Ticker, ages []time.Duration, missingSource int, noData string) checkResult {
	if received == 0 {
		return checkResult{name: "tickers", ok: false, detail: noData}
	}
	detail := fmt.Sprintf("received=%d symbol=%s bid=%s ask=%s price=%s", received, last.Symbol, last.Bid, last.Ask, last.Price)
	if len(ages) > 0 {
		p50, p95, maxAge := agePercentiles(ages)
		detail += fmt.Sprintf(" source_age_samples=%d p50=%s p95=%s max=%s", len(ages), p50, p95, maxAge)
	}
	if missingSource > 0 {
		return checkResult{
			name:   "tickers",
			ok:     false,
			detail: fmt.Sprintf("%d quote(s) without source time (rejected by arbitrage); %s", missingSource, detail),
		}
	}
	return checkResult{name: "tickers", ok: true, detail: detail}
}

// agePercentiles returns the nearest-rank p50 and p95 and the max of ages.
// ages must be non-empty.
func agePercentiles(ages []time.Duration) (p50, p95, maxAge time.Duration) {
	return quotecadence.Percentile(ages, 0.50), quotecadence.Percentile(ages, 0.95), quotecadence.Percentile(ages, 1)
}

func checkPrivate(px base.PrivateExchange, id string, symbols []string, timeout time.Duration) []checkResult {
	results := make([]checkResult, 0, len(symbols)+2)

	if !px.HasCredentials() {
		results = append(results, checkResult{
			name:   "private.credentials",
			ok:     false,
			detail: "missing API credentials in config/env",
		})
		return results
	}
	results = append(results, checkResult{name: "private.credentials", ok: true, detail: "credentials provided"})

	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	balances, err := px.FetchBalance(ctx)
	cancel()
	if err != nil {
		results = append(results, checkResult{name: "private.balance", ok: false, detail: err.Error()})
	} else {
		results = append(results, checkResult{name: "private.balance", ok: true, detail: summarizeBalances(balances)})
	}

	for _, symbol := range symbols {
		ctx, cancel = context.WithTimeout(context.Background(), timeout)
		pos, perr := px.FetchPosition(ctx, symbol)
		cancel()
		if perr != nil {
			results = append(results, checkResult{
				name:   fmt.Sprintf("private.position[%s]", symbol),
				ok:     false,
				detail: perr.Error(),
			})
			continue
		}
		if pos == nil {
			results = append(results, checkResult{
				name:   fmt.Sprintf("private.position[%s]", symbol),
				ok:     true,
				detail: "no open position",
			})
			continue
		}
		results = append(results, checkResult{
			name: fmt.Sprintf("private.position[%s]", symbol),
			ok:   true,
			detail: fmt.Sprintf(
				"exchange=%s side=%s contracts=%s entry=%s mark=%s uPnL=%s",
				id,
				pos.Side,
				pos.Contracts,
				pos.EntryPrice,
				pos.MarkPrice,
				pos.UnrealizedPnL,
			),
		})
	}

	return results
}

func summarizeFunding(rows []domain.FundingRate) string {
	symbols := make([]string, 0, len(rows))
	for _, r := range rows {
		symbols = append(symbols, r.Symbol)
	}
	sort.Strings(symbols)
	return fmt.Sprintf("rows=%d symbols=%s", len(rows), strings.Join(symbols, ","))
}

func summarizeBalances(balances []base.Balance) string {
	if len(balances) == 0 {
		return "rows=0"
	}
	parts := make([]string, 0, len(balances))
	for _, b := range balances {
		if !b.Total.IsPositive() {
			continue
		}
		parts = append(parts, fmt.Sprintf("%s=%s", b.Currency, b.Total))
		if len(parts) >= 5 {
			break
		}
	}
	if len(parts) == 0 {
		return fmt.Sprintf("rows=%d positive_totals=0", len(balances))
	}
	return fmt.Sprintf("rows=%d sample=%s", len(balances), strings.Join(parts, ","))
}

func hasFailure(results []checkResult) bool {
	for _, r := range results {
		if !r.ok {
			return true
		}
	}
	return false
}

func printResults(exchangeID string, results []checkResult) {
	fmt.Printf("[%s]\n", exchangeID)
	for _, r := range results {
		status := "OK"
		if !r.ok {
			status = "FAIL"
		}
		fmt.Printf("  - %-24s %s  %s\n", r.name, status, r.detail)
	}
	fmt.Println()
}

func fetchEgressCountry(ctx context.Context, url string, timeout time.Duration) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", fmt.Errorf("build egress country request: %w", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("fetch egress country: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("fetch egress country: unexpected status %s", resp.Status)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64))
	if err != nil {
		return "", fmt.Errorf("read egress country response: %w", err)
	}

	return strings.ToUpper(strings.TrimSpace(string(body))), nil
}

// flagWasSet reports whether name was given on the command line, as opposed to
// holding its default value.
func flagWasSet(fs *flag.FlagSet, name string) bool {
	set := false
	fs.Visit(func(f *flag.Flag) {
		if f.Name == name {
			set = true
		}
	})
	return set
}

func parseCSV(v string) []string {
	if v == "" {
		return nil
	}
	out := make([]string, 0)
	seen := make(map[string]struct{})
	for _, item := range strings.Split(v, ",") {
		s := strings.TrimSpace(item)
		if s == "" {
			continue
		}
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
