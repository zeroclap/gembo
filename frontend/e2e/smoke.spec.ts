import { expect, test } from "@playwright/test";
import { readSession } from "./support/stack";
import { watchPage } from "./support/watch";

// The one smoke test of the browser harness (issue #273): the app, built for
// production, loads and an operator signs in to the real API, which is the
// route POST /v1/auth/login of the coverage lists (route_coverage_test.go).

test("the app loads and an operator signs in", async ({ page }) => {
  // No response of the API may be an error, and nothing may be logged: the
  // dashboard asks for what the harness serves, which is market data and the
  // account's balances. (Where a screen asks for what the harness has no store
  // for, such as positions, a test of that screen says which answers it expects.)
  const watch = await watchPage(page);
  const session = readSession();

  // The app takes an operator who is not signed in to the sign-in.
  await page.goto("/");
  await expect(page).toHaveURL(/\/login$/);
  await expect(page.getByRole("heading", { name: "Gembo" })).toBeVisible();

  await page.getByLabel("Email").fill(session.email);
  await page.getByLabel("Password").fill(session.password);
  await page.getByRole("button", { name: "Sign in" }).click();

  // Signed in: the app moves to the dashboard and shows its navigation, and not
  // the form.
  await expect(page).toHaveURL(/\/dashboard$/);
  await expect(page.getByRole("link", { name: "Arbitrage" }).first()).toBeVisible();
  await expect(page.getByLabel("Password")).toHaveCount(0);

  // The API accepts what the app sends as its token: a route that needs one.
  const account = await page.evaluate(async () => {
    const token = (JSON.parse(localStorage.getItem("gembo-auth") ?? "{}") as { state?: { token?: string } }).state?.token;
    const res = await fetch("/api/v1/account", { headers: { Authorization: `Bearer ${token}` } });
    return { status: res.status, body: (await res.json()) as { data?: { email?: string } } };
  });
  expect(account.status).toBe(200);
  expect(account.body.data?.email).toBe(session.email);

  // Whatever the dashboard asked for as it loaded has been answered.
  await page.waitForLoadState("networkidle");
  expect(watch.problems).toEqual([]);
});

test("a wrong password is refused and the operator stays at the sign-in", async ({ page }) => {
  const watch = await watchPage(page, [/^401 POST \/api\/v1\/auth\/login$/]);
  const session = readSession();

  await page.goto("/login");
  await page.getByLabel("Email").fill(session.email);
  await page.getByLabel("Password").fill("not the password");
  await page.getByRole("button", { name: "Sign in" }).click();

  await expect(page.getByText("invalid email or password")).toBeVisible();
  await expect(page).toHaveURL(/\/login$/);
  expect(watch.problems).toEqual([]);
});
