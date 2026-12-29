package exchanges

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strconv"
	"testing"
	"time"

	ccxt "github.com/ccxt/ccxt/go/v4"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/config"
	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/replay"
)

// What a settlement is made of (issue #168) is read here from each venue's own
// recorded reply, with no CCXT in between, and compared with what Gembo maps.

// statedSettlement says where a venue's reply states the paid rate and the
// settlement time, and in what unit.
var statedSettlement = map[string]struct {
	rate, time string
	unit       time.Duration
}{
	"aster":       {"fundingRate", "fundingTime", time.Millisecond},
	"binance":     {"fundingRate", "fundingTime", time.Millisecond},
	"bitget":      {"fundingRate", "fundingTime", time.Millisecond},
	"bybit":       {"fundingRate", "fundingRateTimestamp", time.Millisecond},
	"gate":        {"r", "t", time.Second},
	"htx":         {"funding_rate", "funding_time", time.Millisecond},
	"hyperliquid": {"fundingRate", "time", time.Millisecond},
	"kucoin":      {"fundingRate", "timepoint", time.Millisecond},
	"okx":         {"realizedRate", "fundingTime", time.Millisecond},
	"whitebit":    {"fundingRate", "fundingTime", time.Second},
}

// settlementLine is a settlement as the tests compare it.
func settlementLine(at time.Time, rate string) string {
	return fmt.Sprintf("%s %s", at.UTC().Format(time.RFC3339Nano), rate)
}

func lines(settlements []domain.FundingSettlement) []string {
	var out []string
	for _, s := range settlements {
		out = append(out, settlementLine(s.SettledAt, s.Rate.String()))
	}
	return out
}

// statedLines are a recording's rows as the venue states them, oldest first and
// to the second.
func statedLines(t *testing.T, venue string, rows []ccxt.FundingRateHistory) []string {
	t.Helper()
	where, ok := statedSettlement[venue]
	if !ok {
		t.Fatalf("%s has recorded funding history but no entry in statedSettlement", venue)
	}
	var out []string
	for _, row := range rows {
		var stamp int64
		switch v := row.Info[where.time].(type) {
		case string:
			n, err := strconv.ParseInt(v, 10, 64)
			if err != nil {
				t.Fatalf("%s: %s = %q", venue, where.time, v)
			}
			stamp = n
		case float64:
			stamp = int64(v)
		default:
			t.Fatalf("%s: %s is a %T, not a time", venue, where.time, v)
		}
		// KuCoin states its rates as JSON numbers, which the recording holds
		// as text or as numbers.
		stated, ok := row.Info[where.rate]
		if !ok || stated == nil {
			t.Fatalf("%s: a row has no %s", venue, where.rate)
		}
		rate := fmt.Sprint(stated)
		at := time.Unix(0, stamp*int64(where.unit)).Truncate(time.Second)
		out = append(out, settlementLine(at, canonical(t, rate)))
	}
	slices.Sort(out) // by time: the lines begin with it
	return out
}

// canonical is a venue's decimal as decimal.Decimal writes it.
func canonical(t *testing.T, rate string) string {
	t.Helper()
	d, err := decimal.NewFromString(rate)
	if err != nil {
		t.Fatalf("rate %q: %v", rate, err)
	}
	return d.String()
}

// everything is a window that holds every recorded row.
func everything() ccxtutil.HistoryWindow {
	return ccxtutil.HistoryWindow{SinceMs: 0, UntilMs: time.Date(2200, 1, 1, 0, 0, 0, 0, time.UTC).UnixMilli()}
}

func TestRecordedFundingHistoryIsWhatTheVenueStates(t *testing.T) {
	for venue, dir := range recordedVenues(t) {
		t.Run(venue, func(t *testing.T) {
			fx, err := replay.LoadVenueFixtures(venue, dir)
			if err != nil {
				t.Fatal(err)
			}
			btc, eth := recordedSymbols(venue)
			for _, symbol := range []string{btc, eth} {
				rows := fx.History[symbol]
				// A week of 8 h settlements, which replay has to serve.
				if len(rows) < 21 {
					t.Fatalf("%s: the recording holds %d settlements, want at least a week of them", symbol, len(rows))
				}
				want := statedLines(t, venue, rows)

				got, err := ccxtutil.MapFundingHistory(rows, venue, everything())
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(lines(got), want) {
					t.Errorf("%s: mapped\n%v\nthe venue states\n%v", symbol, lines(got), want)
				}

				// Pages overlap and come newest first: order and repeats change nothing.
				shuffled := slices.Concat(rows, rows)
				slices.Reverse(shuffled)
				again, err := ccxtutil.MapFundingHistory(shuffled, venue, everything())
				if err != nil {
					t.Fatal(err)
				}
				if !slices.Equal(lines(again), want) {
					t.Errorf("%s: rows twice over and reversed give\n%v\nwant\n%v", symbol, lines(again), want)
				}
			}
		})
	}
}

// doctoredRow is a copy of a recorded row whose Info can be changed.
func doctoredRow(t *testing.T, venue string) ccxt.FundingRateHistory {
	t.Helper()
	fx, err := replay.LoadVenueFixtures(venue, recordedVenues(t)[venue])
	if err != nil {
		t.Fatal(err)
	}
	btc, _ := recordedSymbols(venue)
	row := fx.History[btc][0]
	info := map[string]any{}
	for k, v := range row.Info {
		info[k] = v
	}
	row.Info = info
	return row
}

// OKX states the rate it announced beside the rate it paid; where they differ,
// what was paid counts.
func TestRecordedOKXSettlementIsTheRealizedRate(t *testing.T) {
	row := doctoredRow(t, "okx")
	row.Info["fundingRate"], row.Info["realizedRate"] = "0.0009", "0.0001"
	got, err := ccxtutil.MapFundingHistory([]ccxt.FundingRateHistory{row}, "okx", everything())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].Rate.String() != "0.0001" {
		t.Errorf("got %+v, want the realized 0.0001", got)
	}
}

// Binance's times carry milliseconds: the same settlement read with others is
// still one.
func TestRecordedBinanceSettlementIsToTheSecond(t *testing.T) {
	row := doctoredRow(t, "binance")
	later := *row.Timestamp/1000*1000 + 7
	jittered := row
	jittered.Timestamp = &later

	got, err := ccxtutil.MapFundingHistory([]ccxt.FundingRateHistory{row, jittered}, "binance", everything())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].SettledAt.Nanosecond() != 0 || got[0].SettledAt.Unix() != *row.Timestamp/1000 {
		t.Errorf("got %+v, want one settlement at the whole second", got)
	}
}

// Replay offers what the venue's live adapter offers, serves every recorded
// settlement, and gives each the same time on every call.
func TestReplayServesFundingHistoryAsTheLiveAdapterWould(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	for venue, dir := range recordedVenues(t) {
		if _, off := config.InactiveReason(venue); off {
			continue // it has no live adapter to compare with
		}
		t.Run(venue, func(t *testing.T) {
			live, err := BuildPublicRegistry(&config.Config{Exchanges: []config.ExchangeCfg{{ID: venue, Enabled: true}}}, logger).Get(venue)
			if err != nil {
				t.Fatal(err)
			}
			client, err := replay.New(logger, venue, dir)
			if err != nil {
				t.Fatal(err)
			}
			replayed := client.Adapter()

			_, liveOne := live.(base.FundingHistoryReader)
			reader, replayOne := replayed.(base.FundingHistoryReader)
			if !liveOne || !replayOne {
				t.Fatalf("reads funding history: live %v, replay %v", liveOne, replayOne)
			}
			_, liveAll := live.(base.AllFundingHistoryReader)
			all, replayAll := replayed.(base.AllFundingHistoryReader)
			if liveAll != replayAll {
				t.Fatalf("reads every contract at once: live %v, replay %v", liveAll, replayAll)
			}

			fx, err := replay.LoadVenueFixtures(venue, dir)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now()
			since := now.Add(-30 * 24 * time.Hour)
			btc, eth := recordedSymbols(venue)
			first, err := reader.FundingSettlements(context.Background(), btc, since, now)
			if err != nil {
				t.Fatal(err)
			}
			if len(first) != len(fx.History[btc]) {
				t.Errorf("replay serves %d of %d recorded settlements", len(first), len(fx.History[btc]))
			}
			second, err := reader.FundingSettlements(context.Background(), btc, since, time.Now())
			if err != nil {
				t.Fatal(err)
			}
			if !slices.Equal(lines(first), lines(second)) {
				t.Errorf("two calls differ:\n%v\n%v", lines(first), lines(second))
			}

			if replayAll {
				every, err := all.AllFundingSettlements(context.Background(), since, now)
				if err != nil {
					t.Fatal(err)
				}
				if want := len(fx.History[btc]) + len(fx.History[eth]); len(every) != want {
					t.Errorf("replay of every contract serves %d settlements, want %d", len(every), want)
				}
			}
		})
	}
}
