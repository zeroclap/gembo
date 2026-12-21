"use client";

import Link from "next/link";
import { useParams } from "next/navigation";
import { useQuery } from "@tanstack/react-query";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { ApiRequestError, fetchDeal } from "@/lib/api";
import { positionHref } from "@/lib/links";

export default function DealPage() {
  const { id } = useParams<{ id: string }>();
  const trace = useQuery({ queryKey: ["deal", id], queryFn: () => fetchDeal(id), retry: false });
  const deal = trace.data?.deal;

  return (
    <main className="mx-auto w-full max-w-3xl overflow-auto p-4 md:p-6">
      <Card>
        <CardHeader><CardTitle><h1>Deal</h1></CardTitle></CardHeader>
        <CardContent className="space-y-3 text-sm">
          {trace.isPending && <p role="status">Loading deal…</p>}
          {trace.isError && <p role="alert">
            {trace.error instanceof ApiRequestError && trace.error.status === 404 ? "Deal not found." : "Could not load this deal."}
          </p>}
          {deal && (
            <>
              <p className="break-all font-mono">{deal.id}</p>
              <dl className="grid grid-cols-[auto_1fr] gap-x-4 gap-y-1">
                <dt>State</dt><dd className="capitalize">{deal.state}</dd>
                <dt>Strategy</dt><dd className="capitalize">{deal.strategy}</dd>
                <dt>Opportunity</dt><dd className="break-all">{deal.opportunity_key}</dd>
              </dl>
              {deal.position_id && <Link className="underline" href={positionHref(deal.position_id)}>View position</Link>}
            </>
          )}
        </CardContent>
      </Card>
    </main>
  );
}
