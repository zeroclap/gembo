"use client";

// "Pause trading", on every signed-in page (issue #398): it stops the user's own
// trading and nobody else's. It works whatever else cannot be read, since it
// only stops something.

import { Button } from "@/components/ui/button";
import { cn } from "@/lib/utils";
import { useTradingPause } from "./trading-state";

function PauseIcon() {
  return (
    <svg aria-hidden="true" viewBox="0 0 20 20" fill="none" stroke="currentColor" strokeWidth="1.6" strokeLinecap="round">
      <path d="M7 5v10M13 5v10" />
    </svg>
  );
}

interface PauseButtonViewProps {
  paused: boolean;
  /** On a phone, where there is no room for the whole label. */
  compact?: boolean;
  onClick: () => void;
}

export function PauseButtonView({ paused, compact = false, onClick }: PauseButtonViewProps) {
  return (
    <Button
      type="button"
      variant="outline"
      size="pill"
      data-testid="pause-button"
      aria-label={paused ? "Paused: resume trading" : undefined}
      onClick={onClick}
      className={cn(paused && "border-warning bg-warning-back text-warning hover:bg-warning-back")}
    >
      <PauseIcon />
      {paused ? "Paused" : compact ? "Pause" : "Pause trading"}
    </Button>
  );
}

export function PauseButton({ compact, onPause, onResume }: { compact?: boolean; onPause: () => void; onResume: () => void }) {
  const paused = Boolean(useTradingPause().data?.paused_at);
  return <PauseButtonView paused={paused} compact={compact} onClick={paused ? onResume : onPause} />;
}
