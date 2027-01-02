import { expect, test } from "@playwright/test";
import { expectAccessible } from "./support/a11y";
import { watchPage } from "./support/watch";

// The gallery of the shared components (issue #396): every state of each, which
// passes the contrast check in both themes. The build under test has it; a
// release build does not.

test("the gallery passes the accessibility check, contrast included, in both themes", async ({ page }) => {
  const watch = await watchPage(page);
  await page.goto("/gallery");
  await expect(page.getByTestId("gallery")).toBeVisible();
  const theme = page.getByRole("radiogroup", { name: "Theme" });

  for (const name of ["Light", "Dark"]) {
    await theme.getByRole("radio", { name }).click();
    await expect(page.locator("html")).toHaveClass(name === "Dark" ? /dark/ : /^(?!.*dark)/);
    await expectAccessible(page);
  }
  expect(watch.problems).toEqual([]);
});

test("a figure that is not known, not offered or not loaded is not shown as a number", async ({ page }) => {
  const watch = await watchPage(page);
  await page.goto("/gallery");

  const row = (label: string) => page.getByRole("row", { name: new RegExp(`^${label}`) });
  await expect(row("Known")).toContainText("$1,234,567.89");
  await expect(row("Below zero")).toContainText("−4.28%");
  await expect(row("Below zero")).toContainText("−4.275 BTC");
  await expect(row("Zero")).toContainText("$0.00");
  await expect(row("Old")).toContainText("42 s old");
  await expect(row("Loading").locator('[data-figure="loading"]')).toHaveCount(5);
  for (const label of ["Loading", "Unknown", "Unavailable"]) {
    await expect(row(label).locator("td").first()).not.toContainText(/\d/);
  }
  await expect(row("Unknown")).toContainText("Not known");
  await expect(row("Unavailable")).toContainText("Not available");
  expect(watch.problems).toEqual([]);
});
