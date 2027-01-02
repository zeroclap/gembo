// The one component every figure is shown with (issue #396, part 3). A figure
// is loading, known, old, not known, or not available, and a zero is a known
// figure that reads zero. What is not known is a dash with its reason, never a
// zero. The text comes from the API and is formatted as text
// (lib/decimal-text.ts): the browser does no arithmetic with it.

import { Skeleton } from "@/components/ui/skeleton";
import {
  formatCompactMoney,
  formatDecimal,
  formatMoney,
  formatPercent,
  type Shown,
} from "@/lib/decimal-text";
import { cn } from "@/lib/utils";

/** What is known of a figure. */
export type FigureValue =
  | { state: "loading" }
  /** text is the API's; a null one is a figure that is not known. */
  | { state: "known"; text: string | null | undefined }
  /** A figure that is no longer current: how old, as "42 s old". */
  | { state: "old"; text: string | null | undefined; age: string }
  | { state: "unknown"; reason?: string }
  /** There is no such figure here, which is not the same as not knowing it. */
  | { state: "unavailable"; reason?: string };

export type FigureFormat =
  | { kind: "money"; places?: number; signed?: boolean }
  | { kind: "compact-money" }
  | { kind: "percent"; places?: number; signed?: boolean }
  | { kind: "amount"; places?: number; unit?: string; signed?: boolean };

function shownAs(text: string | null | undefined, format: FigureFormat): Shown | null {
  switch (format.kind) {
    case "money":
      return formatMoney(text, { places: format.places ?? 2, signed: format.signed });
    case "compact-money":
      return formatCompactMoney(text);
    case "percent":
      return formatPercent(text, { places: format.places ?? 2, signed: format.signed });
    case "amount":
      return formatDecimal(text, {
        places: format.places,
        signed: format.signed,
        suffix: format.unit ? ` ${format.unit}` : "",
      });
  }
}

interface FigureProps {
  value: FigureValue;
  format: FigureFormat;
  /** Colour it as a result: gain above zero, loss below. */
  toned?: boolean;
  className?: string;
}

/** A figure in the state it is in. */
export function Figure({ value, format, toned = false, className }: FigureProps) {
  if (value.state === "loading") {
    return (
      <span data-figure="loading" className={cn("inline-block w-16 align-middle", className)}>
        <Skeleton />
        <span className="sr-only">Loading</span>
      </span>
    );
  }
  if (value.state === "unavailable") {
    return (
      <span data-figure="unavailable" className={cn("text-quiet", className)}>
        Not available
        {value.reason && <span className="ml-1.5 text-xs">{value.reason}</span>}
      </span>
    );
  }

  const shown = value.state === "unknown" ? null : shownAs(value.text, format);
  if (!shown) {
    const reason = value.state === "unknown" ? value.reason : undefined;
    return (
      <span data-figure="unknown" className={cn("text-quiet", className)}>
        <span aria-hidden="true">—</span>
        <span className="sr-only">Not known</span>
        {reason && <span className="ml-1.5 text-xs">{reason}</span>}
      </span>
    );
  }

  const old = value.state === "old";
  return (
    <span data-figure={old ? "old" : "known"} className={className}>
      <span
        className={cn(
          "font-semibold",
          old && "font-normal text-quiet",
          !old && toned && shown.sign > 0 && "text-gain",
          !old && toned && shown.sign < 0 && "text-loss",
        )}
      >
        {shown.text}
      </span>
      {old && <span className="ml-1.5 text-xs text-warning">{value.age}</span>}
    </span>
  );
}
