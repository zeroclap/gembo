// A band across the top of every page, under the top bar (issue #396, part 3):
// the platform's halt, your own pause, or a warning that what you see may not be
// what is.

import { cn } from "@/lib/utils";

export function Band({
  tone,
  role = "status",
  testId,
  children,
}: {
  tone: "plain" | "warning";
  role?: "status" | "alert";
  testId: string;
  children: React.ReactNode;
}) {
  return (
    <div
      role={role}
      data-testid={testId}
      className={cn(
        "flex flex-wrap items-baseline gap-x-2 gap-y-0.5 border-b border-line px-4 py-2.5 md:px-6",
        tone === "warning" ? "bg-warning-back text-warning" : "bg-field text-foreground",
      )}
    >
      {children}
    </div>
  );
}
