"use client";

import { useState } from "react";
import { create } from "zustand";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { Button } from "@/components/ui/button";
import { Badge } from "@/components/ui/badge";
import { Card, CardContent, CardHeader, CardTitle } from "@/components/ui/card";
import { AccountDialog } from "@/components/account/account-dialog";
import {
  ApiRequestError, deleteExchangeCredential, exchangeCredentialsKey, fetchExchangeCredentials,
} from "@/lib/api";
import { EXCHANGE_META, EXCHANGES, type ExchangeId } from "@/lib/account-store";
import { sessionGeneration, useSession } from "@/lib/session";
import type { ExchangeCredential } from "@/lib/wire";
import { CredentialDialog } from "@/components/account/credential-dialog";

const useCredentialRemoval = create<{ pending: boolean; unknown: ExchangeCredential | null }>()(() => ({
  pending: false,
  unknown: null,
}));
useSession.subscribe((next, prev) => {
  if (next.generation !== prev.generation) useCredentialRemoval.setState({ pending: false, unknown: null });
});

export function ExchangeCredentialsSection() {
  const client = useQueryClient();
  const credentials = useQuery({
    queryKey: exchangeCredentialsKey,
    queryFn: fetchExchangeCredentials,
    refetchOnMount: "always",
    retry: false,
  });
  const [dialog, setDialog] = useState<{ exchange: ExchangeId; credential?: ExchangeCredential } | null>(null);
  const { pending, unknown } = useCredentialRemoval();
  const [confirming, setConfirming] = useState<ExchangeCredential | null>(null);
  const [notice, setNotice] = useState<{ text: string; error?: boolean } | null>(null);

  async function refresh() {
    await Promise.all([
      client.invalidateQueries({ queryKey: exchangeCredentialsKey }),
      client.invalidateQueries({ queryKey: ["balances"] }),
    ]);
  }

  async function remove(credential: ExchangeCredential) {
    const current = useCredentialRemoval.getState();
    if (current.pending || current.unknown) return;
    const generation = sessionGeneration();
    useCredentialRemoval.setState({ pending: true });
    setNotice(null);
    try {
      await deleteExchangeCredential(credential.id);
      if (generation !== sessionGeneration()) return;
      client.setQueryData<ExchangeCredential[]>(exchangeCredentialsKey, (items) =>
        items?.filter((item) => item.id !== credential.id)
      );
      setNotice({ text: `${credential.title} was removed.` });
      await refresh();
    } catch (error) {
      if (generation !== sessionGeneration()) return;
      if (error instanceof ApiRequestError && error.code === "credential_in_use") {
        setNotice({ text: "This credential is used by a position and cannot be removed.", error: true });
      } else if (error instanceof ApiRequestError && error.status === 403) {
        setNotice({ text: "Gembo refused to remove this credential.", error: true });
      } else {
        useCredentialRemoval.setState({ unknown: credential });
      }
    } finally {
      if (generation === sessionGeneration()) useCredentialRemoval.setState({ pending: false });
    }
  }

  async function checkRemoval() {
    if (!unknown || useCredentialRemoval.getState().pending) return;
    const generation = sessionGeneration();
    useCredentialRemoval.setState({ pending: true });
    try {
      const result = await credentials.refetch();
      if (generation !== sessionGeneration() || !result.isSuccess) return;
      const present = result.data.some((item) => item.id === unknown.id);
      setNotice({ text: present ? `${unknown.title} is still listed.` : `${unknown.title} is no longer listed.` });
      useCredentialRemoval.setState({ unknown: null });
      await client.invalidateQueries({ queryKey: ["balances"] });
    } finally {
      if (generation === sessionGeneration()) useCredentialRemoval.setState({ pending: false });
    }
  }

  return (
    <Card>
      <CardHeader><CardTitle>Exchange credentials</CardTitle></CardHeader>
      <CardContent className="space-y-4">
        {credentials.isPending && <p role="status">Loading credentials…</p>}
        {credentials.isError && (
          <div className="flex items-center gap-2">
            <p role="alert">Could not load credentials.</p>
            <Button size="sm" variant="outline" onClick={() => void credentials.refetch()}>Refresh credentials</Button>
          </div>
        )}
        {notice && <p role={notice.error ? "alert" : "status"} className="text-sm">{notice.text}</p>}
        {unknown && (
          <div className="flex flex-wrap items-center gap-2 rounded-md border p-3 text-sm">
            <p role="alert">Removal status unknown for {unknown.title}.</p>
            <Button size="sm" variant="outline" disabled={pending} onClick={() => void checkRemoval()}>Check again</Button>
          </div>
        )}
        {credentials.data && EXCHANGES.map((exchange) => {
          const label = EXCHANGE_META[exchange].label;
          const items = credentials.data.filter((item) => item.exchange_id === exchange);
          return (
            <section key={exchange} aria-label={label} className="space-y-2 border-b pb-3 last:border-0">
              <div className="flex items-center justify-between gap-2">
                <h3 className="text-sm font-semibold">{label}</h3>
                <Button size="sm" variant="outline" disabled={pending || !!unknown} onClick={() => setDialog({ exchange })}>
                  Add {label} credential
                </Button>
              </div>
              {items.length === 0 && <p className="text-sm text-muted-foreground">No credentials added.</p>}
              {items.map((credential) => (
                <div key={credential.id} className="flex flex-wrap items-center gap-2 rounded-md bg-muted/40 p-2 text-sm">
                  <span>{credential.title}</span>
                  <span className="font-mono text-muted-foreground">{credential.api_key}</span>
                  {credential.is_default && <Badge variant="secondary">Default</Badge>}
                  <div className="ml-auto flex gap-1">
                    <Button size="sm" variant="ghost" aria-label={`Edit ${credential.title}`} disabled={pending || !!unknown}
                      onClick={() => setDialog({ exchange, credential })}>
                      Edit
                    </Button>
                    <Button size="sm" variant="ghost" aria-label={`Remove ${credential.title}`} disabled={pending || !!unknown}
                      onClick={() => setConfirming(credential)}>
                      Remove
                    </Button>
                  </div>
                </div>
              ))}
            </section>
          );
        })}
      </CardContent>
      {confirming && (
        <AccountDialog
          confirm
          title="Remove credential?"
          description={`Remove ${confirming.title} from ${confirming.exchange_id}?`}
          onCancel={() => setConfirming(null)}
        >
          <div className="flex justify-end gap-2">
            <Button variant="outline" onClick={() => setConfirming(null)}>Cancel</Button>
            <Button variant="destructive" onClick={() => {
              setConfirming(null);
              void remove(confirming);
            }}>Remove</Button>
          </div>
        </AccountDialog>
      )}
      {dialog && (
        <CredentialDialog
          {...dialog}
          onClose={() => setDialog(null)}
          onSaved={async () => {
            setNotice({ text: "Credential saved." });
            await refresh();
          }}
        />
      )}
    </Card>
  );
}
