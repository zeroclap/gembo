"use client";

import Link from "next/link";
import { usePathname } from "next/navigation";
import { useSession } from "@/lib/session";
import { cn } from "@/lib/utils";
import { AccountMenu } from "./account-menu";
import { EnvironmentTag } from "./env-tag";
import { ASSETS, TRADE, isUnder } from "./nav";
import { PauseButton } from "./pause-button";

function NavLink({ page, pathname, className }: { page: typeof TRADE; pathname: string; className?: string }) {
  const current = isUnder(pathname, page.under);
  return (
    <Link
      href={page.href}
      aria-current={current ? "page" : undefined}
      className={cn("text-[13.5px]", current ? "font-semibold text-action-text" : "hover:text-action-text", className)}
    >
      {page.label}
    </Link>
  );
}

export function TopBar({ onPause, onResume }: { onPause: () => void; onResume: () => void }) {
  const pathname = usePathname();
  const env = useSession((s) => s.session?.environment ?? null);
  return (
    <header className="sticky top-0 z-40 flex h-14 shrink-0 items-center gap-6 border-b border-line bg-background px-6">
      <span className="text-[19px] font-bold tracking-[-0.03em]">Gembo</span>
      <nav aria-label="Main" className="flex flex-1 items-center justify-between gap-6">
        <NavLink page={TRADE} pathname={pathname} />
        <NavLink page={ASSETS} pathname={pathname} />
      </nav>
      <div className="flex min-w-0 items-center gap-6">
        <PauseButton onPause={onPause} onResume={onResume} />
        <EnvironmentTag env={env} />
        <AccountMenu />
      </div>
    </header>
  );
}
