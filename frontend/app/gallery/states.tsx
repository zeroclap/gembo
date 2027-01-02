"use client";

// The bands, in their states, and the dialog of the platform's halt.

import { HaltBand, HaltUnknownBand, UnverifiedBand } from "@/components/frame/bands";
import { HaltPanel } from "@/components/frame/trading-panels";
import type { HaltNotice } from "@/lib/wire";

const nothing = () => {};

const HALT: HaltNotice = {
  kind: "incident",
  message: "We are looking into a problem with OKX prices",
  since: "2027-01-02T14:32:00Z",
  expected_back: "2027-01-02T16:00:00Z",
};

export function Bands() {
  return (
    <div className="flex flex-col gap-2">
      <HaltBand halt={HALT} onDetails={nothing} />
      <HaltBand halt={{ ...HALT, kind: "maintenance", expected_back: null }} onDetails={nothing} />
      <HaltBand halt={null} onDetails={nothing} />
      <UnverifiedBand unreachable answeredAt={Date.parse(HALT.since)} />
      <UnverifiedBand unreachable={false} answeredAt={null} />
      <HaltUnknownBand />
    </div>
  );
}

export function Dialogs() {
  return (
    <figure className="flex max-w-[440px] flex-col gap-2">
      <figcaption className="text-xs text-quiet">The platform&apos;s halt</figcaption>
      <div className="rounded-xl border border-line bg-popover p-6">
        <HaltPanel env="dev" halt={HALT} openPositions={4} waitingTrades={2} waitingEntries={1} onClose={nothing} />
      </div>
    </figure>
  );
}
