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
// verified only when both contracts are ordinary trading ones (issue #50), are
// known, are not on the deny list, and report the same asset class. Anything
// else is unverified and produces no opportunity: the rule fails safe, so a
// contract whose venue reports no state or class (one HTX listed lately) is not
// paired until the field that states it is mapped.
//
// A contract is ordinary when its venue lists it as trading and does not mark it
// pre-market. A pre-market contract is live on its venue (OKX state "live", Gate
// status "trading", Binance TRADING), but it has no spot or index price behind
// it and the same ticker can be a different instrument on each venue, so it is
// excluded outright until a pre-market pair can be verified. There is no
// allowlist: adding one is a decision for the owner (issue #50).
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
	// ReasonNotTrading means a venue does not list a contract as trading: it is
	// settling, delivering, delisting, suspended or not yet open.
	ReasonNotTrading UnverifiedReason = "not_trading"
	// ReasonPreMarket means a venue marks a contract as pre-market or pre-launch.
	ReasonPreMarket UnverifiedReason = "pre_market"
	// ReasonUnknownStatus means a venue did not report whether a contract trades,
	// or reported a state Gembo does not know.
	ReasonUnknownStatus UnverifiedReason = "unknown_trading_status"
)

// isContractState reports whether the reason is about one contract's state, so
// that it belongs to a venue, rather than about the pair.
func (r UnverifiedReason) isContractState() bool {
	return r == ReasonNotTrading || r == ReasonPreMarket || r == ReasonUnknownStatus
}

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

// defaultDenied are contracts found, on 2026-12-01 or the day an entry names, to
// be priced in a way that is not comparable with another venue's contract of the
// same symbol and class.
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
		ExchangeID: "aster", NativeID: "AIUSDT",
		Reason: "book mid 0.0294 against 0.01075 on OKX's AI-USDT-SWAP (2.7x), the same class on both; OKX's index (0.01067) and " +
			"Binance's, for its AIUSDT that is now settling (0.0098), agree with each other and not with Aster's (0.0287). " +
			"Checked on 2026-12-18 with live books (issue #243): of 540 Aster USDT contracts that trade on Binance, Bybit or OKX, 535 were " +
			"within 5% of every counterpart; ON, BB and QNT differ from OKX's stocks of those names (another class) and OPENAI from OKX's, " +
			"which is denied below",
	},
	{
		ExchangeID: "htx", NativeID: "H100-USDT",
		Reason: "its index held at 2.87 while OKX's H100 index closed between 2.41 and 3.04 on the same days, up to 19% away " +
			"(daily closes 2026-12-08 to 27, issue #244): not the same index. Also taken as pre-market while HTX holds its " +
			"funding rate fixed",
	},
	{
		ExchangeID: "okx", NativeID: "OPENAI-USDT-SWAP",
		Reason: "priced at a tenth of Binance and Gate (OKX's own index converts their prices by 0.1); also pre-market, which is excluded on its own (#50)",
	},
}

// DefaultIdentityRules are the rules the workers and the API use.
func DefaultIdentityRules() IdentityRules { return NewIdentityRules(defaultDenied...) }

// Tradable reports whether one contract is an ordinary trading one. When it is
// not, it returns the reason and a sentence naming the contract.
func (r IdentityRules) Tradable(m domain.Market) (UnverifiedReason, string) {
	if m.TradingStatus == domain.TradingStatusTrading {
		// Most contracts, on every recompute of their symbol: no sentence to make.
		return PairVerified, ""
	}
	name := fmt.Sprintf("%s %s", m.ExchangeID, nativeOrSymbol(m))
	venueStatus := ""
	if m.NativeStatus != "" {
		venueStatus = fmt.Sprintf(" (venue status %s)", m.NativeStatus)
	}
	switch m.TradingStatus {
	case domain.TradingStatusPreMarket:
		return ReasonPreMarket, fmt.Sprintf("%s is a pre-market contract%s: kept out of opportunities until a pre-market pair can be verified", name, venueStatus)
	case domain.TradingStatusNotTrading:
		return ReasonNotTrading, fmt.Sprintf("%s is not trading%s", name, venueStatus)
	default:
		return ReasonUnknownStatus, fmt.Sprintf("%s reports no trading status%s", name, venueStatus)
	}
}

// Verify reports whether a and b may be paired. When they may not, it returns
// the reason and a sentence naming the contracts, for logs and error messages.
// A contract that is not an ordinary trading one is reported before the identity
// checks, so a pre-market contract is never paired, whatever its class.
func (r IdentityRules) Verify(a, b domain.Market) (UnverifiedReason, string) {
	for _, m := range [...]domain.Market{a, b} {
		if reason, detail := r.Tradable(m); reason != PairVerified {
			return reason, detail
		}
	}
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
	// legs counts, per exchange and reason, the pairs lost to a contract's own
	// state (not trading, pre-market, unknown), which belongs to one venue.
	legs map[legKey]*legDrops
}

// legKey is one venue's reason for dropping contracts.
type legKey struct {
	exchangeID string
	reason     UnverifiedReason
}

// legDrops is what one venue's contracts cost a recompute for one reason.
type legDrops struct {
	pairs   int
	symbols map[string]struct{}
	example string
}

func newPairGate(rules IdentityRules) *pairGate {
	return &pairGate{
		rules:    rules,
		rejected: make(map[UnverifiedReason]int),
		example:  make(map[UnverifiedReason]string),
		legs:     make(map[legKey]*legDrops),
	}
}

// verifyPair says whether the pair of venues may produce an opportunity for
// symbol. A contract with no market metadata is unknown, and so not verified. The
// markets are returned for the caller that counts what it rejects.
func verifyPair(rules IdentityRules, symbol, exA, exB string, dataA, dataB *exchangeData) (reason UnverifiedReason, detail string, mA, mB domain.Market) {
	mA, okA := dataA.markets[symbol]
	mB, okB := dataB.markets[symbol]
	if !okA || !okB {
		return ReasonNoMarket, fmt.Sprintf("%s or %s has no market metadata", exA, exB), mA, mB
	}
	reason, detail = rules.Verify(mA, mB)
	return reason, detail, mA, mB
}

// allow reports whether the pair of venues may produce an opportunity for
// symbol, and counts it when not.
func (g *pairGate) allow(symbol, exA, exB string, dataA, dataB *exchangeData) bool {
	reason, detail, mA, mB := verifyPair(g.rules, symbol, exA, exB, dataA, dataB)
	if reason == PairVerified {
		return true
	}
	if reason.isContractState() {
		// Say which venue's contract is at fault: the pair of a pre-market
		// contract and an ordinary one is lost to the pre-market venue.
		for _, leg := range [...]struct {
			exchangeID string
			market     domain.Market
		}{{exA, mA}, {exB, mB}} {
			if r, d := g.rules.Tradable(leg.market); r != PairVerified {
				g.dropLeg(leg.exchangeID, r, symbol, d)
			}
		}
	}
	g.rejected[reason]++
	if _, seen := g.example[reason]; !seen {
		g.example[reason] = fmt.Sprintf("%s: %s", symbol, detail)
	}
	return false
}

// Pass is what a run of Compute over many symbols leaves out for want of a
// verified instrument, counted so that the run reports it once. Compute given no
// Pass leaves out the same pairs and counts nothing, which is what a recompute of
// one symbol does: it would count the same pair again each time it ran.
type Pass struct{ gate *pairGate }

// allowPair decides a pair, counting a rejection when there is a pass.
func allowPair(rules IdentityRules, pass *Pass, symbol, exA, exB string, dataA, dataB *exchangeData) bool {
	if pass != nil {
		return pass.gate.allow(symbol, exA, exB, dataA, dataB)
	}
	reason, _, _, _ := verifyPair(rules, symbol, exA, exB, dataA, dataB)
	return reason == PairVerified
}

// dropLeg counts one pair lost to a contract's state on one venue.
func (g *pairGate) dropLeg(exchangeID string, reason UnverifiedReason, symbol, detail string) {
	key := legKey{exchangeID, reason}
	d, ok := g.legs[key]
	if !ok {
		d = &legDrops{symbols: make(map[string]struct{}), example: fmt.Sprintf("%s: %s", symbol, detail)}
		g.legs[key] = d
	}
	d.pairs++
	d.symbols[symbol] = struct{}{}
}

// report logs what the gate rejected at Warn, so that a pair that disappears is
// visible: one line per reason for the pair-level reasons, and one per exchange
// and reason for a contract's state. kind names the calculator.
func (g *pairGate) report(logger *slog.Logger, kind string) {
	reasons := make([]string, 0, len(g.rejected))
	for r := range g.rejected {
		if !r.isContractState() {
			reasons = append(reasons, string(r))
		}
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

	keys := make([]legKey, 0, len(g.legs))
	for k := range g.legs {
		keys = append(keys, k)
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].exchangeID != keys[j].exchangeID {
			return keys[i].exchangeID < keys[j].exchangeID
		}
		return keys[i].reason < keys[j].reason
	})
	for _, k := range keys {
		d := g.legs[k]
		logger.Warn("dropped pairs with a contract that is not an ordinary trading one",
			"calculator", kind,
			"exchange", k.exchangeID,
			"reason", string(k.reason),
			"contracts", len(d.symbols),
			"pairs", d.pairs,
			"example", d.example,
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
