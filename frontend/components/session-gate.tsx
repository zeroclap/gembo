"use client";

import { Fragment, useEffect, useRef } from "react";
import { usePathname, useRouter } from "next/navigation";
import { Button } from "@/components/ui/button";
import { AppHeader } from "@/components/app-header";
import { MobileIdentityBar } from "@/components/identity";
import { refreshSession, useSession, watchSession } from "@/lib/session";

const PUBLIC_PATHS = ["/login"];

/**
 * Shows the app only to a session that stands (issue #275), and keeps it
 * honest about the rest:
 *
 *   - Nothing of the app is shown until the API has said who is signed in.
 *   - A session that ended (401) takes the operator to the sign-in, saying why.
 *   - A session that cannot be checked (503, or no answer) is not an ended one:
 *     the screens stay, with a notice that what they show is not verified, and
 *     the check is repeated. With nothing shown yet, the notice is the screen.
 *   - Whoever or wherever the app is signed in changes, the screens are built
 *     again from nothing (the generation is their key), so no component keeps
 *     what the last session put in it.
 */
export function SessionGate({ children }: { children: React.ReactNode }) {
  const status = useSession((s) => s.status);
  const ended = useSession((s) => s.ended);
  const returnTo = useRef<string | null>(null);
  const generation = useSession((s) => s.generation);
  const unverified = useSession((s) => s.unverified);
  const router = useRouter();
  const pathname = usePathname();
  const isPublic = PUBLIC_PATHS.includes(pathname);

  useEffect(() => watchSession(), []);

  useEffect(() => {
    if (status === "signed-out" && !isPublic) {
      // Only carry an incoming link through the initial sign-in. A link from
      // the previous operator must never be shown after ending their session.
      if (!ended && (/^\/(positions|deals)\/[^/]+$/.test(pathname) ||
          (pathname === "/arbitrage" && window.location.search))) {
        returnTo.current = pathname + window.location.search;
      }
      router.replace("/login");
    }
    if (status === "signed-in" && isPublic) {
      const destination = returnTo.current ?? "/dashboard";
      returnTo.current = null;
      router.replace(destination);
    }
  }, [status, isPublic, pathname, ended, router]);

  if (status === "loading") {
    return (
      <p role="status" className="m-auto text-sm text-muted-foreground">
        Checking your session…
      </p>
    );
  }

  if (status === "unavailable") {
    return (
      <div role="alert" className="m-auto flex max-w-sm flex-col items-center gap-3 px-4 text-center">
        <h1 className="text-sm font-semibold">Gembo cannot check your session</h1>
        <p className="text-xs text-muted-foreground">
          The API did not answer, or could not say whether you are signed in. Nothing is shown until it does, and the
          check is repeated.
        </p>
        <Button size="sm" variant="outline" onClick={() => void refreshSession()}>
          Try again
        </Button>
      </div>
    );
  }

  // Redirecting: render nothing of the screen that is being left.
  if ((status === "signed-out" && !isPublic) || (status === "signed-in" && isPublic)) return null;

  if (status === "signed-out") {
    return (
      <div className="flex-1 min-h-0 flex flex-col">
        <Fragment key={generation}>{children}</Fragment>
      </div>
    );
  }

  return (
    <>
      <AppHeader />
      <MobileIdentityBar />
      {unverified && (
        <div
          role="alert"
          data-testid="session-unverified"
          className="border-b border-amber-500/40 bg-amber-500/10 px-4 py-1.5 text-center text-xs text-amber-700 dark:text-amber-300"
        >
          Gembo cannot check your session right now, so what is shown may be out of date. Trying again…
        </div>
      )}
      <div className="flex-1 min-h-0 flex flex-col pb-14 md:pb-0">
        <Fragment key={generation}>{children}</Fragment>
      </div>
    </>
  );
}
