"use client";

// The bands under the top bar (issue #396, part 3): that what is shown may not
// be what is, and that staff have halted the platform, in that order.

import { Band } from "@/components/ui/band";
import { useSession } from "@/lib/session";
import { formatClockSeconds, formatWhen } from "@/lib/time-text";
import type { HaltNotice } from "@/lib/wire";
import { useOrderGuard } from "./trading-state";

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
      It is not known if new trades are stopped: the guard could not be read. Closing still works.
    </Band>
  );
}

export function Bands({ onDetails }: { onDetails: () => void }) {
  const unverified = useSession((s) => s.unverified);
  const unreachable = useSession((s) => s.unreachable);
  const answeredAt = useSession((s) => s.answeredAt);
  const guard = useOrderGuard();

  const halted = guard.data?.kill_switch.halted === true;
  return (
    <>
      {unverified ? (
        <UnverifiedBand unreachable={unreachable} answeredAt={answeredAt} />
      ) : (
        guard.isError && !halted && <HaltUnknownBand />
      )}
      {halted && <HaltBand halt={guard.data?.halt ?? null} onDetails={onDetails} />}
    </>
  );
}
