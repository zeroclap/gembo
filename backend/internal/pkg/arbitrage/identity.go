package arbitrage

import (
	"fmt"
	"log/slog"
	"sort"
	"sync"
	"time"

	"github.com/zeroclap/gembo/internal/domain"
)

// Opportunities are paired by CCXT symbol, which is built from the ticker
// alone. Two assets that share a ticker therefore look like one instrument with
// a huge spread: Bybit and OKX list ON as On Semiconductor stock at about 71,
// Binance and Gate list it as the Orochi Network coin at about 0.10 (issue #29).
//
// IdentityRules is the check that runs before a pair is computed. A pair is
// verified only when both contracts are known, neither is on the deny list and
// both report the same asset class. Anything else is unverified and produces no
// opportunity: the rule fails safe, so a venue that reports no class (HTX, Aster)
// is not paired until its field is mapped.
//
// Two limits are known. The class separates a stock from a coin but not two
// coins that share a ticker, so those need a deny list entry. And a venue that
// files a real pair under another class (Gate lists PAXG and XAUT as metals and
// USDC as forex) loses it until an override exists.

// UnverifiedReason says why a pair is not verified. The empty value means it is.
type UnverifiedReason string

const (
	// PairVerified is the zero value: nothing stops the pair.
	PairVerified UnverifiedReason = ""
	// ReasonNoMarket means a contract's market metadata is not in the store, so
	// nothing is known about it.
	ReasonNoMarket UnverifiedReason = "no_market"
	// ReasonDenied means a contract is on the deny list.
	ReasonDenied UnverifiedReason = "denied"
	// ReasonUnknownClass means a venue did not report the contract's asset class.
	ReasonUnknownClass UnverifiedReason = "unknown_asset_class"
	// ReasonClassMismatch means the two contracts track different kinds of asset.
	ReasonClassMismatch UnverifiedReason = "asset_class_mismatch"
)

// DeniedInstrument is a contract that is never paired with another venue's.
type DeniedInstrument struct {
	ExchangeID string
	NativeID   string // the venue's own instrument id, not the CCXT symbol
	Reason     string // why it cannot be paired, with the evidence
}

type instrumentKey struct{ exchangeID, nativeID string }

// IdentityRules decides whether two venues' contracts for one symbol are the
// same instrument. The zero value checks asset classes and denies nothing.
type IdentityRules struct {
	denied map[instrumentKey]string
}

// NewIdentityRules returns rules that deny the given instruments.
func NewIdentityRules(denied ...DeniedInstrument) IdentityRules {
	r := IdentityRules{denied: make(map[instrumentKey]string, len(denied))}
	for _, d := range denied {
		r.denied[instrumentKey{d.ExchangeID, d.NativeID}] = d.Reason
	}
	return r
}

// defaultDenied are contracts found, on 2026-12-01, to be priced in a way that
// is not comparable with another venue's contract of the same symbol and class.
// The rule is reactive: a new collision of the same class is paired until
// someone adds it here. Each entry names the evidence; re-check it before
// removing one.
var defaultDenied = []DeniedInstrument{
	{
		ExchangeID: "gate", NativeID: "ANTA_USDT",
		Reason: "tracks Anta Sports (HK 2020); the ANTA contracts on Bybit track Antalpha (US), another stock",
	},
	{
		ExchangeID: "gate", NativeID: "EDGE_USDT",
		Reason: "tracks Definitive; the EDGE contracts on Bybit, Binance and OKX track edgeX, another coin. " +
			"Delisted on 2026-11-13; kept in case it is listed again. Probably the 127% EDGE spread of the #1 baseline",
	},
	{
		ExchangeID: "gate", NativeID: "KR200_USDT",
		Reason: "quotes the KOSPI 200 in USD (about 0.62) where OKX quotes index points (about 836): the same index in another unit",
	},
	{
		ExchangeID: "okx", NativeID: "OPENAI-USDT-SWAP",
		Reason: "priced at a tenth of Binance and Gate (OKX's own index converts their prices by 0.1); also pre-market, see #50",
	},
}

// DefaultIdentityRules are the rules the workers and the API use.
func DefaultIdentityRules() IdentityRules { return NewIdentityRules(defaultDenied...) }

// Verify reports whether a and b may be paired. When they may not, it returns
// the reason and a sentence naming the contracts, for logs and error messages.
func (r IdentityRules) Verify(a, b domain.Market) (UnverifiedReason, string) {
	for _, m := range [...]domain.Market{a, b} {
		if why, ok := r.denied[instrumentKey{m.ExchangeID, m.NativeID}]; ok {
			return ReasonDenied, fmt.Sprintf("%s %s is on the deny list: %s", m.ExchangeID, m.NativeID, why)
		}
	}
	for _, m := range [...]domain.Market{a, b} {
		if !m.AssetClass.Known() {
			return ReasonUnknownClass, fmt.Sprintf("%s %s reports no asset class", m.ExchangeID, nativeOrSymbol(m))
		}
	}
	if a.AssetClass != b.AssetClass {
		return ReasonClassMismatch, fmt.Sprintf("%s %s is %s but %s %s is %s: different assets that share a ticker",
			a.ExchangeID, nativeOrSymbol(a), a.AssetClass, b.ExchangeID, nativeOrSymbol(b), b.AssetClass)
	}
	return PairVerified, ""
}

// nativeOrSymbol names a contract by the venue's own id, or by the symbol for a
// market stored before the id was kept.
func nativeOrSymbol(m domain.Market) string {
	if m.NativeID != "" {
		return m.NativeID
	}
	return m.Symbol
}

// identityLogEvery is how often a calculator reports its unverified pairs. The
// set barely changes between recomputes, which run every couple of seconds
// while the data moves.
const identityLogEvery = time.Minute

// pairGate applies IdentityRules to the candidate pairs of one recompute and
// counts the ones it rejects.
type pairGate struct {
	rules    IdentityRules
	rejected map[UnverifiedReason]int
	example  map[UnverifiedReason]string
}

func newPairGate(rules IdentityRules) *pairGate {
	return &pairGate{
		rules:    rules,
		rejected: make(map[UnverifiedReason]int),
		example:  make(map[UnverifiedReason]string),
	}
}

// allow reports whether the pair of venues may produce an opportunity for
// symbol, and counts it when not.
func (g *pairGate) allow(symbol, exA, exB string, dataA, dataB *exchangeData) bool {
	mA, okA := dataA.markets[symbol]
	mB, okB := dataB.markets[symbol]
	var (
		reason UnverifiedReason
		detail string
	)
	switch {
	case !okA || !okB:
		reason = ReasonNoMarket
		detail = fmt.Sprintf("%s or %s has no market metadata", exA, exB)
	default:
		reason, detail = g.rules.Verify(mA, mB)
	}
	if reason == PairVerified {
		return true
	}
	g.rejected[reason]++
	if _, seen := g.example[reason]; !seen {
		g.example[reason] = fmt.Sprintf("%s: %s", symbol, detail)
	}
	return false
}

// report logs what the gate rejected, one line per reason, at Warn so that a
// pair that disappears is visible. kind names the calculator.
func (g *pairGate) report(logger *slog.Logger, kind string) {
	reasons := make([]string, 0, len(g.rejected))
	for r := range g.rejected {
		reasons = append(reasons, string(r))
	}
	sort.Strings(reasons)
	for _, r := range reasons {
		logger.Warn("dropped pairs without a verified instrument",
			"calculator", kind,
			"reason", r,
			"pairs", g.rejected[UnverifiedReason(r)],
			"example", g.example[UnverifiedReason(r)],
		)
	}
}

// identityReporter limits how often a calculator logs its rejections.
type identityReporter struct {
	mu   sync.Mutex
	last time.Time
}

// report logs the gate's rejections unless it already did within
// identityLogEvery of now.
func (p *identityReporter) report(g *pairGate, logger *slog.Logger, kind string, now time.Time) {
	if len(g.rejected) == 0 {
		return
	}
	p.mu.Lock()
	due := p.last.IsZero() || now.Sub(p.last) >= identityLogEvery
	if due {
		p.last = now
	}
	p.mu.Unlock()
	if due {
		g.report(logger, kind)
	}
}
