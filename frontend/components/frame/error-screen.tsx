"use client";

import Link from "next/link";
import { Button } from "@/components/ui/button";
import { PageMessage } from "@/components/ui/page-message";

/** The id the server logged the error under, when it has one. */
function referenceOf(error: unknown): string | null {
  if (error && typeof error === "object" && "digest" in error && typeof error.digest === "string") return error.digest;
  return null;
}

export function ErrorScreen({ error, onRetry }: { error: unknown; onRetry: () => void }) {
  const reference = referenceOf(error);
  return (
    <PageMessage title="This page stopped working" role="alert">
      <p>The rest of Gembo is still running.</p>
      <p className="text-quiet">If you had just confirmed something, look at your open positions before you do it again.</p>
      {reference && <p className="text-xs text-quiet">Reference {reference}</p>}
      <div className="flex flex-wrap justify-center gap-2.5">
        <Button size="main" onClick={onRetry}>
          Load again
        </Button>
        <Button size="main" variant="secondary" asChild>
          <Link href="/dashboard">Go to Assets</Link>
        </Button>
      </div>
    </PageMessage>
  );
}
