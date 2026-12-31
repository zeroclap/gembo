"use client";

import Link from "next/link";
import { useParams } from "next/navigation";
import { useQuery } from "@tanstack/react-query";
import { LeavingTiming, RecentPayments } from "@/components/arbitrage/funding-timing";
import { StatusBadge } from "@/components/arbitrage/shared";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { ApiRequestError, fetchPosition } from "@/lib/api";
import { dealHref, opportunityHref } from "@/lib/links";

export default function PositionPage() {
  const { id } = useParams<{ id: string }>();
  const position = useQuery({ queryKey: ["position", id], queryFn: () => fetchPosition(id), retry: false });
  const found = position.data;

  return (
    <main className="mx-auto w-full max-w-3xl overflow-auto p-4 md:p-6">
      <Card>
        <CardHeader><CardTitle><h1>{found ? `Position · ${found.symbol}` : "Position"}</h1></CardTitle></CardHeader>
        <CardContent className="space-y-3 text-sm">
          {position.isPending && <p role="status">Loading position…</p>}
          {position.isError && <p role="alert">
            {position.error instanceof ApiRequestError && position.error.status === 404 ? "Position not found." : "Could not load this position."}
          </p>}
          {found && (
            <>
              <StatusBadge status={found.status} />
              <p className="break-all font-mono">{found.id}</p>
              <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1">
                <dt>Long venue</dt><dd>{found.long_exchange_id}</dd>
                <dt>Short venue</dt><dd>{found.short_exchange_id}</dd>
                <dt>Requested size</dt><dd>{found.requested_size} ({found.size_type})</dd>
              </dl>
              {found.funding_timing && (
                <LeavingTiming
                  timing={found.funding_timing}
                  longExchange={found.long_exchange_id}
                  shortExchange={found.short_exchange_id}
                />
              )}
              <RecentPayments recent={found.recent_payments} />
              <div className="flex flex-wrap gap-4">
                <Link className="underline" href={opportunityHref({
                  symbol: found.symbol, longExchange: found.long_exchange_id, shortExchange: found.short_exchange_id,
                })}>View opportunity</Link>
                {found.deal_id && <Link className="underline" href={dealHref(found.deal_id)}>View deal</Link>}
              </div>
            </>
          )}
        </CardContent>
      </Card>
    </main>
  );
}
