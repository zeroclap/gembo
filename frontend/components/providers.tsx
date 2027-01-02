"use client";

import { QueryClient, QueryClientProvider, useQueryClient } from "@tanstack/react-query";
import { setNonce } from "get-nonce";
import { ThemeProvider } from "next-themes";
import { useEffect, useState } from "react";
import { TooltipProvider } from "@/components/ui/tooltip";
import { ApiRequestError, SessionChangedError } from "@/lib/api";
import { useSession } from "@/lib/session";

/** A request that was refused, or dropped with the session it was for, is not
 * asked again; one that failed for another reason is, a few times. */
function retryAfter(failures: number, error: unknown): boolean {
  if (error instanceof SessionChangedError) return false;
  if (error instanceof ApiRequestError && (error.status === 401 || error.status === 403)) return false;
  return failures < 3;
}

/**
 * Empties the query cache when the session changes (issue #275): what was read
 * for one person is never shown to the next, and a read still in flight is
 * cancelled, not waited for. A session that is only renewed changes nothing.
 */
function SessionBridge() {
  const queryClient = useQueryClient();
  useEffect(
    () =>
      useSession.subscribe((state, prev) => {
        if (state.generation === prev.generation) return;
        void queryClient.cancelQueries();
        queryClient.clear();
      }),
    [queryClient],
  );
  return null;
}

export function Providers({ children, nonce }: { children: React.ReactNode; nonce?: string }) {
  // A dialog of the UI kit adds a style element to lock the page's scroll. This
  // gives it the nonce of the request, which the Content Security Policy asks of
  // every style (lib/csp.ts).
  if (nonce && typeof document !== "undefined") setNonce(nonce);

  const [queryClient] = useState(
    () =>
      new QueryClient({
        defaultOptions: {
          queries: {
            staleTime: 10 * 1000,
            refetchInterval: 15 * 1000,
            retry: retryAfter,
          },
        },
      })
  );

  return (
    <ThemeProvider attribute="class" defaultTheme="system" enableSystem nonce={nonce}>
      <TooltipProvider>
        <QueryClientProvider client={queryClient}>
          <SessionBridge />
          {children}
        </QueryClientProvider>
      </TooltipProvider>
    </ThemeProvider>
  );
}
