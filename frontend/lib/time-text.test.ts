import assert from "node:assert/strict";
import { test } from "node:test";
import { formatClockSeconds, formatWhen } from "./time-text.ts";

// Times are made and read in the clock of the machine, whatever its zone.
const now = new Date(2027, 0, 2, 16, 0, 0);

test("a time of today is the clock alone", () => {
  assert.equal(formatWhen(new Date(2027, 0, 2, 14, 32), now), "14:32");
  assert.equal(formatWhen(new Date(2027, 0, 2, 0, 5).toISOString(), now), "00:05");
});

test("a time of another day names the day", () => {
  assert.equal(formatWhen(new Date(2027, 0, 3, 2, 14), now), "3 Jan, 02:14");
  assert.equal(formatWhen(new Date(2026, 11, 31, 23, 59), now), "31 Dec, 23:59");
});

test("seconds are shown where they are asked for", () => {
  assert.equal(formatClockSeconds(new Date(2027, 0, 2, 14, 31, 50)), "14:31:50");
});

test("a time that cannot be read is not turned into another", () => {
  assert.equal(formatWhen("", now), "an unknown time");
  assert.equal(formatClockSeconds("never"), "an unknown time");
});
