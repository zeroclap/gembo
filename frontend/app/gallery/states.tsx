"use client";

// The bands and the dialogs of the pause and the halt, each in its states.

import type { ReactNode } from "react";
import { HaltBand, HaltUnknownBand, PauseBand, UnverifiedBand } from "@/components/frame/bands";
import { HaltPanel, PausePanel, ResumePanel, type TradingStep } from "@/components/frame/trading-panels";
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
      <PauseBand pausedAt={HALT.since} onResume={nothing} />
      <UnverifiedBand unreachable answeredAt={Date.parse(HALT.since)} />
      <UnverifiedBand unreachable={false} answeredAt={null} />
      <HaltUnknownBand />
    </div>
  );
}

function Card({ label, children }: { label: string; children: ReactNode }) {
  return (
    <figure className="flex flex-col gap-2">
      <figcaption className="text-xs text-quiet">{label}</figcaption>
      <div className="rounded-xl border border-line bg-popover p-6">{children}</div>
    </figure>
  );
}

const STEPS: { label: string; state: TradingStep }[] = [
  { label: "Asked once", state: { step: "ask" } },
  { label: "While it is sent", state: { step: "sending" } },
  { label: "Refused", state: { step: "refused", message: "the database is not available." } },
  { label: "No answer", state: { step: "unknown", why: "no-answer" } },
];

export function Dialogs() {
  const common = { env: "dev" as const, onCheck: nothing, onClose: nothing };
  return (
    <div className="grid gap-4 md:grid-cols-2">
      {STEPS.map((step) => (
        <Card key={step.label} label={`Pause: ${step.label}`}>
          <PausePanel {...common} state={step.state} openPositions={4} onPause={nothing} />
        </Card>
      ))}
      {STEPS.map((step) => (
        <Card key={step.label} label={`Resume: ${step.label}`}>
          <ResumePanel {...common} state={step.state} waitingTrades={2} waitingEntries={1} refusal={null} onResume={nothing} />
        </Card>
      ))}
      <Card label="Resume while browser orders are off">
        <ResumePanel
          {...common}
          state={{ step: "ask" }}
          waitingTrades={2}
          waitingEntries={1}
          refusal="trading from the browser is switched off on this server; use gembo"
          onResume={nothing}
        />
      </Card>
      <Card label="The platform's halt">
        <HaltPanel env="dev" halt={HALT} openPositions={4} waitingTrades={2} waitingEntries={1} onClose={nothing} />
      </Card>
    </div>
  );
}
