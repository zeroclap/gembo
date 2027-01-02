"use client";

// The frame of every signed-in page (issue #396, part 3): the bar, the bands,
// the page and, on a phone, the tabs.

import { useState } from "react";
import { cn } from "@/lib/utils";
import { Bands } from "./bands";
import { PhoneHeader, PhoneTabs } from "./phone-bar";
import { TopBar } from "./top-bar";
import { TradingDialogs, type TradingDialogKind } from "./trading-dialogs";
import { useIsPhone } from "./use-is-phone";

export function AppFrame({ children }: { children: React.ReactNode }) {
  const phone = useIsPhone();
  const [dialog, setDialog] = useState<TradingDialogKind | null>(null);
  const onPause = () => setDialog("pause");
  const onResume = () => setDialog("resume");

  return (
    <>
      {phone ? <PhoneHeader onPause={onPause} onResume={onResume} /> : <TopBar onPause={onPause} onResume={onResume} />}
      <Bands onResume={onResume} onDetails={() => setDialog("halt")} />
      <div className={cn("flex min-h-0 flex-1 flex-col", phone && "pb-14")}>{children}</div>
      {phone && <PhoneTabs />}
      <TradingDialogs open={dialog} onClose={() => setDialog(null)} />
    </>
  );
}
