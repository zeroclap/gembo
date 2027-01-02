"use client";

// The sign-in screen (issue #396, part 3), apart from what it asks.

import { useState } from "react";
import { Button } from "@/components/ui/button";
import { Input } from "@/components/ui/input";
import { Label } from "@/components/ui/label";
import { Notice } from "@/components/ui/notice";
import type { Env } from "@/lib/wire";
import { EnvironmentTag } from "./env-tag";

/** Where the API says it is. */
export type SignInEnvironment = { kind: "asking" } | { kind: "known"; env: Env } | { kind: "unknown" };

interface SignInViewProps {
  environment: SignInEnvironment;
  /** Why the app is here, when a session is over. */
  notice: string | null;
  error: string | null;
  loading: boolean;
  /** True when it signed in, which clears the password. */
  onSubmit: (email: string, password: string) => Promise<boolean>;
}

export function SignInView({ environment, notice, error, loading, onSubmit }: SignInViewProps) {
  const [email, setEmail] = useState("");
  const [password, setPassword] = useState("");

  async function handleSubmit(e: React.FormEvent) {
    e.preventDefault();
    if (await onSubmit(email, password)) setPassword("");
  }

  return (
    <div className="flex flex-1 flex-col">
      <header className="flex h-14 shrink-0 items-center border-b border-line px-4 md:px-6">
        <span className="text-[19px] font-bold tracking-[-0.03em]">Gembo</span>
      </header>
      <main className="mx-auto flex w-full max-w-[360px] flex-col gap-4 px-4 pt-16 text-[13px]/5">
        <div className="flex flex-col gap-1">
          <h1 className="text-[22px] font-bold leading-7">Sign in</h1>
          {environment.kind === "unknown" ? (
            <p data-testid="environment" data-environment="unknown" className="text-warning">
              The server did not say where it is.
            </p>
          ) : (
            <p className="flex items-center gap-2 text-quiet">
              Your password goes to
              {environment.kind === "known" ? <EnvironmentTag env={environment.env} /> : <span>…</span>}
            </p>
          )}
        </div>

        {notice && (
          <Notice tone="plain" role="status" testId="signed-out-reason">
            {notice}
          </Notice>
        )}

        <form onSubmit={(e) => void handleSubmit(e)} className="flex flex-col gap-3">
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="email">Email</Label>
            <Input
              id="email"
              type="email"
              autoComplete="email"
              required
              className="h-10 text-sm"
              value={email}
              onChange={(e) => setEmail(e.target.value)}
            />
          </div>
          <div className="flex flex-col gap-1.5">
            <Label htmlFor="password">Password</Label>
            <Input
              id="password"
              type="password"
              autoComplete="current-password"
              required
              className="h-10 text-sm"
              value={password}
              onChange={(e) => setPassword(e.target.value)}
            />
          </div>

          {error && (
            <p role="alert" className="text-loss">
              {error}
            </p>
          )}

          <Button type="submit" size="main" className="mt-1 w-full" disabled={loading}>
            {loading ? "Signing in…" : "Sign in"}
          </Button>
        </form>
      </main>
    </div>
  );
}
