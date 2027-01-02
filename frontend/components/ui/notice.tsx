// A boxed message inside a page or a dialog (issue #396, part 3): a warning,
// such as a request Gembo refused, or a plain note.

import { cn } from "@/lib/utils";

export function Notice({
  tone = "warning",
  role,
  testId,
  className,
  children,
}: {
  tone?: "warning" | "plain";
  role?: "status" | "alert";
  testId?: string;
  className?: string;
  children: React.ReactNode;
}) {
  return (
    <div
      role={role}
      data-testid={testId}
      className={cn(
        "rounded-md px-3 py-2.5",
        tone === "warning" ? "bg-warning-back text-warning" : "bg-field text-foreground",
        className,
      )}
    >
      {children}
    </div>
  );
}
