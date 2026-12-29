"use client";

import { useId, useRef, useState, type FormEvent } from "react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { AccountDialog } from "@/components/account/account-dialog";
import { createExchangeCredential, updateExchangeCredential, ApiRequestError } from "@/lib/api";
import { sessionGeneration } from "@/lib/session";
import { EXCHANGE_META, type ExchangeId } from "@/lib/account-store";
import type { ExchangeCredential, UpsertExchangeCredentialRequest } from "@/lib/wire";

interface CredentialDialogProps {
  exchange: ExchangeId;
  credential?: ExchangeCredential;
  onClose: () => void;
  onSaved: () => Promise<void>;
}

export function CredentialDialog({ exchange, credential, onClose, onSaved }: CredentialDialogProps) {
  const titleId = useId();
  const keyId = useId();
  const secretId = useId();
  const passphraseId = useId();
  const defaultId = useId();
  const key = useRef<HTMLInputElement>(null);
  const secret = useRef<HTMLInputElement>(null);
  const passphrase = useRef<HTMLInputElement>(null);
  const [rotate, setRotate] = useState(false);
  const [saving, setSaving] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const exchangeName = EXCHANGE_META[exchange].label;
  const enterKey = !credential || rotate;
  const { hasPassphrase, keyLabel = "API key", secretLabel = "API secret", keyHelp } = EXCHANGE_META[exchange];

  async function submit(event: FormEvent<HTMLFormElement>) {
    event.preventDefault();
    if (saving) return;
    const generation = sessionGeneration();
    const fields = new FormData(event.currentTarget);
    const request: UpsertExchangeCredentialRequest = {
      exchange_id: exchange,
      title: String(fields.get("title") ?? "").trim(),
      is_default: fields.has("default"),
    };
    if (enterKey) {
      // Read the password fields only at submit. Clear them before the request
      // starts, and keep the request out of the query/mutation cache.
      request.api_key = key.current?.value.trim() ?? "";
      request.api_secret = secret.current?.value.trim() ?? "";
      request.passphrase = passphrase.current?.value.trim();
      for (const field of [key.current, secret.current, passphrase.current]) {
        if (field) field.value = "";
      }
    }

    setError(null);
    setSaving(true);
    try {
      if (credential) await updateExchangeCredential(credential.id, request);
      else await createExchangeCredential(request);
      if (generation !== sessionGeneration()) return;
      await onSaved();
      if (generation === sessionGeneration()) onClose();
    } catch (failure) {
      if (generation !== sessionGeneration()) return;
      const invalid = failure instanceof ApiRequestError && failure.code === "invalid_credential";
      const message = invalid ? "Gembo refused these credential details." : "Could not confirm the credential was saved.";
      setError(enterKey ? `${message} Re-enter the key details to try again.` : message);
    } finally {
      if (generation === sessionGeneration()) setSaving(false);
    }
  }

  return (
    <AccountDialog
      title={`${credential ? "Edit" : "Add"} ${exchangeName} credential`}
      description={credential
        ? "Update the title or default, or enter replacement key details."
        : "Enter the exchange account’s API credentials."}
      onCancel={() => { if (!saving) onClose(); }}
    >
      <form onSubmit={submit} autoComplete="off" className="space-y-4">
        <div className="space-y-1">
          <Label htmlFor={titleId}>Title</Label>
          <Input id={titleId} name="title" defaultValue={credential?.title} required disabled={saving} />
        </div>
        <div className="flex items-center gap-2">
          <input id={defaultId} name="default" type="checkbox" defaultChecked={credential?.is_default} disabled={saving} />
          <Label htmlFor={defaultId}>Set as default for {exchangeName}</Label>
        </div>
        {credential && (
          <Button type="button" variant="outline" aria-expanded={rotate} disabled={saving} onClick={() => setRotate(!rotate)}>
            {rotate ? "Keep existing key" : "Rotate key"}
          </Button>
        )}
        {enterKey && (
          <div className="space-y-3">
            {keyHelp && <p className="text-sm text-muted-foreground">{keyHelp}</p>}
            <div className="space-y-1">
              <Label htmlFor={keyId}>{keyLabel}</Label>
              <Input id={keyId} ref={key} type="password" autoComplete="off" required disabled={saving} />
            </div>
            <div className="space-y-1">
              <Label htmlFor={secretId}>{secretLabel}</Label>
              <Input id={secretId} ref={secret} type="password" autoComplete="off" required disabled={saving} />
            </div>
            {hasPassphrase && (
              <div className="space-y-1">
                <Label htmlFor={passphraseId}>Passphrase</Label>
                <Input id={passphraseId} ref={passphrase} type="password" autoComplete="off" required disabled={saving} />
              </div>
            )}
          </div>
        )}
        {error && <p role="alert" className="text-sm text-destructive">{error}</p>}
        <div className="flex justify-end gap-2">
          <Button type="button" variant="outline" onClick={onClose} disabled={saving}>Cancel</Button>
          <Button type="submit" disabled={saving}>
            {saving ? "Saving…" : credential ? "Save changes" : "Add credential"}
          </Button>
        </div>
      </form>
    </AccountDialog>
  );
}
