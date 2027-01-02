"use client";

// The frame of every signed-in page (issue #396, part 3): the bar, the bands,
// the page and, on a phone, the tabs.

import { useState } from "react";
import { cn } from "@/lib/utils";
import { Bands } from "./bands";
import { PhoneHeader, PhoneTabs } from "./phone-bar";
import { TopBar } from "./top-bar";
import { HaltDialog } from "./trading-dialogs";
import { useIsPhone } from "./use-is-phone";

export function AppFrame({ children }: { children: React.ReactNode }) {
  const phone = useIsPhone();
  const [haltDetails, setHaltDetails] = useState(false);

  return (
    <>
      {phone ? <PhoneHeader /> : <TopBar />}
      <Bands onDetails={() => setHaltDetails(true)} />
      <div className={cn("flex min-h-0 flex-1 flex-col", phone && "pb-14")}>{children}</div>
      {phone && <PhoneTabs />}
      {haltDetails && <HaltDialog onClose={() => setHaltDetails(false)} />}
    </>
  );
}
