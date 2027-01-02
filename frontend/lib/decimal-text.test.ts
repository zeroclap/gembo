import assert from "node:assert/strict";
import { test } from "node:test";
import {
  formatCompactMoney,
  formatDecimal,
  formatMoney,
  formatPercent,
  parseDecimal,
  roundDecimal,
  shiftDecimal,
} from "./decimal-text.ts";

const text = (shown: { text: string } | null) => shown?.text ?? null;
const round = (value: string, places: number) => {
  const d = roundDecimal(parseDecimal(value)!, places);
  return `${d.negative ? "-" : ""}${d.whole}${d.fraction ? "." + d.fraction : ""}`;
};

test("text that is not a plain decimal is no figure", () => {
  for (const value of ["", "-", "abc", "1.", ".5", "1e3", "NaN", "Infinity", "1,000", "0x10", null, undefined]) {
    assert.equal(parseDecimal(value), null, String(value));
    assert.equal(formatMoney(value), null, String(value));
  }
});

test("rounding is half away from zero, on the digits as written", () => {
  assert.equal(round("1.005", 2), "1.01"); // a float reads 1.00499999999999989…
  assert.equal(round("-1.005", 2), "-1.01");
  assert.equal(round("1.0049999999999999999999", 2), "1.00");
  assert.equal(round("2.5", 0), "3");
  assert.equal(round("-2.5", 0), "-3");
  assert.equal(round("9.999", 2), "10.00");
  assert.equal(round("0.0999", 3), "0.100");
  assert.equal(round("99999999999999999999.999", 2), "100000000000000000000.00");
  assert.equal(round("007.10", 1), "7.1");
  assert.equal(round("3", 4), "3.0000");
});

test("the point moves without changing a digit", () => {
  const shift = (value: string, by: number) => {
    const d = shiftDecimal(parseDecimal(value)!, by);
    return `${d.whole}${d.fraction ? "." + d.fraction : ""}`;
  };
  assert.equal(shift("184200000", -6), "184.200000");
  assert.equal(shift("12", -3), "0.012");
  assert.equal(shift("0.5", 2), "50");
  assert.equal(shift("1.25", 1), "12.5");
});

test("money is grouped, and signed only where asked", () => {
  assert.equal(text(formatMoney("10000")), "$10,000.00");
  assert.equal(text(formatMoney("33.8", { signed: true })), "+$33.80");
  assert.equal(text(formatMoney("-4.275", { signed: true })), "\u2212$4.28");
  assert.equal(text(formatMoney("-4.275")), "\u2212$4.28");
  assert.equal(text(formatMoney("1234567.891", { places: 0 })), "$1,234,568");
});

test("zero is zero, whatever the sign of what rounds to it", () => {
  for (const value of ["0", "0.000", "-0", "0.004", "-0.004"]) {
    assert.deepEqual(formatMoney(value, { signed: true }), { text: "$0.00", sign: 0 }, value);
  }
  assert.deepEqual(formatPercent("-0.00001", { places: 4, signed: true }), { text: "0.0000%", sign: 0 });
});

test("the sign is the sign of what is shown", () => {
  assert.equal(formatMoney("0.005")?.sign, 1);
  assert.equal(formatMoney("-0.005")?.sign, -1);
});

test("a percent and a plain figure keep their places", () => {
  assert.equal(text(formatPercent("0.03", { places: 4, signed: true })), "+0.0300%");
  assert.equal(text(formatPercent("32.85", { places: 1 })), "32.9%");
  assert.equal(text(formatDecimal("3.2001")), "3.2001");
  assert.equal(text(formatDecimal("400.500000")), "400.5");
  assert.equal(text(formatDecimal("400.000")), "400");
  assert.equal(text(formatDecimal("0.2", { places: 2, suffix: " BTC" })), "0.20 BTC");
});

test("large money is said in thousands, millions and billions", () => {
  assert.equal(text(formatCompactMoney("184200000")), "$184.2 M");
  assert.equal(text(formatCompactMoney("131749999")), "$131.7 M");
  assert.equal(text(formatCompactMoney("1500000000")), "$1.5 B");
  assert.equal(text(formatCompactMoney("12345")), "$12.3 K");
  assert.equal(text(formatCompactMoney("999.999")), "$1,000.00");
  assert.equal(text(formatCompactMoney("999999.99")), "$1.0 M");
  assert.equal(text(formatCompactMoney("999999999.99")), "$1.0 B");
  assert.equal(text(formatCompactMoney("-2500")), "\u2212$2.5 K");
  assert.equal(formatCompactMoney(null), null);
});
