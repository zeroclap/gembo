"use client";

// What every signed-in page reads of trading: the platform's halt and the user's
// own pause. The app shows them and decides nothing from them.

import { useQuery } from "@tanstack/react-query";
import { fetchOrderGuard, fetchTradingPause } from "@/lib/api";

export const orderGuardKey = ["order-guard"] as const;
export const tradingPauseKey = ["trading-pause"] as const;

export function useOrderGuard() {
  return useQuery({ queryKey: orderGuardKey, queryFn: () => fetchOrderGuard() });
}

export function useTradingPause() {
  return useQuery({ queryKey: tradingPauseKey, queryFn: () => fetchTradingPause() });
}
