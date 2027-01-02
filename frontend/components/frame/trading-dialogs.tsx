"use client";

// The dialog of the platform's halt: in the middle of the screen, and a sheet
// from the bottom of a phone's.

import { useQueryClient } from "@tanstack/react-query";
import { Dialog, DialogContent, DialogTitle } from "@/components/ui/dialog";
import { useSession } from "@/lib/session";
import { HaltPanel } from "./trading-panels";
import { orderGuardKey, useOrderGuard } from "./trading-state";

export function HaltDialog({ onClose }: { onClose: () => void }) {
  const env = useSession((s) => s.session?.environment ?? null);
  const guard = useOrderGuard().data;
  const queryClient = useQueryClient();
  const close = () => {
    onClose();
    void queryClient.invalidateQueries({ queryKey: orderGuardKey });
  };
  return (
    <Dialog open onOpenChange={(open) => !open && close()}>
      <DialogContent
        showCloseButton={false}
        aria-describedby={undefined}
        className="p-6 sm:max-w-[440px] max-sm:top-auto max-sm:bottom-0 max-sm:max-w-full max-sm:translate-y-0 max-sm:rounded-b-none"
      >
        <HaltPanel
          Title={DialogTitle}
          env={env}
          halt={guard?.halt ?? null}
          openPositions={guard?.open_positions ?? null}
          waitingTrades={guard?.waiting_trades ?? null}
          waitingEntries={guard?.waiting_entries ?? null}
          onClose={close}
        />
      </DialogContent>
    </Dialog>
  );
}
