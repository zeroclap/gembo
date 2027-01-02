// What the session tests do again and again (issue #275).

import { expect, type APIRequestContext, type Page } from "@playwright/test";
import { apiURL, type Account } from "./stack";

/** The cookie the API puts the session in. */
export const sessionCookieName = "__Host-gembo_session";

/** Opens the sign-in screen, signs an account in and waits for the dashboard. */
export async function signInAs(page: Page, account: Account) {
  await page.goto("/login");
  await signInHere(page, account);
}

/**
 * Signs an account in at the sign-in screen the page is already showing, without
 * loading anything again: what the app holds in memory (what it has read, what its
 * components keep) is still there, as it is when one person signs out and
 * another signs in at the same screen.
 */
export async function signInHere(page: Page, account: Account) {
  await expect(page).toHaveURL(/\/login$/);
  await page.getByLabel("Email").fill(account.email);
  await page.getByLabel("Password").fill(account.password);
  await page.getByRole("button", { name: "Sign in" }).click();
  await expect(page).toHaveURL(/\/dashboard$/);
  await expect(page.getByTestId("signed-in-as").locator("visible=true")).toHaveText(account.email);
}

/** Opens the menu of the account: of the top bar, or of a phone. */
export async function openAccountMenu(page: Page) {
  await page.getByTestId("account-menu").or(page.getByRole("button", { name: "Menu", exact: true })).click();
}

/** Goes to the account page from the menu, without loading the app again. */
export async function openAccountPage(page: Page) {
  await openAccountMenu(page);
  await page.getByRole("link", { name: "Exchanges and keys" }).click();
  await expect(page).toHaveURL(/\/account$/);
  // The menu holds its own ways to sign out until it has gone.
  await expect(page.getByRole("dialog")).toHaveCount(0);
}

/** Signs out from the account menu. */
export async function signOutOfTheHeader(page: Page) {
  await openAccountMenu(page);
  await page.getByRole("dialog").getByRole("button", { name: "Sign out", exact: true }).click();
  await expect(page).toHaveURL(/\/login$/);
}

/**
 * Another place the user is signed in, as a script is: with the token that
 * POST /v1/auth/login gives, which this machine's browser never sees.
 */
export async function bearerOf(request: APIRequestContext, account: Account): Promise<Record<string, string>> {
  const res = await request.post(`${apiURL}/v1/auth/login`, { data: account });
  expect(res.status(), "the script signs in").toBe(200);
  const body = (await res.json()) as { data: { token: string } };
  return { Authorization: `Bearer ${body.data.token}` };
}

/**
 * Ends every session of the user from another machine: the browser learns of it
 * only when its next request, or its next check of the session, is refused. A
 * sign-in in the same second as this is ended as well (the API's cutoff is in
 * whole seconds), so it waits that second out.
 */
export async function endEverySessionElsewhere(request: APIRequestContext, account: Account) {
  const res = await request.post(`${apiURL}/v1/auth/logout-all`, { headers: await bearerOf(request, account) });
  expect(res.status(), "logout everywhere").toBe(200);
  await new Promise((resolve) => setTimeout(resolve, 1100));
}

/** The envelope of a reply of the API, for a route that a test answers itself. */
export function envelope(data: unknown, error: { code: string; message: string } | null = null) {
  return { data, error, ts: new Date().toISOString() };
}
