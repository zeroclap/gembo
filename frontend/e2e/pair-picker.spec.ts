import { expect, test } from "@playwright/test";
import { readSession } from "./support/stack";
import { watchPage } from "./support/watch";

// The pair picker reads the opportunities the way the API serves them (issue
// #274): a row for a pair, with its funding part nested in it. lib/wire.ts says
// so and the backend's tests check it, and this is the browser reading it: a
// screen that read a row as if it were the funding part itself would fail on the
// first row, with a script error.

interface ServedRow {
  symbol: string;
  funding?: { long: { exchange_id: string }; short: { exchange_id: string } };
}

test("the pair picker lists the opportunities the API serves", async ({ page }) => {
  // The picker also asks for the operator's positions, which the harness has no
  // store for and so answers 503.
  const watch = await watchPage(page, [/^503 GET \/api\/v1\/positions/]);
  const session = readSession();

  await page.goto("/login");
  await page.getByLabel("Email").fill(session.email);
  await page.getByLabel("Password").fill(session.password);
  await page.getByRole("button", { name: "Sign in" }).click();
  await expect(page).toHaveURL(/\/dashboard$/);

  // What the API serves, read as the app reads it: with the app's own token.
  const served = await page.evaluate(async () => {
    const token = (JSON.parse(localStorage.getItem("gembo-auth") ?? "{}") as { state?: { token?: string } }).state?.token;
    const res = await fetch("/api/v1/arbitrage/funding", { headers: { Authorization: `Bearer ${token}` } });
    return ((await res.json()) as { data: ServedRow[] }).data;
  });
  const symbols = new Set(served.filter((row) => row.funding).map((row) => row.symbol));
  expect(symbols.size, "the harness serves funding opportunities").toBeGreaterThan(0);

  await page.goto("/arbitrage");
  await page.getByRole("button", { name: "Select Pair" }).first().click();

  // The picker lists symbols, and every one is a symbol the API served.
  const rows = page.getByText(/^[A-Z0-9]+\/[A-Z0-9]+:[A-Z0-9]+$/).locator("visible=true");
  await expect(rows.first()).toBeVisible();
  const shown = await rows.allInnerTexts();
  expect(shown.length).toBeGreaterThan(0);
  for (const symbol of shown) expect(symbols, `${symbol} is served`).toContain(symbol);

  expect(watch.problems).toEqual([]);
});
