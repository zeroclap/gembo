"use client";

import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { EnvironmentBadge } from "@/components/identity";
import { SessionError, fetchEnvironment, signIn, useSession, type SessionEnd } from "@/lib/session";

/** What the operator is told when the app is here because a session is over. */
const WHY_SIGNED_OUT: Record<SessionEnd, string> = {
  "signed-out": "You signed out.",
  expired: "Your session expired. Sign in again to continue.",
  ended: "Your session was ended: you signed out in another place, or every session of this user was ended. Sign in again to continue.",
};

export default function LoginPage() {
  const ended = useSession((s) => s.ended);

  // Where the password is about to go, as the API says it, before there is a
  // session to say it. The app never works it out from the address it was opened at.
  const environment = useQuery({
    queryKey: ["environment"],
    queryFn: fetchEnvironment,
    retry: false,
  });

  const [email, setEmail] = useState("");
  const [password, setPassword] = useState("");
  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);

  async function handleSubmit(e: React.FormEvent) {
    e.preventDefault();
    setError(null);
    setLoading(true);
    try {
      // The session gate moves the app on once the API has said who is signed in.
      await signIn(email, password);
      setPassword("");
    } catch (err) {
      if (err instanceof SessionError && err.kind === "refused") {
        setError(`${err.message}. Open the app at the address its API was given.`);
      } else {
        setError(err instanceof Error ? err.message : "Sign-in failed");
      }
      setLoading(false);
    }
  }

  return (
    <div className="flex flex-1 items-center justify-center px-4">
      <div className="w-full max-w-sm space-y-6">
        <div className="space-y-1 text-center">
          <h1 className="text-2xl font-semibold tracking-tight">Gembo</h1>
          <p className="flex items-center justify-center gap-2 text-sm text-muted-foreground">
            Sign in to
            {environment.isSuccess ? (
              <EnvironmentBadge env={environment.data} />
            ) : environment.isError ? (
              <span data-testid="environment" data-environment="unknown" className="text-destructive">
                an API that did not say where it is
              </span>
            ) : (
              <span className="text-muted-foreground">…</span>
            )}
          </p>
        </div>

        {ended && (
          <p role="status" data-testid="signed-out-reason" className="rounded-md border bg-muted/50 px-3 py-2 text-xs">
            {WHY_SIGNED_OUT[ended]}
          </p>
        )}

        <form onSubmit={handleSubmit} className="space-y-4">
          <div className="space-y-1.5">
            <Label htmlFor="email">Email</Label>
            <Input
              id="email"
              type="email"
              autoComplete="email"
              required
              value={email}
              onChange={(e) => setEmail(e.target.value)}
              placeholder="you@example.com"
            />
          </div>

          <div className="space-y-1.5">
            <Label htmlFor="password">Password</Label>
            <Input
              id="password"
              type="password"
              autoComplete="current-password"
              required
              value={password}
              onChange={(e) => setPassword(e.target.value)}
              placeholder="••••••••"
            />
          </div>

          {error && (
            <p role="alert" className="text-sm text-destructive">
              {error}
            </p>
          )}

          <Button type="submit" className="w-full" disabled={loading}>
            {loading ? "Signing in…" : "Sign in"}
          </Button>
        </form>
      </div>
    </div>
  );
}
