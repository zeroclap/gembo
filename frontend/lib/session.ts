// The browser's session (issue #275, task 4 of epic #270).
//
// The session is a cookie that the API sets and that no script on the page can
// read (HttpOnly): the app holds no token, in memory, in storage or anywhere. It
// asks the API who it is signed in as (GET /v1/auth/session), and the API says
// who, in which environment and until when. Everything here follows from that:
//
//   - There is one place where the session changes, `apply`. Whoever the app is
//     signed in as, or whichever environment it is signed in to, changing means a
//     different person's data may be about to arrive, so `apply` cancels what is
//     in flight, forgets what the app holds of the last session, and bumps
//     `generation`, which the screens use as a key: they are built again, and
//     what a component held in its state goes with them. A session that is
//     merely renewed (the same user in the same environment) changes none of it.
//   - The app tells an ended session (401: it expired, it was signed out
//     elsewhere, or the user was removed) from one it cannot check (503, or no
//     answer at all). The first signs the operator out. The second does not: the
//     screens stay, say that the session could not be verified, and ask again.
//   - Another tab's sign-in, sign-out or logout everywhere reaches this one
//     through a BroadcastChannel, and a check on a timer, on return to the tab
//     and on coming back online finds out what no message could (an expiry, a
//     revocation from another machine).
//
// The browser decides nothing here: the API says whether a session stands.

import { create } from "zustand";
import { reconcileClientState } from "@/lib/client-state";
import type { ApiResponse, Env, Health, LoginRequest, Session } from "@/lib/wire";

const SESSION_URL = "/api/v1/auth/session";

/** Why the app is signed out, when it was signed in a moment ago. */
export type SessionEnd =
  /** The operator signed out, here or in another tab. */
  | "signed-out"
  /** The session reached the time the API gave for its end. */
  | "expired"
  /** The API refused a session that had not expired: it was signed out elsewhere,
   * every session of the user was ended, or the user is gone. */
  | "ended";

export interface SessionState {
  /** loading: not asked yet. unavailable: the first answer could not be had. */
  status: "loading" | "signed-in" | "signed-out" | "unavailable";
  /** Who, where and until when. Set while signed in. */
  session: Session | null;
  /** True while signed in and the last check of the session got no answer, so
   * what is on the screen cannot be said to belong to a session that stands. */
  unverified: boolean;
  /** True when that check got no answer of Gembo's API at all. */
  unreachable: boolean;
  /** When the API last answered who is signed in, by the clock of this machine. */
  answeredAt: number | null;
  /** Why the app is signed out, until the next sign-in. */
  ended: SessionEnd | null;
  /** The environment the API says it is, which the sign-in screen shows before
   * there is a session to say it. */
  environment: Env | null;
  /** Changes whenever who or where the app is signed in changes. */
  generation: number;
}

export const useSession = create<SessionState>()(() => ({
  status: "loading",
  session: null,
  unverified: false,
  unreachable: false,
  answeredAt: null,
  ended: null,
  environment: null,
  generation: 0,
}));

/** The person and the place a session is for. A renewal keeps it. */
function identityOf(session: Session | null): string | null {
  return session ? `${session.environment}:${session.user.id}` : null;
}

// What in flight belongs to the session of the moment. A request that is made
// with its signal is cancelled when the session changes, and one that was not
// stopped in time is dropped by the generation it started in (lib/api.ts).
let controller = new AbortController();

/** The signal of the current session: every request of the app carries it. */
export function sessionSignal(): AbortSignal {
  return controller.signal;
}

/** The generation of the session, read outside React. */
export function sessionGeneration(): number {
  return useSession.getState().generation;
}

/**
 * Changes the session, in the one place it is changed. Who or where changing
 * (including signing in and out) cancels what is in flight and bumps the
 * generation, which builds the screens again. Whatever the app keeps in the
 * browser by earlier versions is removed (client-state.ts), and transient
 * storage is cleared on a change of identity.
 */
function apply(next: { session: Session | null; ended?: SessionEnd | null }) {
  const prev = useSession.getState();
  const identity = identityOf(next.session);
  const changed = identityOf(prev.session) !== identity;
  if (changed) {
    controller.abort();
    controller = new AbortController();
  }
  reconcileClientState(changed || identity === null);
  useSession.setState({
    status: next.session ? "signed-in" : "signed-out",
    session: next.session,
    unverified: false,
    unreachable: false,
    answeredAt: next.session ? Date.now() : null,
    ended: next.session ? null : (next.ended ?? null),
    environment: next.session ? next.session.environment : prev.environment,
    generation: changed ? prev.generation + 1 : prev.generation,
  });
}

/** Why a session that stood is gone: it ran out, or something ended it. */
function endOf(prev: Session | null): SessionEnd | null {
  if (!prev) return null;
  return Date.now() >= Date.parse(prev.expires_at) ? "expired" : "ended";
}

/**
 * Why this session may not send an order, in the API's words, or null when it may
 * (issue #396). A screen says it and offers no order; the API refuses one whatever
 * a screen offered. A session that does not say is not taken as one that may.
 */
export function useTradingRefusal(): string | null {
  return useSession((s) => {
    const trade = s.session?.permissions?.trade;
    if (trade?.allowed) return null;
    return trade?.message ?? "The API did not say that this session may trade.";
  });
}

// ---- asking the API -----------------------------------------------------------

/** Reads a reply to its end without keeping it: the browser holds a request open
 * until its body is read, which would leave one in flight for every reply that
 * the app answers by its status alone. */
async function drain(res: Response) {
  try {
    await res.arrayBuffer();
  } catch {
    // The body is not wanted.
  }
}

type Answer =
  | { kind: "session"; session: Session }
  | { kind: "none" } // 401: there is no session, or it ended
  // 503, or no answer: nothing is known. answered says that Gembo's API gave the
  // reply, and not that nothing did.
  | { kind: "unavailable"; answered: boolean };

async function ask(): Promise<Answer> {
  try {
    const res = await fetch(SESSION_URL, { cache: "no-store" });
    if (res.status === 401) {
      await drain(res);
      return { kind: "none" };
    }
    if (!res.ok) return { kind: "unavailable", answered: await fromTheAPI(res) };
    const body = (await res.json()) as ApiResponse<Session | null>;
    if (body.error || !body.data) return { kind: "unavailable", answered: true };
    return { kind: "session", session: body.data };
  } catch {
    return { kind: "unavailable", answered: false };
  }
}

/** Whether a reply is the API's own: one of the app's server, which forwards to
 * it, says nothing of it when the API is not there. */
async function fromTheAPI(res: Response): Promise<boolean> {
  try {
    return Boolean(((await res.json()) as ApiResponse<unknown>).error?.code);
  } catch {
    return false;
  }
}

let checking: Promise<void> | null = null;

/** Asks the API whether the session stands, and applies what it says. */
export function refreshSession(): Promise<void> {
  // One question at a time: a tab that came back, a timer and a message from
  // another tab can all ask at once.
  checking ??= (async () => {
    const asked = sessionGeneration();
    const answer = await ask();
    // Whatever changed the session while this was asked has newer news.
    if (sessionGeneration() !== asked) return;
    const state = useSession.getState();
    if (answer.kind === "session") {
      apply({ session: answer.session });
    } else if (answer.kind === "none") {
      if (state.status === "signed-out") return;
      apply({ session: null, ended: endOf(state.session) });
    } else if (state.status === "signed-in") {
      useSession.setState({ unverified: true, unreachable: !answer.answered });
    } else if (state.status === "loading") {
      useSession.setState({ status: "unavailable" });
    }
  })().finally(() => {
    checking = null;
  });
  return checking;
}

/** What a failed sign-in or sign-out says to the operator. */
export class SessionError extends Error {
  constructor(
    message: string,
    /** invalid: the credentials are wrong. refused: the API will not take this
     * origin. unavailable: nothing could be told. */
    readonly kind: "invalid" | "refused" | "unavailable",
  ) {
    super(message);
    this.name = "SessionError";
  }
}

async function errorOf(res: Response): Promise<string> {
  try {
    const body = (await res.json()) as ApiResponse<unknown>;
    return body.error?.message ?? `${res.status} ${res.statusText}`;
  } catch {
    return `${res.status} ${res.statusText}`;
  }
}

/** Signs in with an email and a password. The reply holds no token: the API has
 * put the session in a cookie. */
export async function signIn(email: string, password: string): Promise<void> {
  const body: LoginRequest = { email, password };
  let res: Response;
  try {
    res = await fetch(SESSION_URL, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify(body),
      cache: "no-store",
    });
  } catch {
    throw new SessionError("Gembo's API could not be reached.", "unavailable");
  }
  if (res.status === 401 || res.status === 400) throw new SessionError(await errorOf(res), "invalid");
  if (res.status === 403) throw new SessionError(await errorOf(res), "refused");
  if (!res.ok) throw new SessionError(await errorOf(res), "unavailable");

  const reply = (await res.json()) as ApiResponse<Session | null>;
  if (reply.error || !reply.data) throw new SessionError(reply.error?.message ?? "Sign-in failed.", "unavailable");
  apply({ session: reply.data });
  tell("changed");
}

/**
 * Ends the session at the API, and then here: this one, or every session of the
 * user, on every machine. When the API cannot say that it did, the session is
 * still standing and the app stays signed in, and says so.
 */
export async function signOut(everywhere = false): Promise<void> {
  let res: Response;
  try {
    res = await fetch(`/api/v1/auth/${everywhere ? "logout-all" : "logout"}`, {
      method: "POST",
      cache: "no-store",
    });
  } catch {
    throw new SessionError("Gembo's API could not be reached: you are still signed in.", "unavailable");
  }
  // A 401 means there was no session left to end.
  if (res.status !== 401 && !res.ok) {
    throw new SessionError(`${await errorOf(res)} You are still signed in.`, "unavailable");
  }
  await drain(res);
  apply({ session: null, ended: "signed-out" });
  tell("changed");
}

/** A request of the app got a 401: the session is over. */
export function reportUnauthorized() {
  const state = useSession.getState();
  if (state.status !== "signed-in") return;
  apply({ session: null, ended: endOf(state.session) });
  tell("changed");
}

/** A request of the app was answered 503 by the session check: whether the
 * session stands is not known. */
export function reportUnavailable() {
  if (useSession.getState().status === "signed-in") useSession.setState({ unverified: true, unreachable: false });
}

// ---- keeping up ---------------------------------------------------------------

/** How often a standing session is asked about, and how often one that could not
 * be checked. A request that gets a 401 does not wait for either. */
const CHECK_EVERY = 30_000;
const RETRY_EVERY = 5_000;

const CHANNEL = "gembo-session";

let channel: BroadcastChannel | null = null;

function tell(message: "changed") {
  channel?.postMessage(message);
}

/**
 * Starts keeping the session current: asks now, then on a timer, when the tab is
 * shown or the machine comes back online, at the time the session ends, and when
 * another tab says it signed in or out. It returns what stops it.
 */
export function watchSession(): () => void {
  let stopped = false;
  let timer: ReturnType<typeof setTimeout> | undefined;
  let expiry: ReturnType<typeof setTimeout> | undefined;

  const schedule = () => {
    clearTimeout(timer);
    const { status, unverified } = useSession.getState();
    const wait = status === "unavailable" || unverified ? RETRY_EVERY : CHECK_EVERY;
    timer = setTimeout(() => {
      void tick();
    }, wait);
  };
  const tick = async () => {
    if (stopped) return;
    // A hidden tab asks when it is shown, which is soon enough: nothing in it is
    // being read.
    if (document.visibilityState === "visible") await refreshSession();
    if (!stopped) schedule();
  };
  const now = () => {
    clearTimeout(timer);
    void tick();
  };

  // When the session runs out by itself, ask at that moment, so that the screen
  // does not wait for the next check.
  const unsubscribe = useSession.subscribe((state, prev) => {
    if (state.session?.expires_at === prev.session?.expires_at) return;
    clearTimeout(expiry);
    if (!state.session) return;
    const left = Date.parse(state.session.expires_at) - Date.now();
    if (Number.isFinite(left)) expiry = setTimeout(() => void refreshSession(), Math.max(left, 0) + 250);
  });

  if (typeof BroadcastChannel !== "undefined") {
    channel = new BroadcastChannel(CHANNEL);
    channel.onmessage = () => void refreshSession();
  }
  const onVisible = () => {
    if (document.visibilityState === "visible") now();
  };
  document.addEventListener("visibilitychange", onVisible);
  window.addEventListener("online", now);
  window.addEventListener("focus", now);

  void refreshSession().then(() => {
    if (!stopped) schedule();
  });

  return () => {
    stopped = true;
    clearTimeout(timer);
    clearTimeout(expiry);
    unsubscribe();
    document.removeEventListener("visibilitychange", onVisible);
    window.removeEventListener("online", now);
    window.removeEventListener("focus", now);
    channel?.close();
    channel = null;
  };
}

// ---- health -------------------------------------------------------------------

/** Where the API says it is, before there is a session to say it: GET /v1/health
 * needs none. The sign-in screen shows it, so that an operator knows which
 * environment a password is about to be typed into. */
export async function fetchEnvironment(): Promise<Env> {
  const res = await fetch("/api/v1/health", { cache: "no-store" });
  if (!res.ok) {
    await drain(res);
    throw new Error(`health: ${res.status}`);
  }
  const body = (await res.json()) as ApiResponse<Health>;
  return body.data.environment;
}
