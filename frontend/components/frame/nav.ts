// The pages the frame leads to. The menu shows only what exists.

import { ArrowLeftRight, Wallet } from "lucide-react";

export const TRADE = { label: "Trade", href: "/arbitrage", icon: ArrowLeftRight, under: ["/arbitrage", "/positions", "/deals"] };
export const ASSETS = { label: "Assets", href: "/dashboard", icon: Wallet, under: ["/dashboard"] };
export const NAV = [TRADE, ASSETS];
export const ACCOUNT = { label: "Exchanges and keys", href: "/account" };

export function isUnder(pathname: string, prefixes: readonly string[]): boolean {
  return prefixes.some((prefix) => pathname === prefix || pathname.startsWith(`${prefix}/`));
}

/** What a phone's header calls the page. */
export function pageTitle(pathname: string): string {
  if (isUnder(pathname, ["/positions"])) return "Position";
  if (isUnder(pathname, ["/deals"])) return "Deal";
  if (isUnder(pathname, [ACCOUNT.href])) return ACCOUNT.label;
  return NAV.find((page) => isUnder(pathname, page.under))?.label ?? "Gembo";
}
