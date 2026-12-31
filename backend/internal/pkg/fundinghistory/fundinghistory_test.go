package fundinghistory

import (
	"fmt"
	"testing"
	"time"

	"github.com/shopspring/decimal"

	"github.com/zeroclap/gembo/internal/domain"
)

// now is in the middle of the bucket from 08:00 to 16:00, so that neither a
// funding time nor a bucket boundary is near.
var now = time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)

// pays is a schedule of settlements: from the given hours before at, every so
// many hours, at one rate.
type pays struct {
	from, to float64 // hours before now: from the older, to the newer
	every    int
	rate     string
}

// stored is a contract read at now with the whole window, which made the
// payments of each schedule. Funding times are whole multiples of the interval
// from midnight.
func stored(schedules ...pays) domain.ContractFundingHistory {
	h := domain.ContractFundingHistory{Coverage: domain.FundingCoverage{
		From: now.Add(-7*24*time.Hour - 16*time.Hour), Through: now,
	}}
	for _, p := range schedules {
		step := time.Duration(p.every) * time.Hour
		from, to := now.Add(-hours(p.from)), now.Add(-hours(p.to))
		for t := from.Truncate(step); !t.After(to); t = t.Add(step) {
			if !t.Before(from) {
				h.Settlements = append(h.Settlements, domain.FundingSettlement{
					SettledAt: t, Rate: decimal.RequireFromString(p.rate),
				})
			}
		}
	}
	return h
}

func hours(h float64) time.Duration { return time.Duration(h * float64(time.Hour)) }

// whole is a contract that paid rate every so many hours for the whole stored
// span.
func whole(every int, rate string) domain.ContractFundingHistory {
	return stored(pays{from: 184, to: 0, every: every, rate: rate})
}

// legOn is a leg with its live schedule: the next funding time after now.
func legOn(exchange string, every int, h domain.ContractFundingHistory) Leg {
	step := time.Duration(every) * time.Hour
	return Leg{ExchangeID: exchange, Stored: h, NextFundingAt: now.Truncate(step).Add(step), IntervalHours: every}
}

func text(d decimal.NullDecimal) string {
	if !d.Valid {
		return "null"
	}
	return d.Decimal.Round(6).String()
}

func number(n *int) string {
	if n == nil {
		return "null"
	}
	return fmt.Sprint(*n)
}

func flag(b *bool) string {
	if b == nil {
		return "null"
	}
	return fmt.Sprint(*b)
}

func reasons(w domain.FundingWindow) string {
	if w.Complete != (len(w.Missing) == 0) {
		return "complete and missing disagree"
	}
	out := ""
	for _, m := range w.Missing {
		out += fmt.Sprintf("%s %s %s;", m.Side, m.ExchangeID, m.Reason)
	}
	return out
}

// summary is what a result says, a line for each part.
func summary(p domain.FundingPaid) map[string]string {
	return map[string]string{
		"pct":      text(p.PaidPct24h) + " " + text(p.PaidPct3d) + " " + text(p.PaidPct7d),
		"apr":      text(p.PaidAPR24h) + " " + text(p.PaidAPR3d) + " " + text(p.PaidAPR7d),
		"against":  number(p.AgainstBuckets7d) + "/" + number(p.Buckets7d),
		"changed":  flag(p.IntervalChanged7d),
		"missing":  reasons(p.Window24h) + " | " + reasons(p.Window3d) + " | " + reasons(p.Window7d),
		"as_of":    asOf(p.AsOf.Long) + " " + asOf(p.AsOf.Short),
		"vsPaid11": text(CurrentVsPaid(decimal.NewFromInt(11), p.PaidAPR7d)),
	}
}

func asOf(t *time.Time) string {
	if t == nil {
		return "null"
	}
	return t.Format("01-02T15:04")
}

// The cases measured on issue #161, with made-up rates that show the same.
func TestPaid(t *testing.T) {
	const none = " |  | "
	tests := []struct {
		name        string
		long, short Leg
		want        map[string]string
	}{
		{
			// 3 payments a day of 0.02 % less 0.01 %.
			name: "steady legs",
			long: legOn("bybit", 8, whole(8, "0.0001")), short: legOn("okx", 8, whole(8, "0.0002")),
			want: map[string]string{
				"pct": "0.03 0.09 0.21", "apr": "10.95 10.95 10.95", "against": "0/21", "changed": "false",
				"missing": none, "as_of": "12-10T08:00 12-10T08:00", "vsPaid11": "1.004566",
			},
		},
		{
			// One huge payment two days ago makes a week of nothing.
			name: "a spike",
			long: legOn("bybit", 4, whole(4, "0")),
			short: legOn("binance", 4, stored(
				pays{from: 184, to: 48.1, every: 4, rate: "0"},
				pays{from: 48, to: 48, every: 4, rate: "0.02"},
				pays{from: 44, to: 0, every: 4, rate: "0"},
			)),
			want: map[string]string{
				"pct": "0 2 2", "apr": "0 243.333333 104.285714", "against": "0/21", "changed": "false",
			},
		},
		{
			name: "a pair that paid the wrong way",
			long: legOn("bybit", 4, whole(4, "0.0001")), short: legOn("okx", 4, whole(4, "-0.0004")),
			want: map[string]string{
				"pct": "-0.3 -0.9 -2.1", "apr": "-109.5 -109.5 -109.5", "against": "21/21", "vsPaid11": "-0.100457",
			},
		},
		{
			// 42 settlements against 21: what was paid is added up.
			name: "legs at different intervals",
			long: legOn("bybit", 8, whole(8, "0.0001")), short: legOn("binance", 4, whole(4, "0.0001")),
			want: map[string]string{"pct": "0.03 0.09 0.21", "against": "0/21", "changed": "false"},
		},
		{
			// Every hour of the last day, after every 4 hours.
			name: "an interval changed in the window",
			long: legOn("bybit", 1, stored(
				pays{from: 184, to: 24, every: 4, rate: "0"},
				pays{from: 23, to: 0, every: 1, rate: "0"},
			)),
			short: legOn("okx", 8, whole(8, "0.0001")),
			want:  map[string]string{"pct": "0.03 0.09 0.21", "changed": "true", "missing": none},
		},
		{
			// Binance's funding of a dividend, a second after the regular one.
			name: "a payment a second after another is no interval",
			long: legOn("bybit", 8, whole(8, "0")),
			short: legOn("binance", 8, func() domain.ContractFundingHistory {
				h := whole(8, "0")
				last := h.Settlements[len(h.Settlements)-1]
				h.Settlements = append(h.Settlements, domain.FundingSettlement{
					SettledAt: last.SettledAt.Add(time.Second), Rate: decimal.RequireFromString("0.001"),
				})
				return h
			}()),
			want: map[string]string{"pct": "0.1 0.1 0.1", "changed": "false", "missing": none},
		},
		{
			name: "a leg with no settlements",
			long: legOn("bybit", 8, whole(8, "0.0001")), short: legOn("binance", 8, stored()),
			want: map[string]string{
				"pct": "null null null", "apr": "null null null", "against": "null/null", "changed": "null",
				"missing": "short binance no_history; | short binance no_history; | short binance no_history;",
				"as_of":   "12-10T08:00 null", "vsPaid11": "null",
			},
		},
		{
			// Listed 2 days ago: the day is covered, the week is not.
			name: "a contract younger than the window",
			long: legOn("bybit", 8, whole(8, "0")),
			short: legOn("okx", 8, func() domain.ContractFundingHistory {
				h := stored(pays{from: 47, to: 0, every: 8, rate: "0.0001"})
				h.Coverage.ListedAt = now.Add(-48 * time.Hour)
				return h
			}()),
			want: map[string]string{
				"pct": "0.03 null null", "against": "null/null", "changed": "null",
				"missing": " | short okx listed_after_window_start; | short okx listed_after_window_start;",
			},
		},
		{
			name: "a leg never read",
			long: legOn("bybit", 8, domain.ContractFundingHistory{}), short: legOn("okx", 8, whole(8, "0.0001")),
			want: map[string]string{
				"pct":     "null null null",
				"missing": "long bybit not_yet_backfilled; | long bybit not_yet_backfilled; | long bybit not_yet_backfilled;",
			},
		},
		{
			// A read that failed: nothing but the error is stored.
			name:  "a leg whose only read failed",
			long:  legOn("bybit", 8, domain.ContractFundingHistory{Coverage: domain.FundingCoverage{LastError: "boom"}}),
			short: legOn("okx", 8, domain.ContractFundingHistory{}),
			want: map[string]string{
				"pct": "null null null",
				"missing": "long bybit not_yet_backfilled;short okx not_yet_backfilled; | " +
					"long bybit not_yet_backfilled;short okx not_yet_backfilled; | " +
					"long bybit not_yet_backfilled;short okx not_yet_backfilled;",
			},
		},
		{
			name: "stored from too late",
			long: legOn("bybit", 8, func() domain.ContractFundingHistory {
				h := stored(pays{from: 48, to: 0, every: 8, rate: "0"})
				h.Coverage.From = now.Add(-48 * time.Hour)
				return h
			}()),
			short: legOn("okx", 8, whole(8, "0")),
			want: map[string]string{
				"pct":     "0 null null",
				"missing": " | long bybit not_yet_backfilled; | long bybit not_yet_backfilled;",
			},
		},
		{
			// Two payments missing five days ago.
			name: "a hole in the history",
			long: legOn("bybit", 4, stored(
				pays{from: 184, to: 128, every: 4, rate: "0"},
				pays{from: 112, to: 0, every: 4, rate: "0"},
			)),
			short: legOn("okx", 8, whole(8, "0")),
			want: map[string]string{
				"pct": "0 0 null", "against": "null/null",
				"missing": " |  | long bybit gap;",
			},
		},
		{
			name: "a venue that stopped paying",
			long: legOn("bybit", 8, func() domain.ContractFundingHistory {
				return stored(pays{from: 184, to: 30, every: 8, rate: "0"})
			}()),
			short: legOn("okx", 8, whole(8, "0")),
			want: map[string]string{
				"pct":     "null null null",
				"missing": "long bybit gap; | long bybit gap; | long bybit gap;",
			},
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := summary(Paid(tc.long, tc.short, now))
			for part, want := range tc.want {
				if got[part] != want {
					t.Errorf("%s = %q, want %q", part, got[part], want)
				}
			}
		})
	}
}

func TestASettlementOnTheStartOfAWindowIsNotInIt(t *testing.T) {
	at := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	// The rate of the payment 24 h before at stands out.
	short := domain.ContractFundingHistory{Coverage: domain.FundingCoverage{From: at.Add(-184 * time.Hour), Through: at}}
	for t := at.Add(-184 * time.Hour); !t.After(at); t = t.Add(8 * time.Hour) {
		rate := "0.0001"
		if t.Equal(at.Add(-24 * time.Hour)) {
			rate = "0.5"
		}
		short.Settlements = append(short.Settlements, domain.FundingSettlement{SettledAt: t, Rate: decimal.RequireFromString(rate)})
	}
	long := domain.ContractFundingHistory{Coverage: short.Coverage}
	for _, s := range short.Settlements {
		long.Settlements = append(long.Settlements, domain.FundingSettlement{SettledAt: s.SettledAt})
	}
	leg := func(ex string, h domain.ContractFundingHistory) Leg {
		return Leg{ExchangeID: ex, Stored: h, NextFundingAt: at.Add(8 * time.Hour), IntervalHours: 8}
	}
	got := Paid(leg("bybit", long), leg("okx", short), at)
	if text(got.PaidPct24h) != "0.03" {
		t.Errorf("paid over 24 h = %s, want the 3 payments after its start, 0.03", text(got.PaidPct24h))
	}
	if text(got.PaidPct3d) != "50.08" {
		t.Errorf("paid over 3 d = %s, want it with the payment 24 h ago", text(got.PaidPct3d))
	}
}

// Between a funding time and the read of its settlement, the values are those
// of the window that ends just before it, whole, and not of one that is a
// payment short.
func TestASettlementStillOnItsWay(t *testing.T) {
	due := time.Date(2026, 12, 10, 16, 0, 0, 0, time.UTC)
	// Both were read at noon; bybit was read again after the funding time.
	read := stored(pays{from: 184, to: 0, every: 8, rate: "0.0001"})
	lagging := stored(pays{from: 184, to: 0, every: 8, rate: "0.0002"})
	ahead := read
	ahead.Coverage.Through = due.Add(time.Minute)
	ahead.Settlements = append(append([]domain.FundingSettlement{}, read.Settlements...),
		domain.FundingSettlement{SettledAt: due, Rate: decimal.RequireFromString("0.0001")})
	leg := func(ex string, h domain.ContractFundingHistory, next time.Time) Leg {
		return Leg{ExchangeID: ex, Stored: h, NextFundingAt: next, IntervalHours: 8}
	}

	for name, tc := range map[string]struct {
		at   time.Time
		next time.Time // of the lagging leg's live rate
		want map[string]string
	}{
		"just after the funding time, before the live rate has moved on": {
			at: due.Add(time.Minute), next: due,
			want: map[string]string{"pct": "0.03 0.09 0.21", "against": "0/21", "as_of": "12-10T08:00 12-10T08:00"},
		},
		"and after": {
			at: due.Add(14 * time.Minute), next: due.Add(8 * time.Hour),
			want: map[string]string{"pct": "0.03 0.09 0.21", "against": "0/21", "as_of": "12-10T08:00 12-10T08:00"},
		},
		"grace after it": {
			at: due.Add(Grace), next: due.Add(8 * time.Hour),
			want: map[string]string{
				"pct": "null null null", "against": "null/null",
				"missing": "short okx not_yet_backfilled; | short okx not_yet_backfilled; | short okx not_yet_backfilled;",
			},
		},
	} {
		t.Run(name, func(t *testing.T) {
			got := summary(Paid(leg("bybit", ahead, due.Add(8*time.Hour)), leg("okx", lagging, tc.next), tc.at))
			for part, want := range tc.want {
				if got[part] != want {
					t.Errorf("%s = %q, want %q", part, got[part], want)
				}
			}
		})
	}
}

// A venue that was asked well after a funding time and had nothing made no
// payment then: its schedule has changed since.
func TestAFundingTimeTheVenueHadNothingFor(t *testing.T) {
	// 4 hourly until 08:00, hourly from 11:00: the live schedule, stepped back,
	// names 09:00 and 10:00, at which nothing was paid.
	h := stored(pays{from: 184, to: 4, every: 4, rate: "0"})
	h.Coverage.Through = time.Date(2026, 12, 10, 10, 30, 0, 0, time.UTC)
	leg := Leg{ExchangeID: "bybit", Stored: h, NextFundingAt: time.Date(2026, 12, 10, 11, 0, 0, 0, time.UTC), IntervalHours: 1}
	other := legOn("okx", 8, whole(8, "0"))

	at := time.Date(2026, 12, 10, 10, 45, 0, 0, time.UTC)
	if got := Paid(leg, other, at); !got.Window7d.Complete {
		t.Errorf("missing = %s, want none: the read at 10:30 was well after 10:00", reasons(got.Window7d))
	}
}

func TestRange24h(t *testing.T) {
	rate := decimal.RequireFromString("0.0007")
	// The buckets that end at 16:00 yesterday, 00:00 and 08:00.
	long := legOn("bybit", 8, whole(8, "0.0001"))
	short := legOn("okx", 4, stored(
		pays{from: 184, to: 28.1, every: 4, rate: "0.5"},  // before the buckets
		pays{from: 28, to: 20, every: 4, rate: "0.0002"},  // the first: 08:00 is not in it
		pays{from: 19, to: 12, every: 4, rate: "0.00005"}, // the second
		pays{from: 11, to: 4, every: 4, rate: "0.0003"},   // the third
		pays{from: 3, to: 0, every: 4, rate: "0.9"},       // after them
	))
	short.Stored.Coverage.Through = now

	got := Range24h(long, short, rate, now)
	if len(got.Missing) != 0 {
		t.Fatalf("missing = %+v", got.Missing)
	}
	// The buckets paid 0.0004-0.0001, 0.0001-0.0001 and 0.0006-0.0001.
	if text(got.MinRate8h) != "0" || text(got.MaxRate8h) != "0.0005" || text(got.MeanRate8h) != "0.000267" || !got.CurrentRate8h.Equal(rate) {
		t.Errorf("min %s, max %s, mean %s, current %s", text(got.MinRate8h), text(got.MaxRate8h), text(got.MeanRate8h), got.CurrentRate8h)
	}

	got = Range24h(long, legOn("okx", 8, domain.ContractFundingHistory{}), rate, now)
	if got.MinRate8h.Valid || got.MaxRate8h.Valid || got.MeanRate8h.Valid || !got.CurrentRate8h.Equal(rate) {
		t.Errorf("an incomplete range = %+v", got)
	}
	if len(got.Missing) != 1 || got.Missing[0].Reason != domain.FundingNotYetBackfilled || got.Missing[0].ExchangeID != "okx" {
		t.Errorf("missing = %+v", got.Missing)
	}
}

func TestCurrentVsPaid(t *testing.T) {
	apr := decimal.NewFromInt(171)
	for paid, want := range map[string]string{"17": "10.058824", "-17": "-10.058824", "0": "null", "": "null"} {
		var d decimal.NullDecimal
		if paid != "" {
			d = valid(decimal.RequireFromString(paid))
		}
		if got := text(CurrentVsPaid(apr, d)); got != want {
			t.Errorf("171 over %q = %s, want %s", paid, got, want)
		}
	}
}

func TestRecentPayments(t *testing.T) {
	line := func(p domain.PaidPayment) string {
		return p.At.Format("15:04") + " " + text(p.LongPct) + " " + text(p.ShortPct) + " " + p.NetPct.String()
	}
	// The long leg every 8 h, the short one every 4 h and some seconds late.
	short := whole(4, "0.0003")
	for i := range short.Settlements {
		short.Settlements[i].SettledAt = short.Settlements[i].SettledAt.Add(2 * time.Second)
	}
	got := Recent(legOn("bybit", 8, whole(8, "0.0001")), legOn("okx", 4, short), now.Add(10*time.Minute))
	if len(got.Missing) != 0 || len(got.Payments) != 6 {
		t.Fatalf("recent = %+v", got)
	}
	for i, want := range []string{"12:00 null 0.03 0.03", "08:00 -0.01 0.03 0.02", "04:00 null 0.03 0.03", "00:00 -0.01 0.03 0.02"} {
		if line(got.Payments[i]) != want {
			t.Errorf("payment %d = %q, want %q", i, line(got.Payments[i]), want)
		}
	}

	// A leg paid every hour: the latest eight.
	if got := Recent(legOn("bybit", 8, whole(8, "0.0001")), legOn("okx", 1, whole(1, "0.0003")), now); len(got.Payments) != recentPayments {
		t.Errorf("%d payments, want %d", len(got.Payments), recentPayments)
	}

	// What the history does not cover is said, never listed as part of it.
	got = Recent(legOn("bybit", 8, whole(8, "0.0001")), legOn("okx", 8, domain.ContractFundingHistory{}), now)
	if len(got.Payments) != 0 || got.Payments == nil || len(got.Missing) != 1 || got.Missing[0].ExchangeID != "okx" {
		t.Errorf("with one leg unread: %+v", got)
	}
}
