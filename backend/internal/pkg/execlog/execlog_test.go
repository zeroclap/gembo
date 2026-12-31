package execlog

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/shopspring/decimal"
)

var update = flag.Bool("update", false, "rewrite testdata/records.golden.jsonl; only with a new SchemaVersion")

func num(v string) decimal.Decimal { return decimal.RequireFromString(v) }

func some(v string) decimal.NullDecimal { return decimal.NewNullDecimal(num(v)) }

var testAt = time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)

// samples is a record of each kind with every field set.
func samples() []Record {
	at := testAt
	envelope := func(k Kind) Record {
		return Record{
			V: SchemaVersion, At: at, Kind: k, Side: SideExit, DealID: "deal", PositionID: "position",
			OrderID: "order", Chunk: 2, Symbol: "BTC/USDT:USDT", LongExchange: "bybit", ShortExchange: "okx",
			Venue: "bybit", ClientOrderID: "client", Mode: "live",
		}
	}
	condition := Condition{Rule: 1, Condition: 1, Figure: "spread", Op: "<", Limit: num("0.5"), Value: some("0.4"),
		Unknown: "quotes_old", Met: true}
	leg := Leg{Bid: some("100"), Ask: some("101"), QuoteAt: &at, FundingRate: some("0.0001"), FundingIntervalHours: 8,
		FundingAt: &at, NextFundingAt: &at, BookIn: some("101.1"), BookOut: some("99.9"), BookAt: &at}

	rule := envelope(KindRule)
	rule.Rule = &Rule{Rule: 1, Condition: 1, Text: "spread < 0.5", Met: true, Value: some("0.4"), Best: some("0.3"),
		MetForMs: 1500, Flips: 3}
	chunk := envelope(KindChunk)
	chunk.Decided = &Chunk{Send: true, Reason: "books_unavailable", BaseQty: num("0.1"),
		Conditions: []Condition{condition}, Long: leg, Short: leg}
	order := envelope(KindOrder)
	order.Order = &Order{Stage: StageDone, Outcome: OutcomeFilled, Leg: "long", Side: "sell", ReduceOnly: true,
		Contracts: num("1"), BaseQty: num("0.1"), FilledBase: num("0.1"), Price: some("99.8"),
		Expected: some("99.9"), Quoted: some("100"), Fee: some("0.01"), DecidedAt: &at, SentAt: &at, DoneAt: &at}
	hold := envelope(KindHold)
	hold.Hold = &Hold{Held: true, Reason: "feed_stale", Detail: "the position feed is stale", HeldForMs: 5}
	end := envelope(KindEnd)
	end.End = &End{Reason: "complete", Total: num("1"), Filled: num("1"), Chunks: 10, LastedMs: 9000, WaitedMs: 8000,
		RuleIndex: 1, SpreadGot: some("0.2"), SpreadAtArm: some("1.2"), FundingAtArm: some("12"),
		FundingAtEnd: some("-1"), FundingAtOpen: some("11")}
	summary := envelope(KindSummary)
	summary.Waiting = &Summary{ForMs: 60000, Filled: num("0.5"), Total: num("1"), Held: "guard",
		Conditions: []Condition{condition}, Best: []decimal.NullDecimal{some("0.3")}}
	closing := envelope(KindMarginClose)
	closing.MarginClose = &MarginClose{Leg: "long", Send: true, Reason: "venue_unreadable", DistancePct: some("7.5"),
		LevelPct: num("8"), MarkPrice: some("43000"), Quote: some("43010"), LiquidationPrice: some("40000"), ReadAt: &at}
	return []Record{rule, chunk, order, hold, end, summary, closing}
}

// The names and shapes of the fields are a contract: a later job reads them.
func TestSchemaIsPinned(t *testing.T) {
	var got bytes.Buffer
	for _, r := range samples() {
		line, err := json.Marshal(r)
		if err != nil {
			t.Fatal(err)
		}
		got.Write(line)
		got.WriteByte('\n')
	}
	path := filepath.Join("testdata", "records.golden.jsonl")
	if *update {
		if err := os.WriteFile(path, got.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Errorf("the execution log's records changed. A field added, removed or renamed, or a new meaning, "+
			"takes a new SchemaVersion; then run with -update.\ngot:\n%s\nwant:\n%s", got.Bytes(), want)
	}
}

// A field that no sample sets would be in no golden line, or look like the zero
// that a removed one leaves.
func TestEverySampleSetsEveryField(t *testing.T) {
	seen := map[reflect.Type]map[string]bool{}
	var walk func(v reflect.Value)
	walk = func(v reflect.Value) {
		switch v.Kind() {
		case reflect.Pointer:
			if !v.IsNil() {
				walk(v.Elem())
			}
		case reflect.Slice:
			for i := range v.Len() {
				walk(v.Index(i))
			}
		case reflect.Struct:
			if v.Type().PkgPath() != reflect.TypeOf(Record{}).PkgPath() {
				return
			}
			if seen[v.Type()] == nil {
				seen[v.Type()] = map[string]bool{}
			}
			for i := range v.NumField() {
				if !v.Field(i).IsZero() {
					seen[v.Type()][v.Type().Field(i).Name] = true
				}
				walk(v.Field(i))
			}
		}
	}
	for _, r := range samples() {
		walk(reflect.ValueOf(r))
	}
	for typ, fields := range seen {
		for i := range typ.NumField() {
			if name := typ.Field(i).Name; !fields[name] {
				t.Errorf("no sample sets %s.%s", typ.Name(), name)
			}
		}
	}
	if len(seen) != 10 {
		t.Errorf("%d record types walked, want 10", len(seen))
	}
}

func TestLogKeepsADayPerFileAndRemovesOldOnes(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 1, 1, 23, 59, 0, 0, time.UTC)
	old := filepath.Join(dir, "executions-2024-01-01.jsonl")
	other := filepath.Join(dir, "notes.txt")
	for _, f := range []string{old, other} {
		if err := os.WriteFile(f, nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	l, err := New(slog.New(slog.NewJSONHandler(&out, nil)), WithDir(dir, 30*24*time.Hour), WithClock(func() time.Time { return now }))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Errorf("an old file is still there: %v", err)
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("a file that is not the log's was removed: %v", err)
	}

	// Time is in UTC whatever it is handed in.
	l.Write(Record{Kind: KindHold, OrderID: "a", Hold: &Hold{Held: true}})
	now = now.Add(2 * time.Minute)
	l.Write(Record{Kind: KindHold, OrderID: "b", At: now.In(time.FixedZone("x", 3600)), Hold: &Hold{}})

	records, err := Read(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(records) != 2 || records[0].OrderID != "a" || records[1].OrderID != "b" || records[0].V != SchemaVersion {
		t.Fatalf("records = %+v", records)
	}
	if records[1].At.Location() != time.UTC {
		t.Errorf("time kept as %v", records[1].At.Location())
	}
	for _, day := range []string{"2026-01-01", "2026-01-02"} {
		if _, err := os.Stat(filepath.Join(dir, "executions-"+day+".jsonl")); err != nil {
			t.Errorf("no file of %s: %v", day, err)
		}
	}
	if got := strings.Count(out.String(), `"msg":"execution record"`); got != 2 {
		t.Errorf("%d records in the process log, want 2:\n%s", got, out.String())
	}
	if !strings.Contains(out.String(), `"record":{"v":2`) {
		t.Errorf("the record is not a JSON object in the process log:\n%s", out.String())
	}
}

func TestAnUnwritableLogDoesNotFailTheCaller(t *testing.T) {
	dir := t.TempDir()
	l, err := New(slog.New(slog.NewTextHandler(io.Discard, nil)), WithDir(dir, 0))
	if err != nil {
		t.Fatal(err)
	}
	if err := l.file.Close(); err != nil {
		t.Fatal(err)
	}
	l.Write(Record{Kind: KindHold, Hold: &Hold{}})
	var none *Log
	none.Write(Record{Kind: KindHold})
}

func TestReadRefusesAnotherVersion(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "executions-2026-01-01.jsonl"), []byte("{\"v\":3}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := Read(dir); err == nil {
		t.Error("a record of a later version was read")
	}
}

// A log is kept a year, over releases: what an earlier one wrote is still read.
func TestReadTakesAnEarlierVersion(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "executions-2026-01-01.jsonl")
	if err := os.WriteFile(path, []byte("{\"v\":1,\"kind\":\"hold\"}\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	records, err := Read(dir)
	if err != nil || len(records) != 1 || records[0].Kind != KindHold {
		t.Fatalf("Read = %+v, %v", records, err)
	}
}
