"use client";

// The dialogs of the pause, the resume and the platform's halt. A change is
// asked once, sent, and read back: it is said to be done only when a read says
// so (lib/pause-outcome.ts).

import { useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { Dialog, DialogContent, DialogTitle } from "@/components/ui/dialog";
import { fetchTradingPause, pauseTrading, resumeTrading } from "@/lib/api";
import { failedAttempt, outcomeOf, type Attempt } from "@/lib/pause-outcome";
import { useSession, useTradingRefusal } from "@/lib/session";
import type { TradingPause } from "@/lib/wire";
import { HaltPanel, PausePanel, ResumePanel, type TradingStep } from "./trading-panels";
import { orderGuardKey, tradingPauseKey, useOrderGuard, useTradingPause } from "./trading-state";

/** How long a request is waited for before it is said not to be known. */
const ANSWER_WITHIN = 10_000;

export type TradingDialogKind = "pause" | "resume" | "halt";

function Sheet({ onClose, busy = false, children }: { onClose: () => void; busy?: boolean; children: React.ReactNode }) {
  return (
    <Dialog open onOpenChange={(open) => !open && !busy && onClose()}>
      {/* A dialog in the middle of the screen, and a sheet from the bottom of a phone's. */}
      <DialogContent
        showCloseButton={false}
        aria-describedby={undefined}
        className="p-6 sm:max-w-[440px] max-sm:top-auto max-sm:bottom-0 max-sm:max-w-full max-sm:translate-y-0 max-sm:rounded-b-none"
      >
        {children}
      </DialogContent>
    </Dialog>
  );
}

async function attempt(ask: (signal: AbortSignal) => Promise<TradingPause>): Promise<Attempt> {
  try {
    const answer = await ask(AbortSignal.timeout(ANSWER_WITHIN));
    return { kind: "answered", paused: answer.paused_at !== null };
  } catch (error) {
    return failedAttempt(error);
  }
}

/** Asks for the change, reads it back, and says what is known. */
function useTradingChange(wantPaused: boolean, onDone: () => void) {
  const queryClient = useQueryClient();
  const [state, setState] = useState<TradingStep>({ step: "ask" });

  const settle = async (sent: Attempt) => {
    const read = await attempt(fetchTradingPause);
    await queryClient.invalidateQueries({ queryKey: tradingPauseKey });
    const outcome = outcomeOf(wantPaused, sent, read);
    if (outcome.kind === "done") onDone();
    else setState(outcome.kind === "refused" ? { step: "refused", message: outcome.message } : { step: "unknown", why: outcome.why });
  };

  return {
    state,
    change: async () => {
      setState({ step: "sending" });
      await settle(await attempt(wantPaused ? pauseTrading : resumeTrading));
    },
    check: async () => {
      setState({ step: "sending" });
      const read = await attempt(fetchTradingPause);
      await queryClient.invalidateQueries({ queryKey: tradingPauseKey });
      if (read.kind !== "answered") setState({ step: "unknown", why: read.kind === "silent" ? "no-answer" : "not-read" });
      else if (read.paused === wantPaused) onDone();
      else {
        setState({
          step: "refused",
          message: wantPaused ? "it says your trading is not paused." : "it says your trading is still paused.",
        });
      }
    },
  };
}

function PauseDialog({ onClose }: { onClose: () => void }) {
  const env = useSession((s) => s.session?.environment ?? null);
  const openPositions = useTradingPause().data?.open_positions ?? null;
  const { state, change, check } = useTradingChange(true, onClose);
  return (
    <Sheet onClose={onClose} busy={state.step === "sending"}>
      <PausePanel
        Title={DialogTitle}
        env={env}
        state={state}
        openPositions={openPositions}
        onPause={() => void change()}
        onCheck={() => void check()}
        onClose={onClose}
      />
    </Sheet>
  );
}

function ResumeDialog({ onClose }: { onClose: () => void }) {
  const env = useSession((s) => s.session?.environment ?? null);
  const refusal = useTradingRefusal();
  const pause = useTradingPause().data;
  const { state, change, check } = useTradingChange(false, onClose);
  return (
    <Sheet onClose={onClose} busy={state.step === "sending"}>
      <ResumePanel
        Title={DialogTitle}
        env={env}
        state={state}
        waitingTrades={pause?.waiting_trades ?? null}
        waitingEntries={pause?.waiting_entries ?? null}
        refusal={refusal}
        onResume={() => void change()}
        onCheck={() => void check()}
        onClose={onClose}
      />
    </Sheet>
  );
}

function HaltDialog({ onClose }: { onClose: () => void }) {
  const env = useSession((s) => s.session?.environment ?? null);
  const guard = useOrderGuard().data;
  const pause = useTradingPause().data;
  const queryClient = useQueryClient();
  const close = () => {
    onClose();
    void queryClient.invalidateQueries({ queryKey: orderGuardKey });
  };
  return (
    <Sheet onClose={close}>
      <HaltPanel
        Title={DialogTitle}
        env={env}
        halt={guard?.halt ?? null}
        openPositions={pause?.open_positions ?? null}
        waitingTrades={pause?.waiting_trades ?? null}
        waitingEntries={pause?.waiting_entries ?? null}
        onClose={close}
      />
    </Sheet>
  );
}

export function TradingDialogs({ open, onClose }: { open: TradingDialogKind | null; onClose: () => void }) {
  if (open === "pause") return <PauseDialog onClose={onClose} />;
  if (open === "resume") return <ResumeDialog onClose={onClose} />;
  if (open === "halt") return <HaltDialog onClose={onClose} />;
  return null;
}
