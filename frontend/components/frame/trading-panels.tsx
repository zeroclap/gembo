// What the dialog of the platform's halt says (issue #396, part 3). It holds no
// request and no state: trading-dialogs.tsx drives it, and the gallery shows it.

import type { ElementType } from "react";
import { Button } from "@/components/ui/button";
import { formatWhen } from "@/lib/time-text";
import type { Env, HaltNotice } from "@/lib/wire";
import { EnvironmentTag } from "./env-tag";

/** "1 waiting trade", "3 waiting trades". */
function counted(n: number, one: string, many: string): string {
  return `${n} ${n === 1 ? one : many}`;
}

/** What stays open, which a halt does not touch. */
function stillOpen(openPositions: number | null): string {
  if (openPositions === null) return "Your open positions stay open.";
  if (openPositions === 0) return "You have no open positions.";
  if (openPositions === 1) return "Your open position stays open.";
  return `Your ${openPositions} open positions stay open.`;
}

const COLUMNS = [
  { title: "Stops, for every user", items: ["Opening and adding", "Waiting trades", "Rules that enter", "Moves between wallets"] },
  { title: "Still works", items: ["Closing and reducing", "Stop-losses, exit rules", "Adding margin"] },
];

interface HaltPanelProps {
  /** The dialog's title element, so that the dialog has its name. */
  Title?: ElementType;
  env: Env | null;
  /** Null when the halt's record cannot be read. */
  halt: HaltNotice | null;
  /** Null when they are not known. */
  openPositions: number | null;
  waitingTrades: number | null;
  waitingEntries: number | null;
  onClose: () => void;
}

export function HaltPanel({
  Title = "h3",
  env,
  halt,
  openPositions,
  waitingTrades,
  waitingEntries,
  onClose,
}: HaltPanelProps) {
  const rows = [
    { term: "Kind", value: halt ? (halt.kind === "incident" ? "Incident" : "Maintenance") : "Not known" },
    { term: "Since", value: halt ? formatWhen(halt.since) : "Not known" },
    { term: "Expected back", value: halt?.expected_back ? formatWhen(halt.expected_back) : "Not stated" },
  ];
  return (
    <div className="flex flex-col gap-4 text-[13px]/5">
      <div className="flex items-start justify-between gap-3">
        <Title className="text-[22px] font-bold leading-7">Gembo has stopped new trades</Title>
        <EnvironmentTag env={env} />
      </div>
      <p>{halt?.message || "Why could not be read."}</p>
      <dl className="rounded-md bg-field px-3 py-1">
        {rows.map((row) => (
          <div key={row.term} className="flex justify-between py-1">
            <dt className="text-quiet">{row.term}</dt>
            <dd className="font-semibold">{row.value}</dd>
          </div>
        ))}
      </dl>
      <div className="grid grid-cols-2 gap-4">
        {COLUMNS.map((column) => (
          <div key={column.title}>
            <p className="text-quiet">{column.title}</p>
            <ul>
              {column.items.map((item) => (
                <li key={item}>{item}</li>
              ))}
            </ul>
          </div>
        ))}
      </div>
      <p className="text-xs text-quiet">
        {stillOpen(openPositions)}
        {waitingTrades !== null && waitingEntries !== null &&
          ` When trading is back, your ${counted(waitingTrades, "waiting trade", "waiting trades")} and ${counted(waitingEntries, "entry by rules", "entries by rules")} can open.`}
      </p>
      <div className="flex flex-col gap-2.5 pt-1 sm:flex-row-reverse">
        <Button type="button" size="main" variant="secondary" onClick={onClose}>
          Close
        </Button>
      </div>
    </div>
  );
}
