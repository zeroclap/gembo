// A coin's icon: its first letter in a dot of its colour (issue #396, part 3).
// It is drawn here, since nothing on a page is loaded from another site. The
// symbol is written beside it, so the dot is decoration for a screen reader.

import { cn } from "@/lib/utils";

const COLOURS: Record<string, string> = {
  BTC: "bg-[#e58a12] text-[#1a1206]",
  ETH: "bg-[#4f66cf] text-white",
  LINK: "bg-[#2f5bd0] text-white",
  SOL: "bg-[#7b4fd9] text-white",
  SUI: "bg-[#1f73cc] text-white",
};

const OTHER = "bg-quiet text-background";

const SIZES = {
  sm: "size-5 text-[9px]",
  md: "size-7 text-xs",
} as const;

export function CoinIcon({ coin, size = "sm", className }: { coin: string; size?: keyof typeof SIZES; className?: string }) {
  const name = coin.toUpperCase();
  return (
    <span
      aria-hidden="true"
      data-coin={name}
      className={cn(
        "inline-flex shrink-0 items-center justify-center rounded-full font-bold leading-none dark:ring-1 dark:ring-white/15",
        SIZES[size],
        COLOURS[name] ?? OTHER,
        className,
      )}
    >
      {name.charAt(0)}
    </span>
  );
}
