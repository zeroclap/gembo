import { expect, test } from "@playwright/test";
import { readSession } from "./support/stack";
import { watchPage } from "./support/watch";

const position = "/positions/7ef6512c-d87b-4595-8e7a-508a667a4ea9";
const deal = "/deals/a260be23-f3eb-41b1-8207-2143a2eb5a0f";

test("opens a bookmarked position through sign-in and follows its deal link", async ({ page }) => {
  const watch = await watchPage(page, [/^503 GET \/api\/v1\/positions$/]);
  const operator = readSession();
  await page.goto(position);
  await expect(page).toHaveURL(/\/login$/);
  await page.getByLabel("Email").fill(operator.email);
  await page.getByLabel("Password").fill(operator.password);
  await page.getByRole("button", { name: "Sign in" }).click();

  await expect(page).toHaveURL(position);
  await expect(page.getByRole("heading", { name: "Position · BTC/USDT:USDT" })).toBeVisible();
  await expect(page.getByRole("link", { name: "View opportunity" })).toHaveAttribute("href", /symbol=BTC%2FUSDT%3AUSDT/);
  const dealLink = page.getByRole("link", { name: "View deal" });
  await expect(dealLink).toHaveAttribute("href", deal);
  await dealLink.click();
  await expect(page).toHaveURL(deal);
  await page.reload();
  await expect(page.getByRole("heading", { name: "Deal", exact: true })).toBeVisible();
  await expect(page.getByText("funding|BTC/USDT:USDT|bybit|okx", { exact: true })).toBeVisible();
  await page.getByRole("link", { name: "View position" }).click();
  await expect(page).toHaveURL(position);
  await expect(page.getByRole("heading", { name: "Position · BTC/USDT:USDT" })).toBeVisible();
  expect(watch.problems).toEqual([]);
});
