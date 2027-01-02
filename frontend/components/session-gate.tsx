"use client";

import { Fragment, useEffect, useRef } from "react";
import { usePathname, useRouter } from "next/navigation";
import { AppFrame } from "@/components/frame/app-frame";
import { CannotCheckSession, CheckingSession } from "@/components/frame/session-states";
import { refreshSession, useSession, watchSession } from "@/lib/session";

const PUBLIC_PATHS = ["/login"];
// The gallery of the shared components, which only a development or test build
// has (next.config.ts): it shows nothing of anyone's and needs no session.
const ALWAYS_SHOWN = /^\/gallery(\/|$)/;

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
  const pathname = usePathname();
  if (ALWAYS_SHOWN.test(pathname)) return <div className="flex min-h-0 flex-1 flex-col">{children}</div>;
  return <Gate pathname={pathname}>{children}</Gate>;
}

function Gate({ pathname, children }: { pathname: string; children: React.ReactNode }) {
  const status = useSession((s) => s.status);
  const ended = useSession((s) => s.ended);
  const returnTo = useRef<string | null>(null);
  const generation = useSession((s) => s.generation);
  const router = useRouter();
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

  if (status === "loading") return <CheckingSession />;

  if (status === "unavailable") return <CannotCheckSession onRetry={() => void refreshSession()} />;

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
    <AppFrame key={generation}>{children}</AppFrame>
  );
}
