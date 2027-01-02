// A time, as the reader's clock has it. Nothing is worked out from it: it says
// when something the API stated happened, or is expected.

const CLOCK = new Intl.DateTimeFormat("en-GB", { hour: "2-digit", minute: "2-digit" });
const CLOCK_SECONDS = new Intl.DateTimeFormat("en-GB", { hour: "2-digit", minute: "2-digit", second: "2-digit" });
const DAY = new Intl.DateTimeFormat("en-GB", { day: "numeric", month: "short" });

/** A time that cannot be read is said to be unknown, never taken as another. */
const UNKNOWN = "an unknown time";

/** "14:32" today, and "3 Jan, 02:14" on any other day. */
export function formatWhen(value: string | number | Date, now: Date = new Date()): string {
  const when = new Date(value);
  if (Number.isNaN(when.getTime())) return UNKNOWN;
  const today = when.toDateString() === now.toDateString();
  return today ? CLOCK.format(when) : `${DAY.format(when)}, ${CLOCK.format(when)}`;
}

/** "14:31:50". */
export function formatClockSeconds(value: string | number | Date): string {
  const when = new Date(value);
  return Number.isNaN(when.getTime()) ? UNKNOWN : CLOCK_SECONDS.format(when);
}
