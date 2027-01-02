import { expect, test, type Page } from "@playwright/test";
import { expectAccessible } from "./support/a11y";
import { envelope, openAccountMenu, signInAs } from "./support/session";
import { readSession } from "./support/stack";
import { watchPage } from "./support/watch";

// The frame of the app (issue #396, part 3): the bar and the menus, a phone's
// navigation, the theme, the sign-in, the states before there is a session, and
// the pages that say there is no page or that one stopped. It runs on a desktop,
// on a phone's size and in the dark theme (playwright.config.ts).

const isPhone = (page: Page) => (page.viewportSize()?.width ?? 0) < 768;

// The old screens ask for positions, which the harness has no store for.
const POSITIONS = /^503 GET \/api\/v1\/positions/;

test("the frame leads to what exists and marks where the user is", async ({ page }) => {
  const watch = await watchPage(page, [POSITIONS]);
  await signInAs(page, readSession());

  const nav = page.getByRole("navigation", { name: "Main" });
  await expect(nav.getByRole("link")).toHaveText(["Trade", "Assets"]);
  await expect(nav.getByRole("link", { name: "Assets" })).toHaveAttribute("aria-current", "page");
  await nav.getByRole("link", { name: "Trade" }).click();
  await expect(page).toHaveURL(/\/arbitrage/);
  await expect(nav.getByRole("link", { name: "Trade" })).toHaveAttribute("aria-current", "page");
  await expect(page.getByTestId("pause-button")).toBeVisible();

  await expectAccessible(page, "header", "nav");
  expect(watch.problems).toEqual([]);
});

test("the menu says who is signed in, what this session may do, and holds the theme", async ({ page }) => {
  const { environment, email } = readSession();
  const watch = await watchPage(page);
  await signInAs(page, readSession());
  await openAccountMenu(page);

  const menu = page.getByRole("dialog");
  await expect(menu).toContainText(email);
  await expect(menu).toContainText(`Signed in to ${environment.toUpperCase()} until`);
  // The browser order switch is off on the harness, as it is by default.
  await expect(menu.getByTestId("browser-orders")).toHaveText("Off");
  await expect(menu).toContainText("switched off on this server");
  await expect(menu.getByRole("link", { name: "Exchanges and keys" })).toBeVisible();
  await expectAccessible(page, '[role="dialog"]');

  const theme = menu.getByRole("radiogroup", { name: "Theme" });
  await theme.getByRole("radio", { name: "Dark" }).click();
  await expect(page.locator("html")).toHaveClass(/dark/);
  await theme.getByRole("radio", { name: "Light" }).click();
  await expect(page.locator("html")).not.toHaveClass(/dark/);
  await expectAccessible(page, '[role="dialog"]');
  await theme.getByRole("radio", { name: "System" }).click();

  if (isPhone(page)) await menu.getByRole("button", { name: "Close menu" }).click();
  else await page.keyboard.press("Escape");
  await expect(page.getByRole("dialog")).toHaveCount(0);
  expect(watch.problems).toEqual([]);
});

test("the sign-in says where the password goes, and what it says passes the check", async ({ page }) => {
  const { environment, email } = readSession();
  const watch = await watchPage(page, [/^401 POST \/api\/v1\/auth\/session$/]);
  await page.goto("/login");
  await expect(page.getByTestId("environment")).toHaveAttribute("data-environment", environment);
  await page.getByLabel("Email").fill(email);
  await page.getByLabel("Password").fill("not the password");
  await page.getByRole("button", { name: "Sign in" }).click();
  await expect(page.getByText("invalid email or password")).toBeVisible();
  await expectAccessible(page);
  expect(watch.problems).toEqual([]);
});

test("nothing is shown while the session cannot be checked", async ({ page }) => {
  const watch = await watchPage(page, [/^503 GET \/api\/v1\/auth\/session$/]);
  await page.route("**/api/v1/auth/session", (route) =>
    route.fulfill({ status: 503, json: envelope(null, { code: "auth_unavailable", message: "try again" }) }),
  );
  await page.goto("/dashboard");
  await expect(page.getByRole("heading", { name: "Gembo cannot check your session" })).toBeVisible();
  await expect(page.getByTestId("signed-in-as")).toHaveCount(0);
  await expectAccessible(page);

  await page.unroute("**/api/v1/auth/session");
  await page.getByRole("button", { name: "Try now" }).click();
  await expect(page).toHaveURL(/\/login$/);
  expect(watch.problems).toEqual([]);
});

test("an address with no page says so, inside the frame", async ({ page }) => {
  const watch = await watchPage(page);
  await signInAs(page, readSession());
  await page.goto("/no-such-page");
  await expect(page.getByRole("heading", { name: "There is no page here" })).toBeVisible();
  await expect(page.getByTestId("pause-button")).toBeVisible();
  await expectAccessible(page);
  await page.getByRole("link", { name: "Go to Trade" }).click();
  await expect(page).toHaveURL(/\/arbitrage/);
  // The trade screen asks for positions, which the harness does not hold.
  expect(watch.problems.filter((p) => !/positions/.test(p))).toEqual([]);
});

test("a page that throws says so and offers to load it again", async ({ page }) => {
  const watch = await watchPage(page);
  await page.goto("/gallery/throw");
  await page.getByRole("button", { name: "Stop this page" }).click();
  await expect(page.getByRole("heading", { name: "This page stopped working" })).toBeVisible();
  await expectAccessible(page);
  await page.getByRole("button", { name: "Load again" }).click();
  await expect(page.getByRole("button", { name: "Stop this page" })).toBeVisible();
  // The browser logs the error that was thrown on purpose, and nothing else.
  expect(watch.problems.filter((p) => !/thrown by the gallery/.test(p))).toEqual([]);
});
