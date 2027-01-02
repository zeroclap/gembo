// Formats a figure from the decimal text the API serves (issue #396, part 3).
// Nothing here goes through a float: "0.1" is never read as the nearest binary
// number, and a large amount keeps every digit. Rounding is half away from zero.
//
// This module has no imports, so that `npm run test:unit` can run it with Node
// alone.

/** A decimal text taken apart: digits only, no sign and no grouping. */
export interface Decimal {
  negative: boolean;
  /** At least one digit, with no leading zero unless it is "0". */
  whole: string;
  /** What follows the point, possibly empty. */
  fraction: string;
}

const PLAIN = /^([+-])?(\d+)(?:\.(\d+))?$/;

/** The parts of a plain decimal text, or null when it is not one. The API writes
 * no exponent, so one is not a figure. */
export function parseDecimal(text: string | null | undefined): Decimal | null {
  if (typeof text !== "string") return null;
  const match = PLAIN.exec(text.trim());
  if (!match) return null;
  return {
    negative: match[1] === "-",
    whole: stripLeadingZeros(match[2]),
    fraction: match[3] ?? "",
  };
}

function stripLeadingZeros(digits: string): string {
  const stripped = digits.replace(/^0+/, "");
  return stripped === "" ? "0" : stripped;
}

/** Whether every digit is zero. */
export function isZero(d: Decimal): boolean {
  return d.whole === "0" && /^0*$/.test(d.fraction);
}

/** d times ten to the power by, which only moves the point. */
export function shiftDecimal(d: Decimal, by: number): Decimal {
  const digits = d.whole + d.fraction;
  let point = d.whole.length + by;
  let padded = digits;
  if (point < 1) {
    padded = "0".repeat(1 - point) + padded;
    point = 1;
  }
  if (point > padded.length) padded += "0".repeat(point - padded.length);
  return {
    negative: d.negative,
    whole: stripLeadingZeros(padded.slice(0, point)),
    fraction: padded.slice(point),
  };
}

/** d with exactly places digits after the point, rounding half away from zero. */
export function roundDecimal(d: Decimal, places: number): Decimal {
  const fraction = d.fraction.padEnd(places + 1, "0");
  let digits = d.whole + fraction.slice(0, places);
  if (fraction[places] >= "5") digits = increment(digits);
  const point = digits.length - places;
  return {
    negative: d.negative,
    whole: stripLeadingZeros(digits.slice(0, point)),
    fraction: digits.slice(point),
  };
}

/** A string of digits plus one. */
function increment(digits: string): string {
  const out = digits.split("");
  for (let i = out.length - 1; i >= 0; i--) {
    if (out[i] !== "9") {
      out[i] = String(Number(out[i]) + 1);
      return out.join("");
    }
    out[i] = "0";
  }
  return "1" + out.join("");
}

function group(whole: string): string {
  return whole.replace(/\B(?=(\d{3})+(?!\d))/g, ",");
}

/** A figure as it is shown, and which way it goes. */
export interface Shown {
  text: string;
  /** -1, 0 or 1: of the rounded figure, so that what reads as zero is zero. */
  sign: -1 | 0 | 1;
}

export interface FormatOptions {
  /** Digits after the point. Left out, the figure's own, without trailing zeros. */
  places?: number;
  /** "+" before a figure above zero, as a result or a rate has it. */
  signed?: boolean;
  /** Text before the digits, such as "$". */
  prefix?: string;
  /** Text after the digits, such as "%" or " BTC". */
  suffix?: string;
}

/** A minus sign that is as wide as the plus. */
const MINUS = "\u2212";

function show(d: Decimal, { places, signed, prefix = "", suffix = "" }: FormatOptions): Shown {
  const rounded = places === undefined ? { ...d, fraction: d.fraction.replace(/0+$/, "") } : roundDecimal(d, places);
  const sign: Shown["sign"] = isZero(rounded) ? 0 : rounded.negative ? -1 : 1;
  const mark = sign < 0 ? MINUS : sign > 0 && signed ? "+" : "";
  const fraction = rounded.fraction ? `.${rounded.fraction}` : "";
  return { text: `${mark}${prefix}${group(rounded.whole)}${fraction}${suffix}`, sign };
}

/** A figure from decimal text, or null when the text is not a figure. */
export function formatDecimal(text: string | null | undefined, options: FormatOptions = {}): Shown | null {
  const d = parseDecimal(text);
  return d && show(d, options);
}

/** Dollars, to the cent unless said otherwise. */
export function formatMoney(text: string | null | undefined, options: FormatOptions = {}): Shown | null {
  return formatDecimal(text, { places: 2, prefix: "$", ...options });
}

/** A percent that the API serves as a percent: "0.03" is 0.03%. */
export function formatPercent(text: string | null | undefined, options: FormatOptions = {}): Shown | null {
  return formatDecimal(text, { places: 2, suffix: "%", ...options });
}

const SCALES = [
  { digits: 9, unit: " B" },
  { digits: 6, unit: " M" },
  { digits: 3, unit: " K" },
] as const;

/** Dollars in thousands, millions or billions, to one place: "$184.2 M". */
export function formatCompactMoney(text: string | null | undefined): Shown | null {
  const d = parseDecimal(text);
  if (!d) return null;
  const at = SCALES.findIndex((s) => d.whole.length > s.digits);
  if (at < 0) return show(d, { places: 2, prefix: "$" });
  // 999,999.99 rounds to 1000.0 K, which is said as 1.0 M.
  let scale = SCALES[at];
  const rounded = roundDecimal(shiftDecimal(d, -scale.digits), 1);
  if (rounded.whole.length > 3 && at > 0) scale = SCALES[at - 1];
  return show(shiftDecimal(d, -scale.digits), { places: 1, prefix: "$", suffix: scale.unit });
}
