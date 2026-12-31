"use client";

import type { FundingDue, FundingRecent, FundingTiming, FundingTimingUnknown } from "@/lib/wire";
import { ExchangeBadge, SectionHeader } from "@/components/arbitrage/shared";
import { formatCountdown, formatPct, formatTimeShort, formatUsd } from "@/lib/format";
import { cn } from "@/lib/utils";

// When a funding pair is worth entering and leaving (issue #366). The API works
// all of it out; this shows it, and shows what is not known as no advice.

const UNKNOWN: Record<FundingTimingUnknown, string> = {
  no_funding_rate: "a leg has no fresh funding rate",
  unknown_interval: "a venue does not state how often a leg is paid",
  unknown_payment_time: "a venue does not state when a leg is next paid",
};

/** When to enter, in a line. Nothing when the API served no timing. */
export function EntryTiming({ timing, className }: { timing?: FundingTiming; className?: string }) {
  if (!timing) return null;
  const { unknown, entry } = timing;
  const base = cn("text-[0.625rem] text-muted-foreground", className);
  if (unknown) return <span className={base}>No entry advice: {UNKNOWN[unknown]}</span>;
  if (!entry) return null;
  if (entry.advice === "pays") return <span className={base}>No entry advice: this direction pays over a cycle</span>;
  if (entry.advice === "now") return <span className={base}>Enter now</span>;
  if (!entry.wait_until || !entry.saves_pct) return null;
  return (
    <span
      className={cn(base, "text-amber-600 dark:text-amber-400")}
      title={entry.enter_before
        ? `At today's rates. Enter before the next payment at ${formatTimeShort(entry.enter_before)}; the opportunity may be gone by then.`
        : undefined}
    >
      Wait until {formatTimeShort(entry.wait_until)}: saves {formatPct(entry.saves_pct)}
    </span>
  );
}

function Due({ label, exchangeId, due }: { label: string; exchangeId?: string; due: FundingDue | null }) {
  return (
    <div className="flex items-baseline justify-between gap-2">
      <dt className="flex items-center gap-1 text-muted-foreground">
        {label}
        {exchangeId && <ExchangeBadge exchangeId={exchangeId} />}
      </dt>
      <dd className="font-mono tabular-nums">
        {due ? (
          <>
            {formatPct(due.payment_pct)}
            {due.payment_usd !== null && ` (${formatUsd(due.payment_usd)})`}
            <span className="ml-1 text-muted-foreground" title={formatTimeShort(due.at)}>in {formatCountdown(due.at)}</span>
          </>
        ) : "—"}
      </dd>
    </div>
  );
}

function Choice({ label, pct }: { label: string; pct: string | null }) {
  return (
    <div className="flex items-baseline justify-between gap-2">
      <dt className="text-muted-foreground">{label}</dt>
      <dd className="font-mono tabular-nums">{pct === null ? "—" : formatPct(pct)}</dd>
    </div>
  );
}

/** What an open position is paid next, and what leaving before its next net charge comes to. */
export function LeavingTiming({ timing, longExchange, shortExchange }: {
  timing: FundingTiming;
  longExchange: string;
  shortExchange: string;
}) {
  const exit = timing.exit;
  return (
    <section aria-label="Funding timing" className="space-y-2 rounded-md border border-border/40 bg-muted/10 px-2.5 py-2 text-[0.625rem]">
      <SectionHeader>Next payment</SectionHeader>
      <dl className="space-y-0.5">
        <Due label="Long" exchangeId={longExchange} due={timing.long_next} />
        <Due label="Short" exchangeId={shortExchange} due={timing.short_next} />
        <Due label="Net, next due" due={timing.next} />
      </dl>
      <SectionHeader>Leaving</SectionHeader>
      {timing.unknown ? (
        <p>No advice: {UNKNOWN[timing.unknown]}.</p>
      ) : !exit ? (
        <p>No net charge in the next {timing.cycle_hours}h at today&apos;s rates.</p>
      ) : (
        <>
          <p>
            Net charge of {formatPct(exit.charge.payment_pct)} at {formatTimeShort(exit.charge.at)},{" "}
            {exit.made_up_at
              ? `made up for by ${formatTimeShort(exit.made_up_at)}`
              : `not made up for within the ${timing.cycle_hours}h cycle`}
            .
            {exit.lowest_at !== exit.charge.at &&
              ` With the payments after it, down to ${formatPct(exit.lowest_pct)} by ${formatTimeShort(exit.lowest_at)}.`}
          </p>
          <dl className="space-y-0.5">
            <Choice label={`Close before ${formatTimeShort(exit.close_before)}`} pct={exit.close_pct} />
            <Choice label="Hold" pct={exit.hold_pct} />
            <Choice label={`Close, reopen from ${formatTimeShort(exit.reopen_from)}`} pct={exit.reopen_pct} />
          </dl>
          <p className="text-muted-foreground">
            Funding from now to {formatTimeShort(exit.compare_until)} at today&apos;s rates.{" "}
            {exit.reopen_cost_pct === null
              ? "The cost of reopening is not known."
              : `Reopening is less a second round trip of ${formatPct(exit.reopen_cost_pct)} at today's books.`}{" "}
            Rates change, and a reopening can fail or find a worse spread.
          </p>
        </>
      )}
    </section>
  );
}

/** What the pair really paid at its latest payments, to set beside what is predicted. */
export function RecentPayments({ recent }: { recent?: FundingRecent }) {
  if (!recent) return null;
  const pct = (value: string | null) => (value === null ? "—" : formatPct(value));
  return (
    <section aria-label="Recently paid" className="space-y-1 text-[0.625rem]">
      <SectionHeader>Recently paid</SectionHeader>
      {recent.payments.length === 0 ? (
        <p className="text-muted-foreground">
          Not known
          {recent.missing.length > 0 &&
            `: the history of ${recent.missing.map((m) => m.exchange_id).join(", ")} does not cover the last 24h`}
          .
        </p>
      ) : (
        <table className="w-full font-mono tabular-nums">
          <thead className="text-muted-foreground">
            <tr><th className="text-left font-normal">Time</th><th className="text-right font-normal">Long</th><th className="text-right font-normal">Short</th><th className="text-right font-normal">Net</th></tr>
          </thead>
          <tbody>
            {recent.payments.map((p) => (
              <tr key={p.at}>
                <td>{formatTimeShort(p.at)}</td>
                <td className="text-right">{pct(p.long_pct)}</td>
                <td className="text-right">{pct(p.short_pct)}</td>
                <td className="text-right">{formatPct(p.net_pct)}</td>
              </tr>
            ))}
          </tbody>
        </table>
      )}
    </section>
  );
}
