package redis

// The opportunities of a strategy are read by symbol (issue #232) and by pages
// (issue #231) without reading the rows of the rest. These run against a real
// Redis, and skip where there is none, as the other tests of this package do.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	goredis "github.com/redis/go-redis/v9"
	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
	"github.com/zeroclap/gembo/internal/store"
	"github.com/zeroclap/gembo/internal/store/storetest"
	"github.com/zeroclap/gembo/pkg/rediskey"
)

// fundingRow is a funding opportunity of about the size of a live one, 2 KB.
func fundingRow(symbol, exA, exB string) domain.Arbitrage {
	now := time.Now().UTC()
	d := decimal.RequireFromString
	quote := domain.QuoteTimes{SourceTime: now, ReceivedAt: now}
	leg := func(ex string) domain.ArbitrageLeg {
		return domain.ArbitrageLeg{
			ExchangeID: ex, FundingRate: d("0.00005"), IntervalHours: 8, Rate8h: d("0.00005"), NextFundingAt: now.Add(3 * time.Hour),
			Bid: d("61000.1"), Ask: d("61000.5"), MarkPrice: d("61000.3"), TakerFeePct: d("0.055"), Quote: quote, FundingFetchedAt: now,
			Price: d("61000.3"), ContractSize: d("0.001"),
		}
	}
	a := domain.Arbitrage{
		Type: domain.ArbitrageTypeFunding, Symbol: symbol, ExchangeA: exA, ExchangeB: exB, UpdatedAt: now,
		Funding: &domain.FundingArbitrage{
			Long: leg(exA), Short: leg(exB),
			NetRate8h: d("0.0001"), APR: d("10.95"), OpenSpread: d("0.0311"),
			Fees:        domain.ArbitrageFees{OpenFeesPct: d("0.105"), CloseFeesPct: d("0.105"), RoundTripFeesPct: d("0.21"), NetAPRAfterFees: d("10.74")},
			NextPayment: domain.NextPaymentInfo{ExchangeID: "both", Side: domain.PositionSideLong, Rate: d("0.0001"), PaymentPct: d("0.0001"), At: now.Add(3 * time.Hour), TimeUntilSecs: 10800},
			History: &domain.FundingPaid{
				PaidAPR24h: decimal.NewNullDecimal(d("12.5")), PaidAPR7d: decimal.NewNullDecimal(d("2.19")),
				Window24h: domain.FundingWindow{Complete: true, Missing: []domain.FundingMissing{}},
				Window7d:  domain.FundingWindow{Complete: true, Missing: []domain.FundingMissing{}},
			},
		},
	}
	if err := a.Identify(); err != nil {
		panic(err)
	}
	return a
}

func spreadRow(symbol, exA, exB string) domain.Arbitrage {
	now := time.Now().UTC()
	d := decimal.RequireFromString
	quote := domain.QuoteTimes{SourceTime: now, ReceivedAt: now}
	a := domain.Arbitrage{
		Type: domain.ArbitrageTypeSpread, Symbol: symbol, ExchangeA: exA, ExchangeB: exB, UpdatedAt: now,
		Spread: &domain.SpreadArbitrage{
			BuyExchangeID: exA, SellExchangeID: exB, BuyAsk: d("61000.5"), SellBid: d("61190"), BuyQuote: quote, SellQuote: quote,
			SpreadPct: d("0.31"), NetSpreadPct: d("0.1"),
			Fees: domain.SpreadArbitrageFees{BuyTakerFeePct: d("0.055"), SellTakerFeePct: d("0.05"), OpenFeesPct: d("0.105"), CloseFeesPct: d("0.105"), RoundTripFeesPct: d("0.21")},
		},
	}
	if err := a.Identify(); err != nil {
		panic(err)
	}
	return a
}

// commandLog records what a client sends to Redis.
type commandLog struct {
	mu   sync.Mutex
	cmds []goredis.Cmder
}

func (l *commandLog) DialHook(next goredis.DialHook) goredis.DialHook { return next }

func (l *commandLog) ProcessHook(next goredis.ProcessHook) goredis.ProcessHook {
	return func(ctx context.Context, cmd goredis.Cmder) error {
		l.record(cmd)
		return next(ctx, cmd)
	}
}

func (l *commandLog) ProcessPipelineHook(next goredis.ProcessPipelineHook) goredis.ProcessPipelineHook {
	return func(ctx context.Context, cmds []goredis.Cmder) error {
		for _, c := range cmds {
			l.record(c)
		}
		return next(ctx, cmds)
	}
}

func (l *commandLog) record(c goredis.Cmder) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cmds = append(l.cmds, c)
}

// reset forgets what was sent so far.
func (l *commandLog) reset() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.cmds = nil
}

// keysRead are the keys of every command that reads a value, sorted.
func (l *commandLog) keysRead() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var keys []string
	for _, c := range l.cmds {
		if name := strings.ToLower(c.Name()); name == "get" || name == "mget" {
			for _, a := range c.Args()[1:] {
				keys = append(keys, fmt.Sprint(a))
			}
		}
	}
	slices.Sort(keys)
	return keys
}

func rowMember(a domain.Arbitrage) string {
	return store.ArbitrageMember(a.Type, a.Symbol, a.ExchangeA, a.ExchangeB)
}

func rowKey(a domain.Arbitrage) string {
	return rediskey.ArbitragePair(string(a.Type), a.Symbol, a.ExchangeA, a.ExchangeB)
}

func memberOf(rows []domain.Arbitrage) []string {
	out := make([]string, len(rows))
	for i, a := range rows {
		out[i] = rowMember(a)
	}
	return out
}

// seedPairs stores a funding and a spread row for each pair of venues of each
// symbol, and returns the funding rows.
func seedPairs(t testing.TB, s *Store, symbols []string, venues []string) (funding []domain.Arbitrage) {
	t.Helper()
	for _, symbol := range symbols {
		for x := range venues {
			for y := x + 1; y < len(venues); y++ {
				for _, a := range []domain.Arbitrage{fundingRow(symbol, venues[x], venues[y]), spreadRow(symbol, venues[x], venues[y])} {
					if err := s.SetArbitrage(context.Background(), a); err != nil {
						t.Fatal(err)
					}
					if a.Type == domain.ArbitrageTypeFunding {
						funding = append(funding, a)
					}
				}
			}
		}
	}
	return funding
}

// The position of a row in a read by pages is the member that the store keeps
// its pair under, whichever way round the opportunity names its exchanges, and
// the fakes that answer a query in memory use the same one.
func TestAnArbitrageMemberIsWhatTheStoreKeeps(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx := context.Background()

	inOrder := fundingRow("BTC/USDT:USDT", "bybit", "okx")
	reversed := spreadRow("ETH/USDT:USDT", "okx", "bybit") // named the other way round
	for _, a := range []domain.Arbitrage{inOrder, reversed} {
		if err := s.SetArbitrage(ctx, a); err != nil {
			t.Fatal(err)
		}
	}
	got, err := rc.SMembers(ctx, rediskey.ArbitragePairs()).Result()
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(got)
	want := []string{"BTC/USDT:USDT|funding|bybit|okx", "ETH/USDT:USDT|spread|bybit|okx"}
	if !slices.Equal(got, want) {
		t.Fatalf("the set holds %v, want %v", got, want)
	}
	if m := rowMember(reversed); m != want[1] {
		t.Errorf("ArbitrageMember(%s, okx, bybit) = %q, want %q", reversed.Symbol, m, want[1])
	}
}

// A read of one symbol reads that symbol's rows and no other (issue #232): the
// keys it asks for are those of its pairs, of the strategy it was asked for.
func TestAReadOfOneSymbolReadsOnlyItsKeys(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx := context.Background()
	venues := []string{"binance", "bybit", "gate", "okx"}
	funding := seedPairs(t, s, []string{"BTC/USDT:USDT", "ETH/USDT:USDT", "WBTC/USDT:USDT", "BTC/USDC:USDC"}, venues)

	log := &commandLog{}
	rc.AddHook(log)
	for _, arbType := range []domain.ArbitrageType{domain.ArbitrageTypeFunding, domain.ArbitrageTypeSpread} {
		log.reset()
		page, err := s.ListArbitrage(ctx, store.ArbitrageQuery{Type: arbType, Symbol: "BTC/USDT:USDT"})
		if err != nil {
			t.Fatalf("%s: %v", arbType, err)
		}
		if page.Next != "" || len(page.Rows) != 6 {
			t.Fatalf("%s: %d rows and next %q, want the 6 pairs of 4 venues and no next", arbType, len(page.Rows), page.Next)
		}
		var wantKeys []string
		for _, a := range funding {
			if a.Symbol == "BTC/USDT:USDT" {
				wantKeys = append(wantKeys, rediskey.ArbitragePair(string(arbType), a.Symbol, a.ExchangeA, a.ExchangeB))
			}
		}
		slices.Sort(wantKeys)
		if got := log.keysRead(); !slices.Equal(got, wantKeys) {
			t.Errorf("%s: read the keys\n  %v\nwant\n  %v", arbType, got, wantKeys)
		}
		for _, a := range page.Rows {
			if a.Type != arbType || a.Symbol != "BTC/USDT:USDT" {
				t.Errorf("%s: got %s %s", arbType, a.Type, a.Symbol)
			}
		}
	}

	// Another symbol that starts with the same letters is not it, and a symbol
	// that is not stored reads nothing.
	log.reset()
	for symbol, want := range map[string]int{"BTC/USDC:USDC": 6, "BTC": 0, "DOGE/USDT:USDT": 0} {
		page, err := s.ListArbitrage(ctx, store.ArbitrageQuery{Type: domain.ArbitrageTypeFunding, Symbol: symbol})
		if err != nil || len(page.Rows) != want {
			t.Errorf("%s: %d rows, %v, want %d", symbol, len(page.Rows), err, want)
		}
	}
}

// The pages of a read are every row of the strategy, each once, in the order of
// the pairs, and a page holds no more than its limit.
func TestAReadByPagesReturnsEveryRowOnce(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx := context.Background()
	symbols := []string{"BTC/USDT:USDT", "ETH/USDT:USDT", "SOL/USDT:USDT", "1000PEPE/USDT:USDT", "BTC/USDC:USDC"}
	funding := seedPairs(t, s, symbols, []string{"binance", "bybit", "gate", "okx"})

	for _, limit := range []int{1, 4, 7, len(funding) - 1, len(funding), len(funding) + 1} {
		var got []string
		q := store.ArbitrageQuery{Type: domain.ArbitrageTypeFunding, Limit: limit}
		pages := 0
		for {
			page, err := s.ListArbitrage(ctx, q)
			if err != nil {
				t.Fatalf("limit %d: %v", limit, err)
			}
			pages++
			if len(page.Rows) > limit {
				t.Fatalf("limit %d: a page of %d rows", limit, len(page.Rows))
			}
			got = append(got, memberOf(page.Rows)...)
			if page.Next == "" {
				break
			}
			if pages > len(funding)+1 {
				t.Fatalf("limit %d: no last page after %d", limit, pages)
			}
			q.After = page.Next
		}
		want := memberOf(funding)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Errorf("limit %d: the rows read are\n  %v\nwant\n  %v", limit, got, want)
		}
		if wantPages := (len(funding) + limit - 1) / limit; pages != wantPages {
			t.Errorf("limit %d: %d pages, want %d", limit, pages, wantPages)
		}
	}

	// Without a limit it is every row at once, in the same order.
	page, err := s.ListArbitrage(ctx, store.ArbitrageQuery{Type: domain.ArbitrageTypeFunding})
	if err != nil || page.Next != "" || len(page.Rows) != len(funding) {
		t.Fatalf("every row: %d rows, next %q, %v, want %d and no next", len(page.Rows), page.Next, err, len(funding))
	}
}

// What the pages of an in-memory store hold is what Redis's do, so that a test
// that uses a fake reads what the API would.
func TestTheFakeAnswersAQueryAsRedisDoes(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx := context.Background()
	symbols := []string{"BTC/USDT:USDT", "ETH/USDT:USDT", "SOL/USDT:USDT"}
	funding := seedPairs(t, s, symbols, []string{"bybit", "gate", "okx"})
	var all []domain.Arbitrage
	for _, a := range funding {
		all = append(all, a, spreadRow(a.Symbol, a.ExchangeB, a.ExchangeA)) // the spread names its exchanges the other way round
	}

	after := store.ArbitrageMember(domain.ArbitrageTypeFunding, "ETH/USDT:USDT", "bybit", "gate")
	for name, q := range map[string]store.ArbitrageQuery{
		"every funding row":    {Type: domain.ArbitrageTypeFunding},
		"every spread row":     {Type: domain.ArbitrageTypeSpread},
		"a symbol":             {Type: domain.ArbitrageTypeFunding, Symbol: "ETH/USDT:USDT"},
		"a page":               {Type: domain.ArbitrageTypeSpread, Limit: 4},
		"a page after a row":   {Type: domain.ArbitrageTypeFunding, Limit: 3, After: after},
		"a symbol's page":      {Type: domain.ArbitrageTypeFunding, Symbol: "SOL/USDT:USDT", Limit: 2},
		"after the last":       {Type: domain.ArbitrageTypeFunding, After: "~"},
		"no strategy":          {},
		"a symbol not stored":  {Type: domain.ArbitrageTypeFunding, Symbol: "XRP/USDT:USDT"},
		"a limit over the end": {Type: domain.ArbitrageTypeFunding, Limit: 100},
	} {
		t.Run(name, func(t *testing.T) {
			want, err := s.ListArbitrage(ctx, q)
			if err != nil {
				t.Fatal(err)
			}
			got := storetest.SelectArbitrage(all, q)
			if got.Next != want.Next || !slices.Equal(memberOf(got.Rows), memberOf(want.Rows)) {
				t.Errorf("the fake read %v, next %q; Redis read %v, next %q", memberOf(got.Rows), got.Next, memberOf(want.Rows), want.Next)
			}
		})
	}
}

// A row that is stored through the whole read is on one page, and only one,
// whatever is stored or removed while the pages are read: a cursor is a pair, not
// a place in a list that moves.
func TestAReadByPagesIsNotMovedByWhatChangesWhileItRuns(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx := context.Background()
	venues := []string{"bybit", "okx"}
	symbols := []string{"B/USDT:USDT", "D/USDT:USDT", "F/USDT:USDT", "H/USDT:USDT", "J/USDT:USDT", "L/USDT:USDT"}
	seedPairs(t, s, symbols, venues)
	fundingOf := func(symbol string) string {
		return store.ArbitrageMember(domain.ArbitrageTypeFunding, symbol, "bybit", "okx")
	}

	q := store.ArbitrageQuery{Type: domain.ArbitrageTypeFunding, Limit: 2}
	first, err := s.ListArbitrage(ctx, q)
	if err != nil || len(first.Rows) != 2 || first.Next != fundingOf("D/USDT:USDT") {
		t.Fatalf("first page = %v, next %q, %v", memberOf(first.Rows), first.Next, err)
	}

	// Between the pages: one that was read goes, one that was not goes, one is
	// stored before the cursor and one after it.
	for _, gone := range []string{"B/USDT:USDT", "H/USDT:USDT"} {
		if err := s.RemoveArbitrage(ctx, domain.ArbitrageTypeFunding, gone, "bybit", "okx"); err != nil {
			t.Fatal(err)
		}
	}
	for _, added := range []string{"A/USDT:USDT", "G/USDT:USDT"} {
		if err := s.SetArbitrage(ctx, fundingRow(added, "bybit", "okx")); err != nil {
			t.Fatal(err)
		}
	}

	rest := []string{}
	q.After = first.Next
	for {
		page, err := s.ListArbitrage(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		rest = append(rest, memberOf(page.Rows)...)
		if page.Next == "" {
			break
		}
		q.After = page.Next
	}
	want := []string{fundingOf("F/USDT:USDT"), fundingOf("G/USDT:USDT"), fundingOf("J/USDT:USDT"), fundingOf("L/USDT:USDT")}
	if !slices.Equal(rest, want) {
		t.Errorf("the pages after the first hold %v, want %v: the rows stored throughout once each, the one stored after the cursor, and not the removed or the one stored before it", rest, want)
	}
}

// A row that expired between the list of pairs and its read has no row, and
// does not stop the pages: Next is where the page ended, not the last row.
func TestAPageWithAnExpiredRowIsShorterAndGoesOn(t *testing.T) {
	rc := testRedis(t)
	s := New(rc)
	ctx := context.Background()
	funding := seedPairs(t, s, []string{"A/USDT:USDT", "B/USDT:USDT", "C/USDT:USDT"}, []string{"bybit", "okx"})
	// The row of B expires; its pair is still in the set.
	if err := rc.Del(ctx, rowKey(funding[1])).Err(); err != nil {
		t.Fatal(err)
	}

	first, err := s.ListArbitrage(ctx, store.ArbitrageQuery{Type: domain.ArbitrageTypeFunding, Limit: 2})
	if err != nil {
		t.Fatal(err)
	}
	if got, want := memberOf(first.Rows), memberOf(funding[:1]); !slices.Equal(got, want) {
		t.Errorf("first page = %v, want %v: the expired row is left out", got, want)
	}
	if first.Next != rowMember(funding[1]) {
		t.Errorf("next = %q, want %q: the page ended at the expired pair", first.Next, rowMember(funding[1]))
	}
	second, err := s.ListArbitrage(ctx, store.ArbitrageQuery{Type: domain.ArbitrageTypeFunding, Limit: 2, After: first.Next})
	if err != nil || !slices.Equal(memberOf(second.Rows), memberOf(funding[2:])) || second.Next != "" {
		t.Errorf("second page = %v, next %q, %v, want the last row and no next", memberOf(second.Rows), second.Next, err)
	}
	if ok, err := rc.SIsMember(ctx, rediskey.ArbitragePairs(), rowMember(funding[1])).Result(); err != nil || ok {
		t.Errorf("the expired pair is still in the set (%v, %v)", ok, err)
	}
}

// An empty store reads nothing, and a list of rows is a list, not null.
func TestAReadOfAnEmptyStoreIsEmpty(t *testing.T) {
	s := New(testRedis(t))
	page, err := s.ListArbitrage(context.Background(), store.ArbitrageQuery{Type: domain.ArbitrageTypeFunding, Limit: 5})
	if err != nil || len(page.Rows) != 0 || page.Next != "" {
		t.Fatalf("page = %+v, %v, want nothing", page, err)
	}
}
