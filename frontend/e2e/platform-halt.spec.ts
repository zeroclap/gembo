import { expect, test, type Page } from "@playwright/test";
import { opportunityHref } from "../lib/links";
import { expectAccessible } from "./support/a11y";
import { signInAs } from "./support/session";
import { allowBrowserTrading, haltPlatform, resetHarness, resumePlatform } from "./support/staff";
import { readSession } from "./support/stack";
import { watchPage } from "./support/watch";

// What every user is told while staff have halted the platform (issues #396 and
// #398). The harness has the fake world's guard store and the real admin API
// (backend/internal/e2ebrowser); nothing here sends an order.

// The old screens ask for positions, which the harness has no store for.
const POSITIONS = /^503 GET \/api\/v1\/positions/;
// The pair may have no funding offer the way round it is shown, and the API then
// refuses to simulate it.
const NO_OFFER = /^404 POST \/api\/v1\/arbitrage\/funding\/simulate$/;

const isPhone = (page: Page) => (page.viewportSize()?.width ?? 0) < 768;

test.beforeEach(async ({ request }) => resetHarness(request));
test.afterEach(async ({ request }) => resetHarness(request));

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
  await expect(dialog).toContainText(
    "Your 2 open positions stay open. When trading is back, your 2 waiting trades and 1 entry by rules can open.",
  );
  await expectAccessible(page, '[role="dialog"]');
  await dialog.getByRole("button", { name: "Close" }).click();

  // What staff wrote for themselves never reaches a user.
  expect(await page.content()).not.toContain("NOTE-FOR-STAFF-ONLY");
  const reply = await page.evaluate(async () => (await fetch("/api/v1/order-guard")).text());
  expect(reply).not.toContain("NOTE-FOR-STAFF-ONLY");

  await resumePlatform(request);
  // The band is looked for once the app has read the guard again, and not only
  // before it has.
  const read = page.waitForResponse((res) => res.url().endsWith("/api/v1/order-guard"));
  await page.reload();
  expect(await (await read).json()).toMatchObject({ data: { kill_switch: { halted: false }, halt: null } });
  await expect(page.getByRole("navigation", { name: "Main" })).toBeVisible();
  await expect(page.getByTestId("platform-halt")).toHaveCount(0);
  expect(watch.problems).toEqual([]);
});

test("turns the Open button off while the platform is halted, and says why", async ({ page, request }) => {
  const watch = await watchPage(page, [POSITIONS, NO_OFFER]);
  // Browser orders are allowed, so that the halt alone is what turns it off.
  await allowBrowserTrading(request);
  await signInAs(page, readSession());

  // The operator has a credential at both venues, and the API's preflight allows
  // the size the form starts with.
  const pair = opportunityHref({ symbol: "BTC/USDT:USDT", longExchange: "bybit", shortExchange: "okx" });
  const open = page.getByRole("button", { name: "Open Position", exact: true }).locator("visible=true");
  const why = page.getByText("Open is off: Gembo has stopped new trades.").locator("visible=true");
  // The pair's open form, once both legs are checked. A phone has it in a tab.
  const showForm = async () => {
    await page.goto(pair);
    if (isPhone(page)) await page.getByTitle("Controls").click();
    await expect(page.getByTitle("Show details").locator("visible=true")).toHaveCount(2);
  };

  await showForm();
  await expect(open).toBeEnabled();

  await haltPlatform(request, { kind: "maintenance", message: "We are moving the database." });
  await showForm();
  await expect(why).toContainText("We are moving the database.");
  await expect(open).toBeDisabled();

  await resumePlatform(request);
  await showForm();
  await expect(open).toBeEnabled();
  await expect(why).toHaveCount(0);
  expect(watch.problems).toEqual([]);
});
