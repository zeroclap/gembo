import { expect, test } from "@playwright/test";
import { opportunityHref } from "../lib/links";
import type { Arbitrage, FundingTiming, Position, SimulationRequest, SimulationResult } from "../lib/wire";
import { envelope, signInAs } from "./support/session";
import { readSession } from "./support/stack";
import { watchPage } from "./support/watch";

// When to enter a funding pair and when to leave it (issue #366): the browser
// shows what the API serves. The opportunities and the simulation are the real
// API's over the recordings. The harness holds no open position, so the test
// answers with one, of the pair in the issue's example.

const positionId = "7ef6512c-d87b-4595-8e7a-508a667a4ea9";
const positions503 = /^503 GET \/api\/v1\/positions(?:[/?]|$)/;

const inHours = (hours: number) => new Date(Date.now() + hours * 3_600_000).toISOString();

test("the API serves the timing, and the picker says when to enter", async ({ page }) => {
  const watch = await watchPage(page, [positions503]);
  await signInAs(page, readSession());
  const served = await page.evaluate(async () => {
    const response = await fetch("/api/v1/arbitrage/funding");
    return ((await response.json()) as { data: Arbitrage[] }).data;
  });
  const rows = served.filter((row) => row.funding);
  expect(rows.length).toBeGreaterThan(0);
  for (const row of rows) {
    const timing = row.funding!.timing;
    expect(timing, row.symbol).toBeTruthy();
    // Advice or the reason there is none, never both and never neither.
    expect(Boolean(timing!.unknown) !== Boolean(timing!.entry), row.symbol).toBe(true);
  }

  const waiting: FundingTiming = {
    long_next: { at: inHours(1), payment_pct: "-0.1", payment_usd: null },
    short_next: { at: inHours(1), payment_pct: "0.02", payment_usd: null },
    next: { at: inHours(1), payment_pct: "-0.08", payment_usd: null },
    cycle_hours: 8,
    entry: { advice: "wait", wait_until: inHours(1), enter_before: inHours(2), saves_pct: "0.08" },
  };
  const row = rows[0];
  await page.route("**/api/v1/arbitrage/funding", (route) =>
    route.fulfill({ json: envelope([{ ...row, funding: { ...row.funding!, timing: waiting } }]) }));
  await page.goto("/arbitrage");
  await page.getByRole("button", { name: "Select Pair" }).first().click();
  const advice = page.getByText(/^Wait until .*: saves \+?0\.08/).locator("visible=true");
  // One of the two directions: the opposite one has no advice.
  await expect(advice).toHaveCount(1);
  expect(watch.problems).toEqual([]);
});

test("an open position shows its payments at their own times and what leaving comes to", async ({ page }) => {
  const watch = await watchPage(page, [positions503]);
  await signInAs(page, readSession());
  const closed = await page.evaluate(async (id) => {
    const response = await fetch(`/api/v1/positions/${id}`);
    return ((await response.json()) as { data: Position }).data;
  }, positionId);
  const timing: FundingTiming = {
    long_next: { at: inHours(7.51), payment_pct: "-0.1", payment_usd: "-1" },
    short_next: { at: inHours(0.51), payment_pct: "0.02", payment_usd: "0.2" },
    next: { at: inHours(0.51), payment_pct: "0.02", payment_usd: "0.2" },
    cycle_hours: 8,
    exit: {
      charge: { at: inHours(7.51), payment_pct: "-0.08", payment_usd: "-0.8" },
      close_before: inHours(7.49), lowest_at: inHours(7.51), lowest_pct: "-0.08", made_up_at: null,
      compare_until: inHours(15.49), close_pct: "0.14", hold_pct: "0.2", reopen_from: inHours(7.53),
      reopen_cost_pct: "0.22", reopen_pct: "0.06",
    },
  };
  timing.exit!.lowest_at = timing.exit!.charge.at;
  const open: Position = {
    ...closed, status: "open", long_notional: "1000", short_notional: "1000", funding_timing: timing,
    recent_payments: { payments: [{ at: inHours(-1), long_pct: null, short_pct: "0.02", net_pct: "0.02" }], missing: [] },
  };
  await page.route(`**/api/v1/positions/${positionId}`, (route) => route.fulfill({ json: envelope(open) }));
  await page.route("**/api/v1/positions?*", (route) => route.fulfill({ json: envelope([open]) }));

  const check = async () => {
    const panel = page.getByRole("region", { name: "Funding timing" }).locator("visible=true").first();
    await expect(panel).toBeVisible();
    // The next payment is the short leg's alone: the long leg's is hours later
    // and not added to it.
    await expect(panel).toContainText(/Net, next due\+0\.0200% \(\+\$0\.2000\)in (30|29)m/);
    await expect(panel).toContainText(/\(-\$1\.00\)in 7h/);
    await expect(panel).toContainText("not made up for within the 8h cycle");
    await expect(panel).toContainText("Hold+0.2000%");
    await expect(panel).toContainText("+0.0600%");
  };
  await page.goto(`/positions/${positionId}`);
  await check();
  await expect(page.getByRole("region", { name: "Recently paid" })).toContainText("+0.0200%");

  await page.goto(opportunityHref({ symbol: open.symbol, longExchange: open.long_exchange_id, shortExchange: open.short_exchange_id }));
  await check();
  expect(watch.problems).toEqual([]);
});

test("a simulation compares a later entry and marks the charges a shorter hold avoids", async ({ page }) => {
  // The preflight reads the position store, which the harness lacks.
  const watch = await watchPage(page, [positions503]);
  await signInAs(page, readSession());
  const pair = await page.evaluate(async () => {
    const rows = ((await (await fetch("/api/v1/arbitrage/funding")).json()) as { data: Arbitrage[] }).data;
    const funding = rows.find((r) => r.symbol === "BTC/USDT:USDT" && r.funding)!.funding!;
    return { symbol: "BTC/USDT:USDT", longExchange: funding.long.exchange_id, shortExchange: funding.short.exchange_id };
  });

  // The API's own reply. The harness reads no order book, so the costs and with
  // them the payment rows are unknown: the test adds two, one of them marked.
  const asked: string[] = [];
  let replied: SimulationResult | undefined;
  await page.route("**/api/v1/arbitrage/funding/simulate", async (route) => {
    const body = route.request().postDataJSON() as SimulationRequest;
    const response = await route.fetch();
    const reply = (await response.json()) as { data: SimulationResult };
    if (body.enter_at) {
      asked.push(body.enter_at);
      replied = structuredClone(reply.data);
      const row = { kind: "funding" as const, cumulative_usd: "0", events: [] };
      reply.data.hold_simulation.rows = [
        { ...row, at: inHours(3), pnl_usd: "0.2", avoidable: false },
        { ...row, at: inHours(4), pnl_usd: "-0.8", avoidable: true },
      ];
    }
    await route.fulfill({ response, json: reply });
  });

  await page.goto(opportunityHref(pair));
  await page.getByPlaceholder("1000").locator("visible=true").fill("1000");
  await page.getByTitle("Simulate").locator("visible=true").click();
  const at = new Date(Date.now() + 2 * 3_600_000);
  const local = new Date(at.getTime() - at.getTimezoneOffset() * 60_000).toISOString().slice(0, 16);
  await page.getByLabel("Enter at").locator("visible=true").fill(local);
  await page.getByRole("button", { name: "Calculate" }).locator("visible=true").click();

  await expect.poll(() => replied).toBeTruthy();
  expect(asked[0]).toBe(new Date(local).toISOString());
  expect(replied!.enter_now, "the API compares it with entering now").toBeTruthy();
  await expect(page.getByText(/Entered now and closed at the same time/).locator("visible=true")).toBeVisible();
  await expect(page.getByText("Avoidable", { exact: true }).locator("visible=true")).toHaveCount(1);
  await expect(page.getByRole("region", { name: "Recently paid" }).locator("visible=true").first()).toBeVisible();
  expect(watch.problems).toEqual([]);
});
