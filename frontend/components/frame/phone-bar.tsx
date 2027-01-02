"use client";

// The frame of a phone (issue #396, part 3): the page's name, who and where, and
// the pause, at the top; the pages at the bottom; and everything else in a menu.

import Link from "next/link";
import { usePathname } from "next/navigation";
import { useState } from "react";
import { Menu, X } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Dialog, DialogClose, DialogContent, DialogTitle, DialogTrigger } from "@/components/ui/dialog";
import { useSession } from "@/lib/session";
import { cn } from "@/lib/utils";
import { AccountMenuContent } from "./account-menu";
import { EnvironmentTag } from "./env-tag";
import { NAV, isUnder, pageTitle } from "./nav";
import { PauseButton } from "./pause-button";

export function PhoneHeader({ onPause, onResume }: { onPause: () => void; onResume: () => void }) {
  const pathname = usePathname();
  const session = useSession((s) => s.session);
  const [menu, setMenu] = useState(false);
  const leaveMenu = (then: () => void) => () => {
    setMenu(false);
    then();
  };

  return (
    <header className="sticky top-0 z-40 flex shrink-0 items-center gap-3 border-b border-line bg-background px-4 py-2.5">
      <div className="min-w-0 flex-1">
        <p className="truncate text-[19px] font-bold leading-6">{pageTitle(pathname)}</p>
        <div className="flex items-center gap-1.5">
          <EnvironmentTag env={session?.environment ?? null} />
          <span data-testid="signed-in-as" className="truncate text-xs text-quiet">
            {session?.user.email}
          </span>
        </div>
      </div>
      <PauseButton compact onPause={onPause} onResume={onResume} />
      <Dialog open={menu} onOpenChange={setMenu}>
        <DialogTrigger asChild>
          <Button type="button" variant="ghost" size="icon-lg" aria-label="Menu">
            <Menu className="size-5" />
          </Button>
        </DialogTrigger>
        <DialogContent
          showCloseButton={false}
          aria-describedby={undefined}
          className="top-0 left-0 h-dvh max-h-dvh w-full max-w-full translate-x-0 translate-y-0 content-start gap-4 rounded-none p-4 sm:max-w-full"
        >
          <div className="flex items-center gap-3">
            <DialogTitle className="flex-1 text-[19px] font-bold">Menu</DialogTitle>
            <PauseButton compact onPause={leaveMenu(onPause)} onResume={leaveMenu(onResume)} />
            <DialogClose asChild>
              <Button type="button" variant="ghost" size="icon-lg" aria-label="Close menu">
                <X className="size-5" />
              </Button>
            </DialogClose>
          </div>
          <AccountMenuContent onNavigate={() => setMenu(false)} />
        </DialogContent>
      </Dialog>
    </header>
  );
}

export function PhoneTabs() {
  const pathname = usePathname();
  return (
    <nav aria-label="Main" className="fixed inset-x-0 bottom-0 z-40 grid grid-cols-2 border-t border-line bg-background">
      {NAV.map((page) => {
        const current = isUnder(pathname, page.under);
        const Icon = page.icon;
        return (
          <Link
            key={page.href}
            href={page.href}
            aria-current={current ? "page" : undefined}
            className={cn(
              "flex h-14 flex-col items-center justify-center gap-0.5 text-[11px]",
              current ? "font-bold text-action-text" : "text-quiet",
            )}
          >
            <Icon aria-hidden="true" className="size-5" />
            {page.label}
          </Link>
        );
      })}
    </nav>
  );
}
