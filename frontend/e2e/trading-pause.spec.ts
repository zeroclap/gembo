import { expect, test, type APIRequestContext, type Page } from "@playwright/test";
import { expectAccessible } from "./support/a11y";
import { bearerOf, envelope, signInAs } from "./support/session";
import { allowBrowserTrading, haltPlatform, resetHarness, resumePlatform } from "./support/staff";
import { apiURL, readSession, type Account } from "./support/stack";
import { watchPage } from "./support/watch";

// "Pause trading" on every signed-in page, and what every user is told while
// staff have halted the platform (issues #396 and #398). The harness has the
// fake world's guard store and the real admin API (backend/internal/e2ebrowser);
// nothing here sends an order.

// The old screens ask for positions, which the harness has no store for.
const POSITIONS = /^503 GET \/api\/v1\/positions/;
const PAUSE = "**/api/v1/trading/pause";

test.beforeEach(async ({ request }) => resetHarness(request));
test.afterEach(async ({ request }) => resetHarness(request));

/** What the API says of a user's pause, asked as a script does. */
async function pausedAt(request: APIRequestContext, account: Account): Promise<string | null> {
  const res = await request.get(`${apiURL}/v1/trading/pause`, { headers: await bearerOf(request, account) });
  expect(res.status()).toBe(200);
  return ((await res.json()) as { data: { paused_at: string | null } }).data.paused_at;
}

async function pauseByScript(request: APIRequestContext, account: Account) {
  const res = await request.post(`${apiURL}/v1/trading/pause`, { headers: await bearerOf(request, account) });
  expect(res.status()).toBe(200);
}

async function openPauseDialog(page: Page) {
  await page.getByTestId("pause-button").click();
  return page.getByRole("dialog");
}

test("pauses from a signed-in page and reads the pause back", async ({ page, request }) => {
  const { second } = readSession();
  const watch = await watchPage(page, [POSITIONS]);
  await signInAs(page, readSession());
  await expect(page.getByTestId("trading-paused")).toHaveCount(0);

  const dialog = await openPauseDialog(page);
  await expect(dialog).toContainText("This closes nothing. Your 2 open positions stay open.");
  await expectAccessible(page, '[role="dialog"]');
  // Nothing is paused by opening it.
  expect(await pausedAt(request, readSession())).toBeNull();

  await dialog.getByRole("button", { name: "Pause trading" }).click();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await expect(page.getByTestId("trading-paused")).toContainText("Your trading is paused since");
  await expect(page.getByTestId("pause-button")).toContainText("Paused");
  expect(await pausedAt(request, readSession())).not.toBeNull();
  // Nobody else is paused by it.
  expect(await pausedAt(request, second)).toBeNull();
  await expectAccessible(page, "header", '[data-testid="trading-paused"]');

  // It is on every signed-in page.
  for (const screen of ["/dashboard", "/account", "/arbitrage"]) {
    await page.goto(screen);
    await expect(page.getByTestId("trading-paused")).toBeVisible();
    await expect(page.getByTestId("pause-button")).toContainText("Paused");
  }
  expect(watch.problems).toEqual([]);
});

test("does not resume from the browser while browser orders are off, and says what does", async ({ page, request }) => {
  const watch = await watchPage(page);
  await pauseByScript(request, readSession());
  await signInAs(page, readSession());

  await page.getByRole("button", { name: "Resume", exact: true }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog.getByRole("heading", { name: "Resume with gembo" })).toBeVisible();
  await expect(dialog).toContainText("switched off on this server");
  await expect(dialog).toContainText("2 waiting trades and 1 entry by rules");
  await expect(dialog).toContainText("gembo trading resume");
  await expect(dialog.getByRole("button", { name: "Resume trading" })).toHaveCount(0);
  await expectAccessible(page, '[role="dialog"]');
  await dialog.getByRole("button", { name: "Close" }).click();
  expect(await pausedAt(request, readSession())).not.toBeNull();
  expect(watch.problems).toEqual([]);
});

test("resumes from a signed-in page when the server allows orders from the browser", async ({ page, request }) => {
  const watch = await watchPage(page);
  await allowBrowserTrading(request);
  await pauseByScript(request, readSession());
  await signInAs(page, readSession());

  await page.getByTestId("pause-button").click();
  const dialog = page.getByRole("dialog");
  await expect(dialog).toContainText("Can open as soon as you resume");
  await expectAccessible(page, '[role="dialog"]');
  await dialog.getByRole("button", { name: "Resume trading" }).click();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  await expect(page.getByTestId("trading-paused")).toHaveCount(0);
  await expect(page.getByTestId("pause-button")).not.toContainText("Paused");
  expect(await pausedAt(request, readSession())).toBeNull();
  expect(watch.problems).toEqual([]);
});

test("says that it is not known when no answer comes, and pausing again is safe", async ({ page, request }) => {
  const watch = await watchPage(page);
  await signInAs(page, readSession());
  await page.route(PAUSE, (route) => (route.request().method() === "POST" ? route.abort() : route.continue()));

  const dialog = await openPauseDialog(page);
  await dialog.getByRole("button", { name: "Pause trading" }).click();
  await expect(dialog.getByRole("heading", { name: "Not known if paused" })).toBeVisible();
  await expect(dialog).toContainText("gembo trading pause");
  await expectAccessible(page, '[role="dialog"]');
  await dialog.getByRole("button", { name: "Check again" }).click();
  await expect(dialog.getByRole("heading", { name: "Your trading is not paused" })).toBeVisible();

  await page.unroute(PAUSE);
  await dialog.getByRole("button", { name: "Pause again" }).click();
  await expect(page.getByRole("dialog")).toHaveCount(0);
  expect(await pausedAt(request, readSession())).not.toBeNull();
  // The one request that was cut on purpose.
  expect(watch.problems.filter((p) => !/^request failed: POST .*\/trading\/pause/.test(p))).toEqual([]);
});

test("says why a pause was refused, and that nothing changed", async ({ page, request }) => {
  const watch = await watchPage(page, [/^500 POST \/api\/v1\/trading\/pause$/]);
  await signInAs(page, readSession());
  await page.route(PAUSE, (route) =>
    route.request().method() === "POST"
      ? route.fulfill({
          status: 500,
          json: envelope(null, { code: "internal_error", message: "the database is not available" }),
        })
      : route.continue(),
  );

  const dialog = await openPauseDialog(page);
  await dialog.getByRole("button", { name: "Pause trading" }).click();
  await expect(dialog.getByRole("heading", { name: "Your trading is not paused" })).toBeVisible();
  await expect(dialog.getByRole("alert")).toContainText("the database is not available");
  await expectAccessible(page, '[role="dialog"]');
  expect(await pausedAt(request, readSession())).toBeNull();
  expect(watch.problems).toEqual([]);
});

test("shows staff's halt on every signed-in page, and takes it down when they resume", async ({ page, request }) => {
  const watch = await watchPage(page, [POSITIONS]);
  await signInAs(page, readSession());
  await expect(page.getByTestId("platform-halt")).toHaveCount(0);

  await haltPlatform(request, {
    kind: "incident",
    message: "We are looking into a problem with OKX prices",
    note: "NOTE-FOR-STAFF-ONLY",
    expected_back: new Date(Date.now() + 60 * 60 * 1000).toISOString(),
  });
  for (const screen of ["/dashboard", "/account", "/arbitrage"]) {
    await page.goto(screen);
    const band = page.getByTestId("platform-halt");
    await expect(band).toContainText("Incident: Gembo has stopped new trades.");
    await expect(band).toContainText("We are looking into a problem with OKX prices.");
    await expect(band).toContainText("Closing still works.");
  }
  await expectAccessible(page, '[data-testid="platform-halt"]');

  await page.getByTestId("platform-halt").getByRole("button", { name: "Details" }).click();
  const dialog = page.getByRole("dialog");
  await expect(dialog).toContainText("Incident");
  await expect(dialog).toContainText("Stops, for every user");
  await expect(dialog).toContainText("Your 2 open positions stay open.");
  await expectAccessible(page, '[role="dialog"]');
  await dialog.getByRole("button", { name: "Close" }).click();

  // What staff wrote for themselves never reaches a user.
  expect(await page.content()).not.toContain("NOTE-FOR-STAFF-ONLY");
  const reply = await page.evaluate(async () => (await fetch("/api/v1/order-guard")).text());
  expect(reply).not.toContain("NOTE-FOR-STAFF-ONLY");

  // Pausing your own trading works while the platform is halted.
  const pause = await openPauseDialog(page);
  await pause.getByRole("button", { name: "Pause trading" }).click();
  await expect(page.getByTestId("trading-paused")).toBeVisible();

  await resumePlatform(request);
  await page.reload();
  await expect(page.getByTestId("trading-paused")).toBeVisible();
  await expect(page.getByTestId("platform-halt")).toHaveCount(0);
  expect(watch.problems).toEqual([]);
});
