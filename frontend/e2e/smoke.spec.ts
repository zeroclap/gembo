import { expect, test } from "@playwright/test";
import { readSession } from "./support/stack";
import { watchPage } from "./support/watch";

// The smoke test of the browser harness (issue #273): the app, built for
// production, loads and an operator signs in to the real API. The browser's
// sign-in is POST /v1/auth/session, which keeps the token in a cookie that no
// script can read (issue #275); e2e/session.spec.ts tests the session itself.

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
  await expect(page.getByRole("heading", { name: "Sign in" })).toBeVisible();

  await page.getByLabel("Email").fill(session.email);
  await page.getByLabel("Password").fill(session.password);
  await page.getByRole("button", { name: "Sign in" }).click();

  // Signed in: the app moves to the dashboard and shows its navigation, and not
  // the form.
  await expect(page).toHaveURL(/\/dashboard$/);
  await expect(page.getByRole("link", { name: "Trade", exact: true })).toBeVisible();
  await expect(page.getByLabel("Password")).toHaveCount(0);

  // The API accepts the session the browser holds, on a route that needs one.
  const account = await page.evaluate(async () => {
    const res = await fetch("/api/v1/account");
    return { status: res.status, body: (await res.json()) as { data?: { email?: string } } };
  });
  expect(account.status).toBe(200);
  expect(account.body.data?.email).toBe(session.email);

  // Whatever the dashboard asked for as it loaded has been answered.
  await page.waitForLoadState("networkidle");
  expect(watch.problems).toEqual([]);
});

test("a wrong password is refused and the operator stays at the sign-in", async ({ page }) => {
  const watch = await watchPage(page, [/^401 POST \/api\/v1\/auth\/session$/]);
  const session = readSession();

  await page.goto("/login");
  await page.getByLabel("Email").fill(session.email);
  await page.getByLabel("Password").fill("not the password");
  await page.getByRole("button", { name: "Sign in" }).click();

  await expect(page.getByText("invalid email or password")).toBeVisible();
  await expect(page).toHaveURL(/\/login$/);
  expect(watch.problems).toEqual([]);
});
