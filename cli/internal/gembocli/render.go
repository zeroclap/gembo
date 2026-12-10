package gembocli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"strings"
	"text/tabwriter"
	"time"
	"unicode"

	"github.com/shopspring/decimal"
)

// clean makes text that came from the API, a venue or an operator safe to print
// on a terminal: a control or formatting character (an escape sequence, a line
// break, a right-to-left override) becomes "?".
func clean(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return '?'
		}
		return r
	}, s)
}

func describeItem(d ErrorDetail) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[%s] %s", clean(d.Code), clean(d.Message))
	var where []string
	if d.Exchange != "" {
		where = append(where, clean(d.Exchange))
	}
	if d.Field != "" {
		where = append(where, clean(d.Field))
	}
	if len(where) > 0 {
		fmt.Fprintf(&b, " (%s)", strings.Join(where, ", "))
	}
	return b.String()
}

// indentJSON pretty-prints a JSON document, the way every command prints data
// with --json.
func indentJSON(raw []byte) ([]byte, error) {
	var out bytes.Buffer
	if err := json.Indent(&out, raw, "", "  "); err != nil {
		return nil, err
	}
	out.WriteByte('\n')
	return out.Bytes(), nil
}

// table is a tab-aligned text table built in memory. It writes to a
// bytes.Buffer, which never fails, so none of its methods returns an error.
type table struct{ tw *tabwriter.Writer }

func newTable(out *bytes.Buffer) *table {
	return &table{tw: tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)}
}

// row adds one line; the cells of format are separated by tabs.
func (t *table) row(format string, args ...any) {
	_, _ = fmt.Fprintf(t.tw, format+"\n", args...)
}

func (t *table) flush() { _ = t.tw.Flush() }

// ts formats a time the way the API does, in UTC, and a zero time as a dash.
func ts(t time.Time) string {
	if t.IsZero() {
		return "-"
	}
	return t.UTC().Format(time.RFC3339)
}

func tsPtr(t *time.Time) string {
	if t == nil {
		return "-"
	}
	return ts(*t)
}

// dec prints a decimal as the API serves it; an unset one is a dash.
func dec(d decimal.Decimal) string {
	if d.IsZero() {
		return "-"
	}
	return d.String()
}

// fractionPct prints a fraction as a percent: the funding rate 0.0001 is 0.01%.
func fractionPct(d decimal.Decimal) string {
	return d.Mul(decimal.NewFromInt(100)).String() + "%"
}

// signed prints an amount with an explicit plus for what was received.
func signed(d decimal.Decimal) string {
	if d.IsPositive() {
		return "+" + d.String()
	}
	return d.String()
}

func orDash(s string) string {
	if s == "" {
		return "-"
	}
	return clean(s)
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

func onOff(b bool) string {
	if b {
		return "on"
	}
	return "off"
}
