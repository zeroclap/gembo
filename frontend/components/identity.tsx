"use client";

import { cn } from "@/lib/utils";
import { useSession } from "@/lib/session";
import type { Env } from "@/lib/wire";

// Where the operator is and who they are, on every screen (issue #275). The word
// is the one the API gave: the app never works out the environment from its own
// address, since the same address can be put in front of any API.

const ENVIRONMENT_STYLE: Record<Env, string> = {
  prod: "bg-red-600 text-white",
  ci: "bg-amber-500 text-black",
  dev: "bg-emerald-600 text-white",
};

/** The environment of the API, as a badge. null is an API that has not said. */
export function EnvironmentBadge({ env, className }: { env: Env | null; className?: string }) {
  const label = env ? env.toUpperCase() : "UNKNOWN";
  return (
    <span
      data-testid="environment"
      data-environment={env ?? "unknown"}
      aria-label={`Environment: ${label}`}
      className={cn(
        "inline-flex items-center rounded px-1.5 py-0.5 text-[0.625rem] font-semibold leading-none tracking-wide",
        env ? ENVIRONMENT_STYLE[env] : "bg-muted text-muted-foreground",
        className,
      )}
    >
      {label}
    </span>
  );
}

/** The environment and the user a session is for. */
export function IdentityChip({ className }: { className?: string }) {
  const session = useSession((s) => s.session);
  if (!session) return null;
  return (
    <div className={cn("flex min-w-0 items-center gap-2", className)}>
      <EnvironmentBadge env={session.environment} />
      <span data-testid="signed-in-as" className="truncate text-xs text-muted-foreground" title={session.user.email}>
        {session.user.email}
      </span>
    </div>
  );
}

/** The same on a screen too narrow for the top bar, which the navigation leaves
 * to the bottom of the screen. */
export function MobileIdentityBar() {
  return (
    <div className="md:hidden sticky top-0 z-50 flex h-8 items-center border-b bg-background/95 px-4 backdrop-blur-sm">
      <IdentityChip />
    </div>
  );
}
