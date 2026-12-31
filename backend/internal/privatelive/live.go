package privatelive

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"slices"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/ciaccounts"
	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/e2eprivate"
	"github.com/zeroclap/gembo/internal/exchanges"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/accountcheck"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/pkg/orderguard"
	"github.com/zeroclap/gembo/internal/pkg/venueaccounts"
)

const (
	// ConfigEnv names the configuration file the ci caps are read from.
	ConfigEnv = "GEMBO_PRIVATE_CONFIG"
	// defaultConfig is where it is from an adapter's package directory.
	defaultConfig = "../../../configs/config.yaml"
	// deadline is how long a venue's checks may take. The cleanup has its own
	// time on top, and the test's -timeout must be above both.
	deadline = 12 * time.Minute
)

// CCXT is the public data the market is picked from, read on the adapter's own
// CCXT instance. The HTTP recorder is put on the same instance.
type CCXT interface {
	FetchTickers(options ...ccxt.FetchTickersOptions) (ccxt.Tickers, error)
	FetchTicker(symbol string, options ...ccxt.FetchTickerOptions) (ccxt.Ticker, error)
	FetchBidsAsks(options ...ccxt.FetchBidsAsksOptions) (ccxt.Tickers, error)
	FetchFundingRate(symbol string, options ...ccxt.FetchFundingRateOptions) (ccxt.FundingRate, error)
}

// Exchange is what the checks use of an adapter, before the guard is put around
// it.
type Exchange interface {
	base.PrivateExchange
	base.DepthReader
}

// Adapter is one venue's adapter, built with its test account's key.
type Adapter struct {
	Client         Exchange
	CCXT           CCXT
	FundingHistory func(ctx context.Context) ([]base.FundingHistoryEntry, error)
	// BookTicker says that FetchTickers holds no bid or ask, so they are read
	// with FetchBidsAsks (Binance).
	BookTicker bool
	// Settings is Account.Settings, for a venue that needs it.
	Settings func(ctx context.Context, p base.ExchangePosition) (mode string, leverage decimal.Decimal, err error)
	// TwoPositions opens a second position, to see what the first message of the
	// position stream holds with two open (Bybit).
	TwoPositions bool
	// MarginMode and AbsenceUnprovable are Account's.
	MarginMode        string
	AbsenceUnprovable bool
	// Signed is what sends the adapter's signed requests, when that is not the
	// CCXT instance: the recorder is put on it (WhiteBIT, issue #337).
	Signed any
}

// Test makes the checks on a venue's test account, each as a subtest of t. It
// needs the account's CI_* key in the environment and fails without it: a run
// that could not happen is not a pass. SENDS REAL ORDERS.
//
// It prints one "result <venue> <check> pass|fail|not_run|skip" line per check, a
// "note <venue> ..." line for what a check saw, and, when none failed, the
// redacted replies of the venue's private endpoints.
func Test(t *testing.T, venue string, build func(domain.ExchangeCredential) Adapter) {
	t.Helper()
	cred, complete := ciaccounts.Credential(venue, os.Getenv)
	if !complete {
		t.Fatalf("the %s test account's key is not complete in the environment (CI_*_API_KEY, _API_SECRET, and _API_PASSPHRASE for OKX)", venue)
	}
	path := os.Getenv(ConfigEnv)
	if path == "" {
		path = defaultConfig
	}
	// A missing file would load the defaults, which have no caps.
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("configuration: %v", err)
	}
	cfg, err := config.Load(path)
	if err != nil {
		t.Fatalf("configuration: %v", err)
	}

	a := build(cred)
	rec := &Recorder{}
	signed := a.Signed
	if signed == nil {
		signed = a.CCXT
	}
	if err := rec.Install(signed); err != nil {
		t.Fatal(err)
	}
	guard, approve, err := newGuard(cfg, venue, a.ticker(venue))
	if err != nil {
		t.Fatal(err)
	}
	client := orderguard.Wrap(a.Client, guard)

	ctx, cancel := context.WithTimeout(context.Background(), deadline)
	defer cancel()
	account := Account{
		Client:            client,
		Approve:           approve,
		FundingHistory:    a.FundingHistory,
		Settings:          a.Settings,
		MarginMode:        a.MarginMode,
		AbsenceUnprovable: a.AbsenceUnprovable,
		Pick: func(ctx context.Context) (Market, error) {
			return pick(ctx, e2eprivate.DefaultRules(), a.data(venue))
		},
		Note: func(text string) { fmt.Printf("note %s %s\n", venue, text) },
	}
	if a.TwoPositions {
		account.Second = func(ctx context.Context, first Market) (Market, error) {
			return pick(ctx, e2eprivate.DefaultRules(), a.data(venue), first.Symbol)
		}
	}
	step := func(name string, check func() error) {
		rec.Step(name)
		t.Run(name, func(t *testing.T) {
			err := check()
			verdict := "pass"
			switch {
			case errors.Is(err, ErrNotRun):
				verdict = "not_run"
			case errors.Is(err, ErrNothingToCheck):
				verdict = "skip"
			case err != nil:
				verdict = "fail"
			}
			fmt.Printf("result %s %s %s\n", venue, name, verdict)
			switch verdict {
			case "not_run", "skip":
				t.Skip(err)
			case "fail":
				t.Error(err)
			}
		})
	}
	readAccount(ctx, venue, cred, step)
	Run(ctx, account, DefaultTiming(), step)

	// Recordings are of a run in which nothing failed (issue #73).
	if !t.Failed() {
		if err := rec.Write(os.Stdout, venue, cred.APIKey, cred.APISecret, cred.Passphrase); err != nil {
			t.Error(err)
		}
	}
}

// readAccount reads the key, wallets, networks, addresses and movements of the
// account (issue #374). It has a client of its own, which the recorder is not on:
// these replies name the account and its addresses.
func readAccount(ctx context.Context, venue string, cred domain.ExchangeCredential, step Step) {
	if !slices.Contains(venueaccounts.Covered, venue) {
		return
	}
	r, err := exchanges.NewAccountReader(slog.New(slog.DiscardHandler), cred.Key())
	for _, c := range accountcheck.Checks(venue) {
		step("Account_"+c.Name, func() error {
			if err != nil {
				return err
			}
			err := c.Run(ctx, r)
			if accountcheck.NotServed(err) {
				return fmt.Errorf("%w: %w", ErrNothingToCheck, err)
			}
			return err
		})
	}
}

// ticker reads one market's price, for the guard to value an order at.
func (a Adapter) ticker(venue string) tickerFunc {
	return func(_ context.Context, symbol string) (*domain.Ticker, error) {
		name, _ := ccxtutil.VenueSymbol(venue, symbol)
		raw, err := a.CCXT.FetchTicker(name)
		if err != nil {
			return nil, fmt.Errorf("fetch ticker %s: %w", symbol, err)
		}
		t := tickerOf(raw, venue, symbol, time.Now().UTC())
		return &t, nil
	}
}

// tickerOf maps CCXT's ticker of the contract Gembo names symbol. CCXT states
// Hyperliquid's volume of 24 h in money alone.
func tickerOf(raw ccxt.Ticker, venue, symbol string, now time.Time) domain.Ticker {
	t := ccxtutil.MapTicker(raw, venue, now)
	t.Symbol = symbol
	if t.Volume24h.IsZero() && raw.QuoteVolume != nil && t.Price.IsPositive() {
		t.Volume24h = decimal.NewFromFloat(*raw.QuoteVolume).Div(t.Price)
	}
	return t
}

func (a Adapter) data(venue string) marketData {
	names := map[string]string{} // CCXT's name of a contract, to Gembo's
	return marketData{
		venue: venue,
		markets: func(ctx context.Context) ([]domain.Market, error) {
			markets, err := a.Client.Markets(ctx)
			for _, m := range markets {
				if name, ok := ccxtutil.VenueSymbol(venue, m.Symbol); ok {
					names[name] = m.Symbol
				}
			}
			return markets, err
		},
		tickers: func(context.Context) ([]domain.Ticker, error) {
			now := time.Now().UTC()
			raw, err := a.CCXT.FetchTickers()
			if err != nil {
				return nil, fmt.Errorf("fetch tickers: %w", err)
			}
			var books ccxt.Tickers
			if a.BookTicker {
				if books, err = a.CCXT.FetchBidsAsks(); err != nil {
					return nil, fmt.Errorf("fetch best bids and asks: %w", err)
				}
			}
			out := make([]domain.Ticker, 0, len(raw.Tickers))
			for symbol, r := range raw.Tickers {
				name, ok := names[symbol]
				if !ok {
					continue
				}
				t := tickerOf(r, venue, name, now)
				if b, ok := books.Tickers[symbol]; ok {
					best := ccxtutil.MapBidAsk(b, venue, now)
					t.Bid, t.Ask = best.Bid, best.Ask
				}
				out = append(out, t)
			}
			return out, nil
		},
		nextFunding: func(_ context.Context, symbol string) (time.Time, error) {
			name, _ := ccxtutil.VenueSymbol(venue, symbol)
			raw, err := a.CCXT.FetchFundingRate(name)
			if err != nil {
				return time.Time{}, fmt.Errorf("fetch funding rate %s: %w", symbol, err)
			}
			return ccxtutil.MapFundingRate(raw, venue, time.Now().UTC()).NextFundingTime, nil
		},
		book: func(ctx context.Context, symbol string, limit int) (base.OrderBook, error) {
			return e2eprivate.ReadBook(ctx, e2eprivate.DefaultRules(), a.Client, symbol, limit, time.Now().UTC())
		},
	}
}
