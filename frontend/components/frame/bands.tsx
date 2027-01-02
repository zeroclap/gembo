"use client";

// The bands under the top bar (issue #396, part 3): that what is shown may not
// be what is, that staff have halted the platform, and that the user paused
// their own trading. Two at most, in that order.

import { Band } from "@/components/ui/band";
import { useSession } from "@/lib/session";
import { formatClockSeconds, formatWhen } from "@/lib/time-text";
import type { HaltNotice } from "@/lib/wire";
import { useOrderGuard, useTradingPause } from "./trading-state";

function BandAction({ onClick, children }: { onClick: () => void; children: React.ReactNode }) {
  return (
    <button type="button" onClick={onClick} className="ml-auto font-semibold text-action-text underline-offset-4 hover:underline">
      {children}
    </button>
  );
}

const ended = (text: string) => (/[.!?]$/.test(text) ? text : `${text}.`);

/** halt is null when the platform is halted and the halt's record cannot be read. */
export function HaltBand({ halt, onDetails }: { halt: HaltNotice | null; onDetails: () => void }) {
  return (
    <Band tone="plain" testId="platform-halt">
      <strong className={halt?.kind === "incident" ? "text-loss" : undefined}>
        {halt?.kind === "incident" ? "Incident: " : halt?.kind === "maintenance" ? "Maintenance: " : ""}
        Gembo has stopped new trades.
      </strong>
      <span>
        {halt?.message ? `${ended(halt.message)} ` : ""}
        {halt?.expected_back ? `Expected back at ${formatWhen(halt.expected_back)}. ` : ""}
        Closing still works.
      </span>
      <BandAction onClick={onDetails}>Details</BandAction>
    </Band>
  );
}

export function PauseBand({ pausedAt, onResume }: { pausedAt: string; onResume: () => void }) {
  return (
    <Band tone="plain" testId="trading-paused">
      <strong>Your trading is paused since {formatWhen(pausedAt)}.</strong>
      <span>Nothing new opens for you. Closing still works.</span>
      <BandAction onClick={onResume}>Resume</BandAction>
    </Band>
  );
}

/** What is shown cannot be said to be current. */
export function UnverifiedBand({ unreachable, answeredAt }: { unreachable: boolean; answeredAt: number | null }) {
  return (
    <Band tone="warning" role="alert" testId="session-unverified">
      {unreachable
        ? `Gembo is not answering.${answeredAt ? ` It last answered at ${formatClockSeconds(answeredAt)},` : ""} and what you see may have changed since. Trying again…`
        : "Your session cannot be checked. What you see may be out of date. Trying again…"}
    </Band>
  );
}

export function HaltUnknownBand() {
  return (
    <Band tone="warning" role="alert" testId="halt-unknown">
      It is not known if new trades are stopped: the guard could not be read. Pause still works.
    </Band>
  );
}

export function Bands({ onResume, onDetails }: { onResume: () => void; onDetails: () => void }) {
  const unverified = useSession((s) => s.unverified);
  const unreachable = useSession((s) => s.unreachable);
  const answeredAt = useSession((s) => s.answeredAt);
  const guard = useOrderGuard();
  const pause = useTradingPause();

  const halted = guard.data?.kill_switch.halted === true;
  const bands: React.ReactNode[] = [];
  if (unverified) {
    bands.push(<UnverifiedBand key="unverified" unreachable={unreachable} answeredAt={answeredAt} />);
  } else if (guard.isError && !halted) {
    bands.push(<HaltUnknownBand key="unknown" />);
  }
  if (halted) bands.push(<HaltBand key="halt" halt={guard.data?.halt ?? null} onDetails={onDetails} />);
  if (pause.data?.paused_at) {
    bands.push(<PauseBand key="pause" pausedAt={pause.data.paused_at} onResume={onResume} />);
  }
  return <>{bands.slice(0, 2)}</>;
}
