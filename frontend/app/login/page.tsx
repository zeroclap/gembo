"use client";

import { useState } from "react";
import { useQuery } from "@tanstack/react-query";
import { SignInView, type SignInEnvironment } from "@/components/frame/sign-in-view";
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
  const where: SignInEnvironment = environment.isSuccess
    ? { kind: "known", env: environment.data }
    : environment.isError
      ? { kind: "unknown" }
      : { kind: "asking" };

  const [error, setError] = useState<string | null>(null);
  const [loading, setLoading] = useState(false);

  async function handleSubmit(email: string, password: string): Promise<boolean> {
    setError(null);
    setLoading(true);
    try {
      // The session gate moves the app on once the API has said who is signed in.
      await signIn(email, password);
      return true;
    } catch (err) {
      if (err instanceof SessionError && err.kind === "refused") {
        setError(`${err.message}. Open the app at the address its API was given.`);
      } else {
        setError(err instanceof Error ? err.message : "Sign-in failed");
      }
      setLoading(false);
      return false;
    }
  }

  return (
    <SignInView
      environment={where}
      notice={ended ? WHY_SIGNED_OUT[ended] : null}
      error={error}
      loading={loading}
      onSubmit={handleSubmit}
    />
  );
}
