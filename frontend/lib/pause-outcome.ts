// What is known after asking the API to pause, or to resume, the user's own
// trading and reading it back (issues #396 and #398). The app says done only
// when a read says so; anything else is a refusal, or not known.

/** What came of one request. */
export type Attempt =
  /** Answered: whether trading is paused, as the API says. */
  | { kind: "answered"; paused: boolean }
  /** The API answered with an error. certain: nothing was changed (a 4xx). */
  | { kind: "refused"; message: string; certain: boolean }
  /** No answer: the request may or may not have been done. */
  | { kind: "silent" };

export type Outcome =
  | { kind: "done" }
  | { kind: "refused"; message: string }
  | { kind: "unknown"; why: "no-answer" | "not-read" };

/** The attempt that an error of the API client stands for. */
export function failedAttempt(error: unknown): Attempt {
  if (error && typeof error === "object" && "status" in error && typeof error.status === "number") {
    const message = error instanceof Error ? error.message : "The API gave no reason.";
    return { kind: "refused", message, certain: error.status >= 400 && error.status < 500 };
  }
  return { kind: "silent" };
}

/**
 * What is known, from the change asked for (sent) and the read after it (read).
 * wantPaused is what was asked for.
 */
export function outcomeOf(wantPaused: boolean, sent: Attempt, read: Attempt): Outcome {
  if (read.kind === "answered" && read.paused === wantPaused) return { kind: "done" };
  if (sent.kind === "refused") {
    // A read that answers after a refusal was answered shows the change was not
    // made; without one, only a refusal that changes nothing is taken as final.
    if (sent.certain || read.kind === "answered") return { kind: "refused", message: sent.message };
    return { kind: "unknown", why: "not-read" };
  }
  // A request nobody answered can still arrive.
  if (sent.kind === "silent") return { kind: "unknown", why: "no-answer" };
  if (read.kind === "answered") {
    return {
      kind: "refused",
      message: wantPaused ? "it answered, and still says your trading is not paused" : "it answered, and still says your trading is paused",
    };
  }
  return { kind: "unknown", why: "not-read" };
}
