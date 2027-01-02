"use client";

// What every signed-in page reads of trading: the platform's halt. The app shows
// it and decides nothing from it.

import { useQuery } from "@tanstack/react-query";
import { fetchOrderGuard } from "@/lib/api";

export const orderGuardKey = ["order-guard"] as const;

export function useOrderGuard() {
  return useQuery({ queryKey: orderGuardKey, queryFn: () => fetchOrderGuard() });
}
