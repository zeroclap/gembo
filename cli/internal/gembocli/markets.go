package gembocli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"

	"github.com/shopspring/decimal"
)

const marketsDescription = `Show the contracts an exchange lists, as market-data-collector last stored
them. These are the limits the open preflight checks a size against. With a
SYMBOL, like BTC/USDT:USDT, show that contract in full.

  contract size    how much one contract stands for: of the base coin, or of
                   the quote for an inverse contract
  min amount       the smallest order, in contracts
  amount step      what an order's amount is a multiple of, in contracts
  min cost         the smallest order by value; min notional is a venue's
                   explicit floor
  trading status   an opportunity is built only on a contract that is trading

A - is something the venue does not report.
`

func (a *app) markets(ctx context.Context, args []string) error {
	var l listFlags
	fs := a.flags("markets", "gembo markets [-symbol TEXT] [-limit N] EXCHANGE [SYMBOL]", marketsDescription)
	l.register(fs)
	rest, err := a.parse(fs, args)
	if err != nil {
		return err
	}
	if err := l.check(fs); err != nil {
		return err
	}
	exchange, symbol, err := marketArgs("markets", rest, l)
	if err != nil {
		return err
	}
	if exchange == "" {
		return usagef("markets needs an exchange: \"gembo exchanges\" lists them")
	}
	if symbol != "" {
		return a.market(ctx, exchange, symbol)
	}

	raw, now, err := a.readExchange(ctx, "markets", "market", exchange, "")
	if err != nil {
		return err
	}
	rows, err := narrow(raw, func(m Market) string { return m.Symbol }, l, a.asJSON)
	if err != nil {
		return fmt.Errorf("read markets: %w", err)
	}
	if a.asJSON {
		data, err := rows.data()
		if err != nil {
			return fmt.Errorf("encode output: %w", err)
		}
		return a.emit(data)
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "Markets of %s on %s, as of %s\n", clean(exchange), a.target, ts(now))
	if !rows.none(&out, "markets") {
		tw := newTable(&out)
		tw.row("SYMBOL\tTYPE\tTRADING STATUS\tCONTRACT SIZE\tMIN AMOUNT\tAMOUNT STEP\tMIN COST\tMIN NOTIONAL\tTAKER FEE")
		for _, r := range rows.shown {
			m := r.v
			tw.row("%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s", clean(m.Symbol), orDash(m.MarketType), tradingStatusText(m.TradingStatus),
				dec(m.ContractSize), dec(m.MinAmount), dec(m.AmountStep), dec(m.MinCost), dec(m.MinNotional), fractionPct(m.TakerFee))
		}
		tw.flush()
		rows.foot(&out)
	}
	a.write(out.Bytes())
	return nil
}

func tradingStatusText(s TradingStatus) string {
	if s == "" {
		return "unknown"
	}
	return clean(string(s))
}

// contractsText is an order limit counted in contracts.
func contractsText(d decimal.Decimal) string {
	if d.IsZero() {
		return "-"
	}
	return d.String() + " contracts"
}

// market shows one contract.
func (a *app) market(ctx context.Context, exchange, symbol string) error {
	raw, now, err := a.readExchange(ctx, "markets", "market", exchange, symbol)
	if err != nil {
		return err
	}
	if a.asJSON {
		return a.emit(raw)
	}
	var m Market
	if err := json.Unmarshal(raw, &m); err != nil {
		return fmt.Errorf("read market: %w", err)
	}
	status := tradingStatusText(m.TradingStatus)
	if m.NativeStatus != "" {
		status += fmt.Sprintf(" (the venue says %q)", clean(m.NativeStatus))
	}
	if m.TradingStatus != TradingStatusTrading {
		status += ": no opportunity is built on it"
	}
	var out bytes.Buffer
	fmt.Fprintf(&out, "Market %s on %s, from %s\n", clean(m.Symbol), clean(m.ExchangeID), a.target)
	fmt.Fprintf(&out, "  venue id        %s\n", orDash(m.NativeID))
	fmt.Fprintf(&out, "  type            %s, settles in %s, asset class %s\n", orDash(m.MarketType), orDash(m.SettleAsset), orDash(m.AssetClass))
	fmt.Fprintf(&out, "  trading status  %s\n", status)
	fmt.Fprintf(&out, "  contract size   %s\n", dec(m.ContractSize))
	fmt.Fprintf(&out, "  min amount      %s\n", contractsText(m.MinAmount))
	fmt.Fprintf(&out, "  amount step     %s\n", contractsText(m.AmountStep))
	fmt.Fprintf(&out, "  min cost        %s\n", dec(m.MinCost))
	fmt.Fprintf(&out, "  min notional    %s\n", dec(m.MinNotional))
	fmt.Fprintf(&out, "  fees            taker %s, maker %s\n", fractionPct(m.TakerFee), fractionPct(m.MakerFee))
	fmt.Fprintf(&out, "  listed          %s\n", ts(m.ListedAt))
	fmt.Fprintf(&out, "  stored          %s ago\n", sinceText(m.UpdatedAt, now))
	a.write(out.Bytes())
	return nil
}
