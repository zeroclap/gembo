package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/shopspring/decimal"
)

const tickersDescription = `Show prices as market-data-collector last stored them: bid, ask and last price,
and how old each quote is. With no argument, every exchange's price of each
symbol; with an EXCHANGE, that exchange's; with a SYMBOL too, like
BTC/USDT:USDT, that one in full.

The age is the time since the venue made the quote, by the API's clock. The API
calls a quote STALE when it is too old to build an opportunity on (10s unless it
is configured otherwise), and INVALID when it cannot be a quote at all, such as
a bid that is not below the ask.
` + watchDescription

func (a *app) tickers(ctx context.Context, args []string) error {
	var l listFlags
	var w watchFlags
	fs := a.flags("tickers", "gembo tickers [-symbol TEXT] [-limit N] [-watch] [EXCHANGE [SYMBOL]]", tickersDescription)
	l.register(fs)
	w.register(fs)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := l.check(fs); err != nil {
		return err
	}
	if err := w.check(fs); err != nil {
		return err
	}
	exchange, symbol, err := marketArgs("tickers", rest, l)
	if err != nil {
		return err
	}
	return a.printOrWatch(ctx, w, func(ctx context.Context) (reading, error) {
		switch {
		case exchange == "":
			return a.readAllTickers(ctx, l)
		case symbol == "":
			return a.readTickers(ctx, exchange, l)
		}
		return a.readTicker(ctx, exchange, symbol)
	})
}

// tickerAge is how old a quote is as the API worked it out, which it cannot for
// a quote with no time of its own.
func tickerAge(t TickerView) string {
	if t.SourceTime.IsZero() {
		return "?"
	}
	return spanText(max(0, time.Duration(t.AgeMs)*time.Millisecond))
}

// quoteState is the API's judgement of a quote.
func quoteState(t TickerView) string {
	switch {
	case !t.Valid:
		return "INVALID: " + clean(t.InvalidReason)
	case t.Stale:
		return "STALE"
	}
	return "ok"
}

// atPrice says how much rests at a price, in units of the base asset; nothing
// where that is not known.
func atPrice(qty decimal.NullDecimal) string {
	if !qty.Valid {
		return ""
	}
	return ", size " + qty.Decimal.String()
}

func change24h(t TickerView) string {
	if !t.Change24h.Valid {
		return "-"
	}
	return signed(t.Change24h.Decimal) + "%"
}

func (a *app) readAllTickers(ctx context.Context, l listFlags) (reading, error) {
	raw, now, err := a.callAt(ctx, http.MethodGet, "/v1/tickers", nil, nil)
	if err != nil {
		return reading{}, err
	}
	rows, err := narrow(raw, func(r TickerRow) string { return r.Symbol }, l, a.asJSON)
	if err != nil {
		return reading{}, fmt.Errorf("read tickers: %w", err)
	}
	return readingOf(rows, func(out *bytes.Buffer) {
		fmt.Fprintf(out, "Tickers on %s, as of %s\n", a.target, ts(now))
		if rows.none(out, "tickers") {
			return
		}
		tw := newTable(out)
		tw.row("SYMBOL\tEXCHANGE\tBID\tASK\tLAST\tAGE\tQUOTE")
		for _, r := range rows.shown {
			// The API's order of the exchanges changes from one reply to the next.
			slices.SortFunc(r.v.Tickers, func(x, y TickerView) int { return strings.Compare(x.ExchangeID, y.ExchangeID) })
			for _, t := range r.v.Tickers {
				tw.row("%s\t%s\t%s\t%s\t%s\t%s\t%s", clean(r.v.Symbol), clean(t.ExchangeID), dec(t.Bid), dec(t.Ask), dec(t.Price),
					tickerAge(t), quoteState(t))
			}
		}
		tw.flush()
		rows.foot(out)
	})
}

func (a *app) readTickers(ctx context.Context, exchange string, l listFlags) (reading, error) {
	raw, now, err := a.readExchange(ctx, "tickers", "ticker", exchange, "")
	if err != nil {
		return reading{}, err
	}
	rows, err := narrow(raw, func(t TickerView) string { return t.Symbol }, l, a.asJSON)
	if err != nil {
		return reading{}, fmt.Errorf("read tickers: %w", err)
	}
	return readingOf(rows, func(out *bytes.Buffer) {
		fmt.Fprintf(out, "Tickers of %s on %s, as of %s\n", clean(exchange), a.target, ts(now))
		if rows.none(out, "tickers") {
			return
		}
		tw := newTable(out)
		tw.row("SYMBOL\tBID\tASK\tLAST\t24H CHANGE\t24H VOLUME\tAGE\tQUOTE")
		for _, r := range rows.shown {
			t := r.v
			tw.row("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s", clean(t.Symbol), dec(t.Bid), dec(t.Ask), dec(t.Price),
				change24h(t), dec(t.Volume24h), tickerAge(t), quoteState(t))
		}
		tw.flush()
		rows.foot(out)
	})
}

func (a *app) readTicker(ctx context.Context, exchange, symbol string) (reading, error) {
	raw, now, err := a.readExchange(ctx, "tickers", "ticker", exchange, symbol)
	if err != nil {
		return reading{}, err
	}
	var t TickerView
	if err := json.Unmarshal(raw, &t); err != nil {
		return reading{}, fmt.Errorf("read ticker: %w", err)
	}
	quote := tickerAge(t) + " old, " + quoteState(t)
	if t.Stale || !t.Valid {
		quote += " (no opportunity is built on it)"
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "Ticker %s on %s, from %s, as of %s\n", clean(t.Symbol), clean(t.ExchangeID), a.target, ts(now))
	fmt.Fprintf(&out, "  bid         %s%s\n", dec(t.Bid), atPrice(t.BidQty))
	fmt.Fprintf(&out, "  ask         %s%s\n", dec(t.Ask), atPrice(t.AskQty))
	fmt.Fprintf(&out, "  last        %s\n", dec(t.Price))
	fmt.Fprintf(&out, "  quote       %s\n", quote)
	fmt.Fprintf(&out, "  venue time  %s, received %s\n", ts(t.SourceTime), ts(t.QuoteReceivedAt))
	fmt.Fprintf(&out, "  24h         high %s, low %s, volume %s, change %s\n", dec(t.High24h), dec(t.Low24h), dec(t.Volume24h), change24h(t))
	return reading{text: out.Bytes(), data: raw}, nil
}
