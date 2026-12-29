// Command reconnect-check runs the exchange adapters on live public data, cuts
// their connections repeatedly, and checks that the ticker streams come back
// (issue #40) and, built with -race, that no data race is reported on
// CCXT's market loading or reconnect backoff (issue #42). Run it with
// `make reconnect-check`; see README.md.
package main

import (
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/aster"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/binance"
	"github.com/zeroclap/gembo/internal/exchanges/bitget"
	"github.com/zeroclap/gembo/internal/exchanges/bybit"
	"github.com/zeroclap/gembo/internal/exchanges/gate"
	"github.com/zeroclap/gembo/internal/exchanges/htx"
	"github.com/zeroclap/gembo/internal/exchanges/hyperliquid"
	"github.com/zeroclap/gembo/internal/exchanges/kucoin"
	"github.com/zeroclap/gembo/internal/exchanges/okx"
	"github.com/zeroclap/gembo/internal/outagecheck"
)

const (
	// baselineWindow is the stretch that says which streams exist and which are
	// busy.
	baselineWindow = 30 * time.Second
	// reconnectAllowance is what the control window is shorter than the recovery
	// by: after an outage a venue must first be dialled and subscribed again,
	// and Binance and Gate send a quiet contract's book only when it next changes.
	reconnectAllowance = 15 * time.Second
	// marketsEvery polls markets alongside the streams, as the collector does.
	marketsEvery = 20 * time.Second
)

var venues = map[string]func(*slog.Logger) base.Exchange{
	"aster":       func(l *slog.Logger) base.Exchange { return aster.New(l) },
	"binance":     func(l *slog.Logger) base.Exchange { return binance.New(l) },
	"bitget":      func(l *slog.Logger) base.Exchange { return bitget.New(l) },
	"bybit":       func(l *slog.Logger) base.Exchange { return bybit.New(l) },
	"gate":        func(l *slog.Logger) base.Exchange { return gate.New(l) },
	"htx":         func(l *slog.Logger) base.Exchange { return htx.New(l) },
	"hyperliquid": func(l *slog.Logger) base.Exchange { return hyperliquid.New(l) },
	"kucoin":      func(l *slog.Logger) base.Exchange { return kucoin.New(l) },
	"okx":         func(l *slog.Logger) base.Exchange { return okx.New(l) },
}

type config struct {
	exchanges []string
	warmup    time.Duration
	outage    time.Duration
	recovery  time.Duration
	raceLog   string // GORACE log_path, empty if unset
}

func main() {
	exchanges := flag.String("exchanges", "aster,binance,bitget,bybit,gate,htx,hyperliquid,kucoin,okx", "comma-separated venues")
	warmup := flag.Duration("warmup", 45*time.Second, "time before the control window, its last 30 s the baseline")
	outage := flag.Duration("outage", 5*time.Second, "length of each outage")
	recovery := flag.Duration("recovery", 60*time.Second, "time after the last outage by which streams must be back")
	flag.Parse()

	cfg := config{
		exchanges: strings.Split(*exchanges, ","),
		warmup:    max(*warmup, baselineWindow),
		outage:    *outage,
		recovery:  *recovery,
		raceLog:   outagecheck.GoraceLogPath(os.Getenv("GORACE")),
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	if err := run(context.Background(), cfg, logger, os.Stdout); err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "reconnect-check: FAIL:", err)
		os.Exit(1)
	}
	fmt.Println("reconnect-check: PASS")
}

func run(ctx context.Context, cfg config, logger *slog.Logger, out io.Writer) error {
	for _, id := range cfg.exchanges {
		if venues[id] == nil {
			return fmt.Errorf("unknown exchange %q", id)
		}
	}

	// Before any request: Go reads the proxy variables once.
	proxy, err := outagecheck.StartProxy()
	if err != nil {
		return fmt.Errorf("start proxy: %w", err)
	}
	defer proxy.Close()
	if err := proxy.Route(); err != nil {
		return err
	}

	ctx, cancel := context.WithCancel(ctx)
	var wg sync.WaitGroup
	defer wg.Wait()
	defer cancel()

	trackers := make(map[string]*tracker, len(cfg.exchanges))
	symbolCounts := make(map[string]int, len(cfg.exchanges))
	for _, id := range cfg.exchanges {
		t := newTracker()
		trackers[id] = t
		count, err := watch(ctx, &wg, venues[id](logger.With("venue", id)), t, logger)
		if err != nil {
			return fmt.Errorf("%s: %w", id, err)
		}
		symbolCounts[id] = count
		report(out, "%s: subscribing to %d %s perpetuals\n", id, count, ccxtutil.SettleAssetOf(id))
	}
	phase := func(p phase) {
		for _, t := range trackers {
			t.setPhase(p, time.Now())
		}
	}

	time.Sleep(cfg.warmup - baselineWindow)
	phase(baseline)
	time.Sleep(baselineWindow)
	phase(control)
	time.Sleep(max(cfg.recovery-reconnectAllowance, 0))
	phase(outages)
	goroutines := runtime.NumGoroutine()

	first := time.Now()
	cut := 0
	for _, offset := range outagecheck.Schedule {
		time.Sleep(time.Until(first.Add(offset)))
		closed := proxy.Outage(cfg.outage)
		cut += closed
		report(out, "t=%.0fs outage for %s: closed %d connections\n", offset.Seconds(), cfg.outage, closed)
	}
	time.Sleep(cfg.outage)
	phase(recovering)
	time.Sleep(cfg.recovery)

	var failures []string
	if cut == 0 {
		failures = append(failures, "no connection went through the proxy, so nothing was cut")
	}
	for _, id := range cfg.exchanges {
		results := trackers[id].results()
		if len(results) == 0 {
			failures = append(failures, id+": no ticker arrived before the outages, so nothing was judged")
		}
		for _, r := range results {
			report(out, "%s %s\n", id, r)
			if failure := r.failure(); failure != "" {
				failures = append(failures, id+": "+failure)
			}
		}
	}
	report(out, "goroutines: %d before the outages, %d after recovery\n", goroutines, runtime.NumGoroutine())

	switch {
	case !outagecheck.RaceEnabled:
		report(out, "races: not checked, built without -race\n")
	case cfg.raceLog == "":
		failures = append(failures, "GORACE has no log_path, so race reports cannot be judged")
	default:
		reports, err := outagecheck.ReadRaceLog(cfg.raceLog, os.Getpid())
		if err != nil {
			return fmt.Errorf("read race log: %w", err)
		}
		summary := outagecheck.SummarizeRaces(reports)
		report(out, "%s", summary)
		if summary.Guarded > 0 {
			failures = append(failures, fmt.Sprintf("%d race reports on market loading, reconnect backoff or this repository's code", summary.Guarded))
		}
	}

	if len(failures) > 0 {
		slices.Sort(failures)
		return fmt.Errorf("%s", strings.Join(failures, "; "))
	}
	return nil
}

// report writes a line of the result. A failed write to the terminal has nowhere
// better to be reported.
func report(out io.Writer, format string, args ...any) {
	_, _ = fmt.Fprintf(out, format, args...)
}

// watch subscribes to one venue's perpetuals the way the collector does, with the
// market and funding polls running alongside, and feeds the tickers to t. It
// returns the number of symbols.
func watch(ctx context.Context, wg *sync.WaitGroup, ex base.Exchange, t *tracker, logger *slog.Logger) (int, error) {
	markets, err := ex.Markets(ctx)
	if err != nil {
		return 0, fmt.Errorf("fetch markets: %w", err)
	}
	// Settled in the venue's coin, and priced in it or in USDT: Hyperliquid's are
	// settled in USDC and most are priced in USDT.
	asset := ccxtutil.SettleAssetOf(ex.ID())
	markets = domain.FilterMarkets(markets, domain.MarketFilter{
		QuoteAssets:  []string{"USDT", asset},
		SettleAssets: []string{asset},
		MarketTypes:  []domain.MarketType{domain.MarketTypePerpetual},
	})
	symbols := make([]string, 0, len(markets))
	for _, m := range markets {
		symbols = append(symbols, m.Symbol)
	}

	tickers, err := ex.Tickers(ctx, symbols)
	if err != nil {
		return 0, fmt.Errorf("subscribe tickers: %w", err)
	}
	funding, err := ex.FundingRates(ctx)
	if err != nil {
		return 0, fmt.Errorf("poll funding rates: %w", err)
	}

	wg.Add(3)
	go func() {
		defer wg.Done()
		for u := range tickers {
			t.observe(u, time.Now())
		}
	}()
	go func() {
		defer wg.Done()
		for range funding {
		}
	}()
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(marketsEvery)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				// Expected to fail during an outage.
				if _, err := ex.Markets(ctx); err != nil {
					logger.Warn("fetch markets error", "venue", ex.ID(), "error", err)
				}
			}
		}
	}()
	return len(symbols), nil
}
