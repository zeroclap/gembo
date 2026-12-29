package exchanges

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/exchanges/base/ccxtutil"
	"github.com/zeroclap/gembo/internal/exchanges/replay"
)

// The order limits a market carries (minimum amount, amount step, minimum cost
// and notional) decide whether the position preflight lets an order through.
// They come out of two things that can change without a line of ours changing:
// the venue's raw market reply, which CCXT keeps in Market.Info, and CCXT's own
// parsing of it. Issue #44: CCXT 4.5.92 changed Info from a parsed struct to
// the raw reply, a recording made with 4.5.44 kept the old shape, and replay
// served a zero minimum notional on Binance, a missing minimum cost on Bybit
// and a zero minimum amount on Gate, with every test green.
//
// So for each venue that has a recording, the limits that replay serves must
// equal what the venue's own reply says, read here with no CCXT in between.
// A recording in the wrong shape, a raw field that moves, and a mapper that
// stops reading one all fail. The expected values are not pinned: a venue is
// free to change a limit, and the next recording then follows it.

// recordedSymbols are the venue's BTC and ETH perpetuals, which every recording
// holds.
func recordedSymbols(venue string) (btc, eth string) {
	return ccxtutil.PerpetualSymbol(venue, "BTC"), ccxtutil.PerpetualSymbol(venue, "ETH")
}

// statedLimits are the order limits as a venue's raw reply states them.
type statedLimits struct {
	minAmount  decimal.Decimal
	amountStep decimal.Decimal
	// The cost floors are nil for a venue that states none, or whose floor
	// MapMarket does not carry in that field; such a field is not compared.
	minCost     *decimal.Decimal
	minNotional *decimal.Decimal
}

// readStatedLimits reads one venue's raw market reply (a recorded Market.Info).
// Where CCXT derives a limit from a field, this reads the same field, so the
// comment on each reader names the CCXT rule it mirrors.
type readStatedLimits func(info map[string]any) (statedLimits, error)

// statedLimitReaders has one reader per venue with a recording. A new venue
// adds its own (AGENTS.md, "Adding a new exchange").
var statedLimitReaders = map[string]readStatedLimits{
	// precision.amount = lotSizeFilter.qtyStep, limits.amount.min =
	// lotSizeFilter.minOrderQty, limits.cost.min = lotSizeFilter.minNotionalValue.
	// MapMarket carries the cost floor as MinCost only.
	"bybit": func(info map[string]any) (statedLimits, error) {
		lot, err := rawObject(info, "lotSizeFilter")
		if err != nil {
			return statedLimits{}, err
		}
		return statedFrom(lot, "minOrderQty", "qtyStep", "minNotionalValue", "")
	},

	// LOT_SIZE gives minQty and stepSize; MIN_NOTIONAL (or NOTIONAL) gives the
	// cost floor, as minNotional or notional. MapMarket carries it as both
	// MinCost and MinNotional. Aster's filters are Binance's.
	"binance": readFilterLimits,
	"aster":   readFilterLimits,

	// limits.amount.min = minTradeNum, limits.cost.min = minTradeUSDT, which
	// MapMarket carries as MinCost only. The step is sizeMultiplier, which
	// MapMarket reads itself (ccxtutil.amountStepOf).
	"bitget": func(info map[string]any) (statedLimits, error) {
		return statedFrom(info, "minTradeNum", "sizeMultiplier", "minTradeUSDT", "")
	},

	// limits.amount.min = order_size_min. precision.amount is 1 contract, or
	// order_size_min when the contract is decimal (enable_decimal). Gate states
	// no cost floor.
	"gate": func(info map[string]any) (statedLimits, error) {
		minAmount, err := rawPositive(info, "order_size_min")
		if err != nil {
			return statedLimits{}, err
		}
		step := decimal.NewFromInt(1)
		if decimalContract, _ := info["enable_decimal"].(bool); decimalContract {
			step = minAmount
		}
		return statedLimits{minAmount: minAmount, amountStep: step}, nil
	},

	// HTX states the smallest order in contracts (min_order_volume), and takes
	// whole contracts (volume_precision 0; issue #49). CCXT's minimum is
	// contract_size, in coins, which MapMarket replaces.
	"htx": func(info map[string]any) (statedLimits, error) {
		minAmount, err := rawPositive(info, "min_order_volume")
		if err != nil {
			return statedLimits{}, err
		}
		precision, ok := info["volume_precision"].(float64)
		if !ok {
			return statedLimits{}, fmt.Errorf("volume_precision is a %T, want a number", info["volume_precision"])
		}
		return statedLimits{minAmount: minAmount, amountStep: decimal.New(1, -int32(precision))}, nil
	},

	// precision.amount = 10^-szDecimals. The venue states no minimum amount,
	// and its $10 cost floor is in no reply (CCXT writes it in), so it is not
	// compared.
	"hyperliquid": func(info map[string]any) (statedLimits, error) {
		v, ok := info["szDecimals"].(float64)
		if !ok || v < 0 || v != math.Trunc(v) {
			return statedLimits{}, fmt.Errorf("szDecimals is %v, not a count of decimals", info["szDecimals"])
		}
		return statedLimits{amountStep: decimal.New(1, -int32(v))}, nil
	},

	// limits.amount.min and precision.amount are both lotSize, in contracts.
	// KuCoin states no cost floor.
	"kucoin": func(info map[string]any) (statedLimits, error) {
		return statedFrom(info, "lotSize", "lotSize", "", "")
	},

	// limits.amount.min = minSz, precision.amount = lotSz. OKX states no cost
	// floor.
	"okx": func(info map[string]any) (statedLimits, error) {
		return statedFrom(info, "minSz", "lotSz", "", "")
	},

	// limits.amount.min = minAmount, precision.amount = stepSize and
	// limits.cost.min = minTotal, which MapMarket carries as MinCost only.
	"whitebit": func(info map[string]any) (statedLimits, error) {
		return statedFrom(info, "minAmount", "stepSize", "minTotal", "")
	},
}

// statedFrom reads the amount fields and, when their keys are given, the cost
// floors, each of which must then be present and positive.
func statedFrom(obj map[string]any, minAmountKey, stepKey, minCostKey, minNotionalKey string) (statedLimits, error) {
	var out statedLimits
	var err error
	if out.minAmount, err = rawPositive(obj, minAmountKey); err != nil {
		return out, err
	}
	if out.amountStep, err = rawPositive(obj, stepKey); err != nil {
		return out, err
	}
	for key, dst := range map[string]**decimal.Decimal{minCostKey: &out.minCost, minNotionalKey: &out.minNotional} {
		if key == "" {
			continue
		}
		v, err := rawPositive(obj, key)
		if err != nil {
			return out, err
		}
		*dst = &v
	}
	return out, nil
}

func rawObject(obj map[string]any, key string) (map[string]any, error) {
	v, ok := obj[key].(map[string]any)
	if !ok {
		return nil, fmt.Errorf("info has no %q object (a parsed struct, not the venue's reply?)", key)
	}
	return v, nil
}

// rawPositive reads obj[key] as a decimal the venue states, which must be
// present and positive. Venues state numbers as strings and sometimes as JSON
// numbers.
func rawPositive(obj map[string]any, key string) (decimal.Decimal, error) {
	var d decimal.Decimal
	var err error
	switch v := obj[key].(type) {
	case string:
		d, err = decimal.NewFromString(v)
	case float64:
		d = decimal.NewFromFloat(v)
	case nil:
		return d, fmt.Errorf("%q is missing", key)
	default:
		return d, fmt.Errorf("%q is a %T, not a number", key, v)
	}
	if err != nil {
		return d, fmt.Errorf("%q: %w", key, err)
	}
	if !d.IsPositive() {
		return d, fmt.Errorf("%q is %s, want a positive limit", key, d)
	}
	return d, nil
}

// limitProblems lists where the market that replay serves departs from the
// limits the venue states.
func limitProblems(got domain.Market, want statedLimits) []string {
	var problems []string
	check := func(name string, got, want decimal.Decimal) {
		if !got.Equal(want) {
			problems = append(problems, fmt.Sprintf("%s = %s, the venue states %s", name, got, want))
		}
	}
	check("min_amount", got.MinAmount, want.minAmount)
	check("amount_step", got.AmountStep, want.amountStep)
	if want.minCost != nil {
		check("min_cost", got.MinCost, *want.minCost)
	}
	if want.minNotional != nil {
		check("min_notional", got.MinNotional, *want.minNotional)
	}
	return problems
}

// recordedVenues are the venues with a recording, by their fixture directory.
func recordedVenues(t *testing.T) map[string]string {
	t.Helper()
	files, err := filepath.Glob(filepath.Join("*", "testdata", "fixtures", "markets.json"))
	if err != nil {
		t.Fatal(err)
	}
	venues := map[string]string{}
	for _, f := range files {
		dir := filepath.Dir(f)
		venues[filepath.Base(filepath.Dir(filepath.Dir(dir)))] = dir
	}
	if len(venues) == 0 {
		t.Fatal("found no recording under */testdata/fixtures")
	}
	return venues
}

func TestRecordedOrderLimitsAreWhatTheVenueStates(t *testing.T) {
	venues := recordedVenues(t)
	names := make([]string, 0, len(venues))
	for v := range venues {
		names = append(names, v)
	}
	sort.Strings(names)

	for _, venue := range names {
		t.Run(venue, func(t *testing.T) {
			read, ok := statedLimitReaders[venue]
			if !ok {
				t.Fatalf("%s has a recording but no reader of its raw order limits: add one to statedLimitReaders", venue)
			}
			dir := venues[venue]
			fx, err := replay.LoadVenueFixtures(venue, dir)
			if err != nil {
				t.Fatal(err)
			}
			client, err := replay.New(slog.New(slog.NewTextHandler(io.Discard, nil)), venue, dir)
			if err != nil {
				t.Fatal(err)
			}
			served, err := client.Markets(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			bySymbol := map[string]domain.Market{}
			for _, m := range served {
				bySymbol[m.Symbol] = m
			}

			btc, eth := recordedSymbols(venue)
			for _, symbol := range []string{btc, eth} {
				raw, ok := fx.Markets[symbol]
				if !ok {
					t.Errorf("the recording has no %s", symbol)
					continue
				}
				info, ok := raw.Info.(map[string]any)
				if !ok {
					t.Errorf("%s: info is a %T, want the venue's raw reply as an object (recorded with an older CCXT?)", symbol, raw.Info)
					continue
				}
				want, err := read(info)
				if err != nil {
					t.Errorf("%s: %v", symbol, err)
					continue
				}
				for _, p := range limitProblems(bySymbol[symbol], want) {
					t.Errorf("%s: replay serves %s", symbol, p)
				}
			}
		})
	}
}

// readFilterLimits reads the order limits of a market from the filters list that
// Binance and Aster state them in.
func readFilterLimits(info map[string]any) (statedLimits, error) {
	filters, ok := info["filters"].([]any)
	if !ok {
		return statedLimits{}, fmt.Errorf("info has no filters list (a parsed struct, not the venue's reply?)")
	}
	byType := map[string]map[string]any{}
	for _, f := range filters {
		if fm, ok := f.(map[string]any); ok {
			if t, _ := fm["filterType"].(string); t != "" {
				byType[t] = fm
			}
		}
	}
	lot, ok := byType["LOT_SIZE"]
	if !ok {
		return statedLimits{}, fmt.Errorf("filters have no LOT_SIZE")
	}
	cost, ok := byType["MIN_NOTIONAL"]
	if !ok {
		if cost, ok = byType["NOTIONAL"]; !ok {
			return statedLimits{}, fmt.Errorf("filters have neither MIN_NOTIONAL nor NOTIONAL")
		}
	}
	minAmount, err := rawPositive(lot, "minQty")
	if err != nil {
		return statedLimits{}, fmt.Errorf("LOT_SIZE: %w", err)
	}
	step, err := rawPositive(lot, "stepSize")
	if err != nil {
		return statedLimits{}, fmt.Errorf("LOT_SIZE: %w", err)
	}
	floor, err := rawPositive(cost, "notional")
	if err != nil {
		if floor, err = rawPositive(cost, "minNotional"); err != nil {
			return statedLimits{}, fmt.Errorf("cost filter: %w", err)
		}
	}
	return statedLimits{minAmount: minAmount, amountStep: step, minCost: &floor, minNotional: &floor}, nil
}

// doctoredReplies are the failures behind issue #44, each made from a venue's
// recorded reply and each of which the venue's reader must refuse.
var doctoredReplies = map[string]map[string]func(info map[string]any){
	"hyperliquid": {
		"no size decimals":          func(info map[string]any) { delete(info, "szDecimals") },
		"size decimals not a count": func(info map[string]any) { info["szDecimals"] = "3" },
	},
	"bybit": {
		"no minimum cost": func(info map[string]any) {
			delete(info["lotSizeFilter"].(map[string]any), "minNotionalValue")
		},
		"no amount step": func(info map[string]any) {
			delete(info["lotSizeFilter"].(map[string]any), "qtyStep")
		},
	},
	"aster": {
		"no filters": func(info map[string]any) { delete(info, "filters") },
		"no minimum notional": func(info map[string]any) {
			var kept []any
			for _, f := range info["filters"].([]any) {
				if t := f.(map[string]any)["filterType"]; t != "MIN_NOTIONAL" && t != "NOTIONAL" {
					kept = append(kept, f)
				}
			}
			info["filters"] = kept
		},
		"no lot size": func(info map[string]any) {
			var kept []any
			for _, f := range info["filters"].([]any) {
				if f.(map[string]any)["filterType"] != "LOT_SIZE" {
					kept = append(kept, f)
				}
			}
			info["filters"] = kept
		},
	},
	"binance": {
		"no filters, as in the old recording": func(info map[string]any) { delete(info, "filters") },
		"no minimum notional": func(info map[string]any) {
			var kept []any
			for _, f := range info["filters"].([]any) {
				if t := f.(map[string]any)["filterType"]; t != "MIN_NOTIONAL" && t != "NOTIONAL" {
					kept = append(kept, f)
				}
			}
			info["filters"] = kept
		},
	},
	"whitebit": {
		"minimum cost 0":   func(info map[string]any) { info["minTotal"] = "0" },
		"no amount step":   func(info map[string]any) { delete(info, "stepSize") },
		"minimum amount 0": func(info map[string]any) { info["minAmount"] = "0" },
	},
	"bitget": {
		"minimum cost 0":  func(info map[string]any) { info["minTradeUSDT"] = "0" },
		"no amount step":  func(info map[string]any) { delete(info, "sizeMultiplier") },
		"no minimum size": func(info map[string]any) { delete(info, "minTradeNum") },
	},
	"gate": {
		"minimum amount 0, as in the old recording": func(info map[string]any) { info["order_size_min"] = "0" },
		"no minimum amount":                         func(info map[string]any) { delete(info, "order_size_min") },
	},
	"htx": {
		"minimum order 0":     func(info map[string]any) { info["min_order_volume"] = float64(0) },
		"no volume precision": func(info map[string]any) { delete(info, "volume_precision") },
	},
	"kucoin": {
		"lot size 0":  func(info map[string]any) { info["lotSize"] = float64(0) },
		"no lot size": func(info map[string]any) { delete(info, "lotSize") },
	},
	"okx": {
		"no minimum size": func(info map[string]any) { delete(info, "minSz") },
		"no lot size":     func(info map[string]any) { delete(info, "lotSz") },
	},
}

// The check must have teeth: it has to refuse a reply that is in the old shape
// or that lost a limit, and to report a served limit that departs from the
// stated one.
func TestOrderLimitChecksCatchWhatWentWrongBefore(t *testing.T) {
	for venue, dir := range recordedVenues(t) {
		read, ok := statedLimitReaders[venue]
		if !ok {
			continue // TestRecordedOrderLimitsAreWhatTheVenueStates reports it
		}
		fx, err := replay.LoadVenueFixtures(venue, dir)
		if err != nil {
			t.Fatal(err)
		}
		_, eth := recordedSymbols(venue)
		info, ok := fx.Markets[eth].Info.(map[string]any)
		if !ok {
			continue // reported by the same test
		}

		t.Run(venue+"/info is a parsed struct", func(t *testing.T) {
			// CCXT 4.5.44 kept a parsed struct here.
			if _, err := read(map[string]any{"Id": "x", "Precision": map[string]any{}}); err == nil {
				t.Error("a parsed struct in place of the venue's reply was accepted")
			}
		})

		doctors := doctoredReplies[venue]
		if len(doctors) == 0 {
			t.Errorf("%s has no doctored replies: add some to doctoredReplies", venue)
		}
		for name, doctor := range doctors {
			t.Run(venue+"/"+name, func(t *testing.T) {
				if _, err := read(info); err != nil {
					t.Fatalf("the recorded reply itself was refused: %v", err)
				}
				doctored := cloneObject(t, info)
				doctor(doctored)
				if _, err := read(doctored); err == nil {
					t.Error("the doctored reply was accepted")
				}
			})
		}

		t.Run(venue+"/served limits that differ", func(t *testing.T) {
			want, err := read(info)
			if err != nil {
				t.Fatal(err)
			}
			served := domain.Market{
				MinAmount: want.minAmount, AmountStep: want.amountStep,
				MinCost: derefOr(want.minCost), MinNotional: derefOr(want.minNotional),
			}
			if p := limitProblems(served, want); len(p) != 0 {
				t.Fatalf("limits that equal the stated ones were reported: %v", p)
			}
			mutations := map[string]func(*domain.Market){
				"min_amount": func(m *domain.Market) {
					m.MinAmount = decimal.Zero
					if want.minAmount.IsZero() { // the venue states no minimum
						m.MinAmount = decimal.NewFromInt(1)
					}
				},
				"amount_step": func(m *domain.Market) { m.AmountStep = want.amountStep.Add(decimal.NewFromInt(1)) },
			}
			if want.minCost != nil {
				mutations["min_cost"] = func(m *domain.Market) { m.MinCost = decimal.Zero }
			}
			if want.minNotional != nil {
				mutations["min_notional"] = func(m *domain.Market) { m.MinNotional = decimal.Zero }
			}
			for name, mutate := range mutations {
				m := served
				mutate(&m)
				if p := limitProblems(m, want); len(p) != 1 || !strings.HasPrefix(p[0], name+" ") {
					t.Errorf("%s changed: reported %v", name, p)
				}
			}
		})
	}
}

func derefOr(d *decimal.Decimal) decimal.Decimal {
	if d == nil {
		return decimal.Zero
	}
	return *d
}

// cloneObject deep-copies a decoded reply, so that a test can doctor it.
func cloneObject(t *testing.T, in map[string]any) map[string]any {
	t.Helper()
	b, err := json.Marshal(in)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	if err := json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}
