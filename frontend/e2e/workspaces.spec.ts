import { expect, test, type Page } from "@playwright/test";
import { opportunityHref } from "../lib/links";
import type { Arbitrage } from "../lib/wire";
import { envelope, signInAs, signInHere, signOutOfTheHeader } from "./support/session";
import { readSession } from "./support/stack";
import { watchPage } from "./support/watch";

const workspacePath = "**/api/v1/account/workspaces";
const positionsUnavailable = /^503 GET \/api\/v1\/positions(?:[/?]|$)/;

async function opportunity(page: Page) {
  const served = await page.evaluate(async () => {
    const response = await fetch("/api/v1/arbitrage/funding");
    return ((await response.json()) as { data: Arbitrage[] }).data;
  });
  const row = served.find((item) => item.symbol === "BTC/USDT:USDT" && item.funding);
  if (!row?.funding) throw new Error("The replay needs a BTC funding opportunity.");
  const pair = { symbol: row.symbol, longExchange: row.funding.long.exchange_id, shortExchange: row.funding.short.exchange_id };
  return {
    href: opportunityHref(pair),
    title: `${pair.symbol} — ${pair.longExchange} / ${pair.shortExchange}`,
  };
}

test("saves a linked workspace and restores it across sign-ins after a failed save", async ({ page }) => {
  const watch = await watchPage(page, [positionsUnavailable, /^500 PUT .*\/workspaces$/]);
  const account = readSession().second;
  await signInAs(page, account);
  const target = await opportunity(page);
  await page.goto(target.href);

  const link = page.getByRole("link", { name: "Opportunity link" });
  await expect(link).toHaveAttribute("href", target.href);
  await page.reload();
  await expect(link).toHaveAttribute("href", target.href);
  await page.getByRole("button", { name: "Add to workspaces" }).click();
  const tab = page.getByTitle(target.title, { exact: true }).locator("visible=true");
  await expect(tab).toHaveAttribute("aria-current", "true");

  await page.route(workspacePath, (route) => route.request().method() === "PUT"
    ? route.fulfill({ status: 500, json: envelope(null, { code: "internal_error", message: "Failed to save" }) })
    : route.continue());
  await page.getByRole("button", { name: "Save workspaces" }).click();
  await expect(page.getByRole("alert").filter({ hasText: "Your edits are still here" })).toBeVisible();
  await expect(tab).toBeVisible();

  await page.getByRole("link", { name: "Account", exact: true }).first().click();
  await page.getByRole("link", { name: "Arbitrage", exact: true }).first().click();
  await expect(tab).toBeVisible();
  await page.unroute(workspacePath);
  await page.getByRole("button", { name: "Retry save" }).click();
  await expect(page.getByRole("status").filter({ hasText: "Workspaces saved." })).toBeVisible();

  await signOutOfTheHeader(page);
  await signInHere(page, account);
  await page.getByRole("link", { name: "Arbitrage", exact: true }).first().click();
  await expect(tab).toBeVisible();
  await expect(await page.evaluate(() => localStorage.getItem("arbitrage_workspaces_v1"))).toBeNull();

  await page.getByTitle("Close workspace", { exact: true }).locator("visible=true").click();
  await page.getByRole("button", { name: "Save workspaces" }).click();
  await expect(page.getByRole("status").filter({ hasText: "Workspaces saved." })).toBeVisible();
  await page.reload();
  await expect(page.getByText("No pair selected")).toBeVisible();
  expect(watch.problems).toEqual([]);
});

test("discards a workspace save reply delivered after the session changes", async ({ page }) => {
  const watch = await watchPage(page, [positionsUnavailable]);
  const account = readSession();
  await signInAs(page, account);
  const target = await opportunity(page);
  await page.goto(target.href);
  await page.getByRole("button", { name: "Add to workspaces" }).click();

  // Let the response arrive even after the session aborts the request. This
  // checks that the generation check still discards a reply already in flight.
  const gate = await page.evaluateHandle(() => {
    const nativeFetch = window.fetch;
    const finished = Promise.withResolvers<void>();
    const release = Promise.withResolvers<void>();
    window.fetch = async (input, init) => {
      if (typeof input !== "string" || !input.endsWith("/account/workspaces") || init?.method !== "PUT") {
        return nativeFetch(input, init);
      }
      const result = await nativeFetch(input, { ...init, signal: undefined });
      finished.resolve();
      await release.promise;
      return result;
    };
    return { finished: finished.promise, release: release.resolve };
  });
  await page.route(workspacePath, (route) => route.request().method() === "PUT"
    ? route.fulfill({
      json: envelope([{
        id: "stale", symbol: "STALE/USDT:USDT", long_exchange: "bybit", short_exchange: "okx",
      }]),
    })
    : route.continue());
  await page.getByRole("button", { name: "Save workspaces" }).click();
  await gate.evaluate((control) => control.finished);
  await signOutOfTheHeader(page);
  await signInHere(page, account.second);
  await page.getByRole("link", { name: "Arbitrage", exact: true }).first().click();
  await expect(page.getByText("No pair selected")).toBeVisible();
  await gate.evaluate(async (control) => {
    control.release();
    await new Promise((resolve) => setTimeout(resolve, 0));
  });
  await expect(page.getByText("No pair selected")).toBeVisible();
  await expect(page.getByText("Workspaces saved.")).toHaveCount(0);
  await expect(page.getByTitle(/STALE/)).toHaveCount(0);
  expect(watch.problems).toEqual([]);
});
