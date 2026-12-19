"use client";

import { useState } from "react";
import { Button } from "@/components/ui/button";
import {
  Card,
  CardContent,
  CardDescription,
  CardHeader,
  CardTitle,
} from "@/components/ui/card";
import { EnvironmentBadge } from "@/components/identity";
import { signOut, useSession } from "@/lib/session";

/**
 * Who the app is signed in as, to which environment and until when, as the API
 * says (issue #275), and the two ways to end the session: this one, or every
 * session of the user on every machine (a leaked cookie, a machine that is lost).
 * When the API cannot say that it ended them they are still standing, and the
 * operator is told so.
 */
export function SessionSection() {
  const session = useSession((s) => s.session);
  const [error, setError] = useState<string | null>(null);
  const [busy, setBusy] = useState(false);
  const [confirming, setConfirming] = useState(false);

  async function end(everywhere: boolean) {
    setError(null);
    setBusy(true);
    setConfirming(false);
    try {
      await signOut(everywhere);
    } catch (err) {
      setError(err instanceof Error ? err.message : "Signing out failed. You are still signed in.");
      setBusy(false);
    }
  }

  if (!session) return null;

  return (
    <Card>
      <CardHeader>
        <CardTitle>Session</CardTitle>
        <CardDescription>Where you are signed in, and until when.</CardDescription>
      </CardHeader>
      <CardContent className="flex flex-col gap-3">
        <dl className="flex flex-col gap-2 text-xs">
          <div className="flex items-center gap-2">
            <dt className="w-24 shrink-0 text-muted-foreground">Environment</dt>
            <dd>
              <EnvironmentBadge env={session.environment} />
            </dd>
          </div>
          <div className="flex items-center gap-2">
            <dt className="w-24 shrink-0 text-muted-foreground">Signed in as</dt>
            <dd className="font-medium" data-testid="session-user">
              {session.user.email}
            </dd>
          </div>
          <div className="flex items-center gap-2">
            <dt className="w-24 shrink-0 text-muted-foreground">Expires</dt>
            <dd data-testid="session-expiry">{new Date(session.expires_at).toLocaleString()}</dd>
          </div>
        </dl>

        {error && (
          <p role="alert" className="text-xs text-destructive">
            {error}
          </p>
        )}

        {confirming ? (
          // Asked inline: a dialog of the UI kit injects a style without the
          // nonce of the request, which the Content Security Policy refuses.
          <div role="alertdialog" aria-label="Sign out everywhere" className="flex flex-col gap-2 rounded-md border p-3">
            <p className="text-xs font-medium">Sign out everywhere?</p>
            <p className="text-xs text-muted-foreground">
              This ends every session of {session.user.email} in {session.environment.toUpperCase()}, on every machine
              and in every browser, including this one. Anything signed in with a token, such as the gembo command
              line, has to sign in again.
            </p>
            <div className="flex gap-2">
              <Button size="sm" disabled={busy} onClick={() => void end(true)}>
                Confirm: sign out everywhere
              </Button>
              <Button size="sm" variant="outline" onClick={() => setConfirming(false)}>
                Cancel
              </Button>
            </div>
          </div>
        ) : (
          <div className="flex flex-wrap gap-2">
            <Button size="sm" variant="outline" disabled={busy} onClick={() => void end(false)}>
              Sign out
            </Button>
            <Button size="sm" variant="outline" disabled={busy} onClick={() => setConfirming(true)}>
              Sign out everywhere
            </Button>
          </div>
        )}
      </CardContent>
    </Card>
  );
}
