import { expect, test } from "@playwright/test";
import { readSession } from "./support/stack";
import { envelope, signInAs } from "./support/session";
import { watchPage } from "./support/watch";

test("adds, edits, defaults, rotates and removes exchange credentials", async ({ page }) => {
  const watch = await watchPage(page, [/^400 POST .*\/credentials$/]);
  await signInAs(page, readSession());
  await page.getByRole("link", { name: "Account", exact: true }).first().click();

  const firstKey = "replay-only-key-1001";
  const firstSecret = "replay-only-secret";
  const passphrase = "replay-only-passphrase";
  const rotatedKey = "replay-only-key-2002";
  const rotatedSecret = "replay-only-rotation";
  const okx = page.getByRole("region", { name: "OKX" });
  await okx.getByRole("button", { name: "Add OKX credential" }).click();
  let dialog = page.getByRole("dialog");
  await dialog.getByLabel("Title").fill("Browser account");

  const fillKey = async (key: string, secret: string) => {
    await dialog.getByLabel("API key", { exact: true }).fill(key);
    await dialog.getByLabel("API secret", { exact: true }).fill(secret);
    await dialog.getByLabel("Passphrase").fill(passphrase);
  };

  await fillKey(firstKey, firstSecret);
  const credentialsPath = "**/api/v1/account/credentials";
  await page.route(credentialsPath, (route) => route.request().method() === "POST"
    ? route.fulfill({ status: 400, json: envelope(null, { code: "invalid_credential", message: firstSecret }) })
    : route.continue(), { times: 1 });
  await dialog.getByRole("button", { name: "Add credential" }).click();
  await expect(dialog.getByRole("alert")).toContainText("Re-enter the key details");
  await expect(dialog.getByLabel("API key", { exact: true })).toHaveValue("");
  await expect(dialog.getByLabel("API secret")).toHaveValue("");
  await expect(dialog.getByLabel("Passphrase")).toHaveValue("");

  await fillKey(firstKey, firstSecret);
  const created = page.waitForResponse((response) =>
    response.request().method() === "POST" && response.url().endsWith("/account/credentials"));
  await dialog.getByRole("button", { name: "Add credential" }).click();
  const response = await created;
  expect(response.status()).toBe(201);
  expect(await response.text()).not.toContain(firstSecret);
  await expect(okx.getByText("********1001")).toBeVisible();

  await okx.getByRole("button", { name: "Edit Browser account" }).click();
  dialog = page.getByRole("dialog");
  await expect(dialog.getByLabel("API key", { exact: true })).toHaveCount(0);
  await dialog.getByLabel("Title").fill("Renamed account");
  await dialog.getByLabel("Set as default for OKX").check();
  await dialog.getByRole("button", { name: "Save changes" }).click();
  await expect(okx.getByText("Renamed account")).toBeVisible();
  await expect(okx.getByText("Renamed account").locator("..").getByText("Default", { exact: true })).toBeVisible();
  await expect(okx.getByText("Treasury").locator("..").getByText("Default", { exact: true })).toHaveCount(0);
  await expect(okx.getByText("********1001")).toBeVisible();

  await okx.getByRole("button", { name: "Edit Renamed account" }).click();
  await dialog.getByRole("button", { name: "Rotate key" }).click();
  await fillKey(rotatedKey, rotatedSecret);
  await dialog.getByRole("button", { name: "Save changes" }).click();
  await expect(okx.getByText("********2002")).toBeVisible();
  const storage = await page.evaluate(() => JSON.stringify({ localStorage, sessionStorage }));
  for (const value of [firstKey, firstSecret, passphrase, rotatedKey, rotatedSecret]) {
    expect(storage).not.toContain(value);
    expect(page.url()).not.toContain(value);
    expect(await page.content()).not.toContain(value);
  }

  await okx.getByRole("button", { name: "Remove Renamed account" }).click();
  await page.getByRole("alertdialog").getByRole("button", { name: "Cancel" }).click();
  await expect(okx.getByText("Renamed account")).toBeVisible();
  await okx.getByRole("button", { name: "Remove Renamed account" }).click();
  await page.getByRole("alertdialog").getByRole("button", { name: "Remove" }).click();
  await expect(page.getByRole("status").filter({ hasText: "Renamed account was removed." })).toBeVisible();
  await expect(okx.getByText("Renamed account")).toHaveCount(0);
  expect(watch.problems).toEqual([]);
});

// The two of these are wallets: the form names them, and the API refuses a pair
// that is not an address and a private key.
for (const venue of ["Aster", "Hyperliquid"]) {
  test(`adds the account of ${venue} by its two wallets`, async ({ page }) => {
    const watch = await watchPage(page, [/^400 POST .*\/credentials$/]);
    await signInAs(page, readSession());
    await page.getByRole("link", { name: "Account", exact: true }).first().click();
    const region = page.getByRole("region", { name: venue });
    await region.getByRole("button", { name: `Add ${venue} credential` }).click();
    const dialog = page.getByRole("dialog");
    await dialog.getByLabel("Title").fill(`${venue} account`);
    const wallet = "0x" + "1".repeat(36) + "4004";
    const secret = "7".repeat(64);

    await dialog.getByLabel("Main wallet address", { exact: true }).fill(wallet);
    await dialog.getByLabel("API wallet private key", { exact: true }).fill("not-a-key");
    await dialog.getByRole("button", { name: "Add credential" }).click();
    await expect(dialog.getByRole("alert")).toContainText("Re-enter the key details");

    await dialog.getByLabel("Main wallet address", { exact: true }).fill(wallet);
    await dialog.getByLabel("API wallet private key", { exact: true }).fill(secret);
    await dialog.getByRole("button", { name: "Add credential" }).click();
    await expect(region.getByText("********4004")).toBeVisible();
    expect(await page.content()).not.toContain(secret);

    await region.getByRole("button", { name: `Remove ${venue} account` }).click();
    await page.getByRole("alertdialog").getByRole("button", { name: "Remove" }).click();
    await expect(region.getByText(`${venue} account`)).toHaveCount(0);
    expect(watch.problems).toEqual([]);
  });
}

test("rechecks a removal whose response was lost", async ({ page }) => {
  const watch = await watchPage(page, [/^502 DELETE .*\/credentials\//, /^503 GET .*\/credentials$/]);
  await signInAs(page, readSession().second);
  await page.getByRole("link", { name: "Account", exact: true }).first().click();
  await page.getByRole("button", { name: "Add Binance credential" }).click();
  const dialog = page.getByRole("dialog");
  await dialog.getByLabel("Title").fill("Lost response account");
  await dialog.getByLabel("API key", { exact: true }).fill("replay-only-key-3003");
  await dialog.getByLabel("API secret").fill("replay-only-secret");
  await dialog.getByRole("button", { name: "Add credential" }).click();
  await expect(page.getByText("Lost response account", { exact: true })).toBeVisible();

  let deletes = 0;
  await page.route("**/api/v1/account/credentials/*", async (route) => {
    if (route.request().method() !== "DELETE") return route.continue();
    deletes++;
    const upstream = await route.fetch();
    expect(upstream.status()).toBe(204);
    await route.fulfill({ status: 502, body: "Lost upstream response" });
  });
  await page.getByRole("button", { name: "Remove Lost response account" }).click();
  await page.getByRole("alertdialog").getByRole("button", { name: "Remove" }).click();
  await expect(page.getByRole("alert").filter({ hasText: "Removal status unknown" })).toBeVisible();
  await expect(page.getByRole("button", { name: "Remove Lost response account" })).toBeDisabled();
  await page.getByRole("link", { name: "Arbitrage", exact: true }).first().click();
  await page.getByRole("link", { name: "Account", exact: true }).first().click();
  await expect(page.getByRole("alert").filter({ hasText: "Removal status unknown" })).toBeVisible();

  await page.route("**/api/v1/account/credentials", (route) =>
    route.fulfill({ status: 503, json: envelope(null, { code: "account_unavailable", message: "Unavailable" }) }));
  await page.getByRole("button", { name: "Check again" }).click();
  await expect(page.getByRole("alert").filter({ hasText: "Could not load credentials" })).toBeVisible();
  await expect(page.getByRole("alert").filter({ hasText: "Removal status unknown" })).toBeVisible();
  await page.unroute("**/api/v1/account/credentials");

  await page.getByRole("button", { name: "Check again" }).click();
  await expect(page.getByRole("status").filter({ hasText: "Lost response account is no longer listed." })).toBeVisible();
  expect(deletes).toBe(1);
  expect(watch.problems).toEqual([]);
});

test("reads exact balances per credential, currency and venue with reading ages", async ({ page }) => {
  const watch = await watchPage(page);
  await signInAs(page, readSession());
  const collateral = page.getByRole("row").filter({ hasText: "Collateral" });
  const reserve = page.getByRole("row").filter({ hasText: "Reserve" });
  const treasury = page.getByRole("row").filter({ hasText: "Treasury" });
  await expect(collateral).toContainText("1.23456789");
  await expect(collateral).toContainText("USDT");
  await expect(collateral.locator("time")).toHaveText(/^\d+m ago$/);
  await expect(reserve).toContainText("31");
  await expect(reserve.locator("time")).toHaveText(/^\d+h ago$/);
  await expect(treasury).toContainText("USDC");

  const scoped = page.waitForResponse((response) => response.url().endsWith("/exchanges/okx/balances"));
  await page.getByLabel("Venue", { exact: true }).selectOption("okx");
  expect((await scoped).status()).toBe(200);
  await expect(treasury).toBeVisible();
  await expect(collateral).toHaveCount(0);
  await expect(reserve).toHaveCount(0);
  await page.getByLabel("Venue", { exact: true }).selectOption("");
  await expect(collateral).toBeVisible();
  expect(watch.problems).toEqual([]);
});
