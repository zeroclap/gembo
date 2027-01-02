import { expect, test, type Page } from "@playwright/test";
import { opportunityHref } from "../lib/links";
import type { Position, Session } from "../lib/wire";
import { envelope, signInAs } from "./support/session";
import { readSession } from "./support/stack";
import { watchPage } from "./support/watch";

// The browser order switch (issue #396). The harness runs with it off, as a
// server does unless it is told otherwise, and the refusals here are the real
// API's. It holds no open position, so the test answers with one.

const positionId = "7ef6512c-d87b-4595-8e7a-508a667a4ea9";
const positions503 = /^503 GET \/api\/v1\/positions(?:[/?]|$)/;
// The pair is shown the way round that has no funding offer, so the API refuses
// to simulate it.
const noOffer404 = /^404 POST \/api\/v1\/arbitrage\/funding\/simulate$/;
const off = "trading from the browser is switched off on this server; use gembo";

/** Shows an open position of the pair, and returns the address of the pair. */
async function withAnOpenPosition(page: Page) {
  const closed = await page.evaluate(async (id) => {
    const response = await fetch(`/api/v1/positions/${id}`);
    return ((await response.json()) as { data: Position }).data;
  }, positionId);
  const open: Position = { ...closed, status: "open" };
  await page.route("**/api/v1/positions?*", (route) => route.fulfill({ json: envelope([open]) }));
  return opportunityHref({
    symbol: open.symbol, longExchange: open.long_exchange_id, shortExchange: open.short_exchange_id,
  });
}

test("with the switch off, the app offers no order and says why, and the API refuses one", async ({ page }) => {
  const watch = await watchPage(page, [positions503, noOffer404, /^403 POST \/api\/v1\/positions$/]);
  await signInAs(page, readSession());

  const session = await page.evaluate(async () =>
    ((await (await fetch("/api/v1/auth/session")).json()) as { data: Session }).data);
  expect(session.permissions.trade).toEqual({ allowed: false, code: "browser_trading_off", message: off });

  await page.goto(await withAnOpenPosition(page));
  const visible = (text: string) => page.getByText(text).locator("visible=true");
  await expect(visible(`Close and Modify are off: ${off}`)).toBeVisible();
  await expect(visible(`Open is off: ${off}`)).toBeVisible();
  for (const name of ["Close", "Modify", "Open Position"]) {
    await expect(page.getByRole("button", { name, exact: true }).locator("visible=true"), name).toBeDisabled();
  }

  // The switch is the API's and not the page's: the same request, made past the
  // screens with the browser's session, is refused.
  const refused = await page.evaluate(async () => {
    const response = await fetch("/api/v1/positions", { method: "POST", body: "{}" });
    return { status: response.status, body: (await response.json()) as { error: { code: string } } };
  });
  expect(refused.status).toBe(403);
  expect(refused.body.error.code).toBe("browser_trading_off");
  expect(watch.problems).toEqual([]);
});

test("a refusal of the API is shown in its words", async ({ page }) => {
  const watch = await watchPage(page, [
    positions503, noOffer404, /^403 POST \/api\/v1\/positions\/[^/]+\/close$/,
  ]);
  // The page is told it may trade, as one would be that had not yet heard that
  // the switch was turned off, so that it sends what the API then refuses.
  await page.route("**/api/v1/auth/session", async (route) => {
    const response = await route.fetch();
    if (!response.ok()) return route.fulfill({ response });
    const body = (await response.json()) as { data: Session };
    body.data.permissions.trade = { allowed: true };
    return route.fulfill({ response, json: body });
  });
  await signInAs(page, readSession());
  await page.goto(await withAnOpenPosition(page));

  await expect(page.getByText("No estimate: arbitrage opportunity not found").locator("visible=true")).toBeVisible();

  await page.getByRole("button", { name: "Close", exact: true }).locator("visible=true").click();
  await page.getByRole("button", { name: "Confirm Close" }).click();
  await expect(page.getByText(off, { exact: true })).toBeVisible();
  expect(watch.problems).toEqual([]);
});
