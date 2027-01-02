"use client";

// Who is signed in, what the session may do, the theme and the ways to end the
// session (issue #396, part 3): a menu of the top bar, and the menu of a phone.

import Link from "next/link";
import { useState } from "react";
import { useTheme } from "next-themes";
import { ChevronDown, User } from "lucide-react";
import { Button } from "@/components/ui/button";
import { Popover, PopoverContent, PopoverTrigger } from "@/components/ui/popover";
import { Segmented } from "@/components/ui/segmented";
import { signOut, useSession } from "@/lib/session";
import { formatWhen } from "@/lib/time-text";
import { ACCOUNT } from "./nav";

const THEMES = [
  { value: "system", label: "System" },
  { value: "light", label: "Light" },
  { value: "dark", label: "Dark" },
] as const;

type Theme = (typeof THEMES)[number]["value"];

const ITEM = "flex w-full items-center rounded-sm py-1.5 text-left text-sm hover:text-action-text";

export function AccountMenuContent({ onNavigate }: { onNavigate: () => void }) {
  const session = useSession((s) => s.session);
  const { theme, setTheme } = useTheme();
  const [busy, setBusy] = useState(false);
  const [confirming, setConfirming] = useState(false);
  const [error, setError] = useState<string | null>(null);

  if (!session) return null;
  const trade = session.permissions?.trade;
  // The API's reason, set as a sentence.
  const reason = trade?.message ?? "The API did not say that this session may trade";

  // The API ends the session first. If it cannot say that it did, the user is
  // still signed in and is told so.
  async function end(everywhere: boolean) {
    setError(null);
    setBusy(true);
    setConfirming(false);
    try {
      await signOut(everywhere);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Signing out failed. You are still signed in.");
      setBusy(false);
    }
  }

  return (
    <div className="flex flex-col gap-3 text-[13px]/5">
      <div>
        <p className="break-all font-semibold">{session.user.email}</p>
        <p className="text-quiet">
          Signed in to {session.environment.toUpperCase()} until {formatWhen(session.expires_at)}
        </p>
      </div>

      <div className="rounded-md bg-field px-3 py-2.5">
        <div className="flex justify-between gap-3">
          <span>Orders from the browser</span>
          <strong data-testid="browser-orders">{trade?.allowed ? "On" : "Off"}</strong>
        </div>
        <p className="text-quiet">
          {trade?.allowed ? "Set on this server." : `${reason.charAt(0).toUpperCase()}${reason.slice(1)}.`}
        </p>
      </div>

      <div className="border-t border-line pt-2">
        <Link href={ACCOUNT.href} onClick={onNavigate} className={ITEM}>
          {ACCOUNT.label}
        </Link>
      </div>

      <div className="flex flex-col gap-1.5 border-t border-line pt-3">
        <p className="text-quiet">Theme</p>
        <Segmented<Theme> label="Theme" value={(theme ?? "system") as Theme} options={THEMES} onChange={setTheme} />
      </div>

      <div className="border-t border-line pt-2">
        <button type="button" className={ITEM} disabled={busy} onClick={() => void end(false)}>
          Sign out
        </button>
        {confirming ? (
          // Asked inside the menu: nothing is ended by the first button.
          <div role="alertdialog" aria-label="Sign out everywhere" className="flex flex-col gap-2 rounded-md bg-field p-3">
            <p className="font-semibold">Sign out everywhere?</p>
            <p className="text-quiet">
              This ends every session of {session.user.email} in {session.environment.toUpperCase()}, on every machine
              and in every browser, including this one. Anything signed in with a token, such as the gembo command line,
              has to sign in again.
            </p>
            <div className="flex flex-wrap gap-2">
              <Button size="sm" disabled={busy} onClick={() => void end(true)}>
                Confirm: sign out everywhere
              </Button>
              <Button size="sm" variant="outline" onClick={() => setConfirming(false)}>
                Cancel
              </Button>
            </div>
          </div>
        ) : (
          <button type="button" className={ITEM} disabled={busy} onClick={() => setConfirming(true)}>
            Sign out everywhere
          </button>
        )}
        {error && (
          <p role="alert" className="pt-1 text-loss">
            {error}
          </p>
        )}
      </div>
    </div>
  );
}

export function AccountMenu() {
  const email = useSession((s) => s.session?.user.email ?? null);
  const [open, setOpen] = useState(false);
  return (
    <Popover open={open} onOpenChange={setOpen}>
      <PopoverTrigger asChild>
        <Button
          type="button"
          variant="ghost"
          size="pill"
          data-testid="account-menu"
          aria-label={`Account menu for ${email}`}
          className="min-w-0 font-normal text-quiet"
        >
          <User className="text-foreground" />
          <span data-testid="signed-in-as" className="max-w-[16rem] truncate">
            {email}
          </span>
          <ChevronDown />
        </Button>
      </PopoverTrigger>
      <PopoverContent align="end" sideOffset={10} aria-label="Account menu" className="w-80 gap-0 rounded-xl p-5">
        <AccountMenuContent onNavigate={() => setOpen(false)} />
      </PopoverContent>
    </Popover>
  );
}
