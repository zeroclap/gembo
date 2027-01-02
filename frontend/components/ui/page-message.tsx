// A page that is one message (issue #396, part 3): nothing here yet, no such
// page, a page that stopped working, or a session that cannot be checked.

import { cn } from "@/lib/utils";

export function PageMessage({
  title,
  role,
  className,
  children,
}: {
  title: string;
  role?: "alert";
  className?: string;
  children?: React.ReactNode;
}) {
  return (
    <div role={role} className={cn("m-auto flex max-w-md flex-col items-center gap-3 px-6 py-16 text-center", className)}>
      <h1 className="text-[22px] font-bold leading-7">{title}</h1>
      {children}
    </div>
  );
}
