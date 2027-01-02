// Which environment the API says it is (issue #275), as a small tag. The app
// never works it out from its own address, since the same address can be put in
// front of any API. Production is solid, so that it cannot be missed.

import { cn } from "@/lib/utils";
import type { Env } from "@/lib/wire";

const STYLE: Record<Env, string> = {
  prod: "bg-[#111513] text-white dark:bg-foreground dark:text-background",
  ci: "bg-field text-quiet",
  dev: "bg-field text-quiet",
};

/** null is an API that has not said where it is. */
export function EnvironmentTag({ env, className }: { env: Env | null; className?: string }) {
  const label = env ? env.toUpperCase() : "NOT STATED";
  return (
    <span
      data-testid="environment"
      data-environment={env ?? "unknown"}
      aria-label={`Environment: ${label}`}
      role="img"
      className={cn(
        "inline-flex items-center rounded-sm px-1.5 py-px text-[11px] font-semibold leading-4 tracking-wide",
        env ? STYLE[env] : "bg-warning-back text-warning",
        className,
      )}
    >
      {label}
    </span>
  );
}
