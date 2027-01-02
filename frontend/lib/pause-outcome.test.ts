import assert from "node:assert/strict";
import { test } from "node:test";
import { failedAttempt, outcomeOf, type Attempt } from "./pause-outcome.ts";

const paused: Attempt = { kind: "answered", paused: true };
const trading: Attempt = { kind: "answered", paused: false };
const silent: Attempt = { kind: "silent" };
const no: Attempt = { kind: "refused", message: "not allowed", certain: true };
const broke: Attempt = { kind: "refused", message: "internal error", certain: false };

test("a pause is done only when a read says so", () => {
  assert.deepEqual(outcomeOf(true, paused, paused), { kind: "done" });
  assert.deepEqual(outcomeOf(true, silent, paused), { kind: "done" });
  assert.deepEqual(outcomeOf(true, broke, paused), { kind: "done" });
  assert.deepEqual(outcomeOf(true, paused, silent), { kind: "unknown", why: "not-read" });
});

test("a request nobody answered is not known, whatever the read says", () => {
  assert.deepEqual(outcomeOf(true, silent, trading), { kind: "unknown", why: "no-answer" });
  assert.deepEqual(outcomeOf(true, silent, silent), { kind: "unknown", why: "no-answer" });
  assert.deepEqual(outcomeOf(false, silent, paused), { kind: "unknown", why: "no-answer" });
});

test("a refusal says why, and an error that may have changed something does not claim it did not", () => {
  assert.deepEqual(outcomeOf(true, no, silent), { kind: "refused", message: "not allowed" });
  assert.deepEqual(outcomeOf(true, broke, trading), { kind: "refused", message: "internal error" });
  assert.deepEqual(outcomeOf(true, broke, silent), { kind: "unknown", why: "not-read" });
});

test("a resume is read the same way", () => {
  assert.deepEqual(outcomeOf(false, trading, trading), { kind: "done" });
  assert.deepEqual(outcomeOf(false, no, paused), { kind: "refused", message: "not allowed" });
  assert.equal(outcomeOf(false, trading, paused).kind, "refused");
});

test("an error with a status is a refusal, and any other is silence", () => {
  const error = (status: number) => Object.assign(new Error("why"), { status });
  assert.deepEqual(failedAttempt(error(403)), { kind: "refused", message: "why", certain: true });
  assert.deepEqual(failedAttempt(error(500)), { kind: "refused", message: "why", certain: false });
  assert.deepEqual(failedAttempt(new TypeError("fetch failed")), { kind: "silent" });
  assert.deepEqual(failedAttempt(null), { kind: "silent" });
});
