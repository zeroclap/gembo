// The accessibility check of the frame, the dialogs and the shared components
// (issue #396): the automatic rules of WCAG 2.1 A and AA, contrast included.
// The screens that #278 to #283 rebuild are not held to it yet.

import AxeBuilder from "@axe-core/playwright";
import { expect, type Page } from "@playwright/test";

const TAGS = ["wcag2a", "wcag2aa", "wcag21a", "wcag21aa"];

/** Waits for what fades or slides in to arrive: a colour half way there is not
 * the colour that is read. An animation that never ends is not waited for. */
async function settled(page: Page) {
  await page.evaluate(() =>
    Promise.all(
      document
        .getAnimations()
        .filter((animation) => animation.effect?.getComputedTiming().endTime !== Infinity)
        .map((animation) => animation.finished.catch(() => undefined)),
    ),
  );
}

/** Fails on a violation inside the parts named, or on the whole page. */
export async function expectAccessible(page: Page, ...parts: string[]) {
  await settled(page);
  let builder = new AxeBuilder({ page }).withTags(TAGS);
  for (const part of parts) builder = builder.include(part);
  const { violations } = await builder.analyze();
  expect(
    violations.map((v) => `${v.id}: ${v.help} (${v.nodes.map((n) => n.target.join(" ")).join(", ")})`),
  ).toEqual([]);
}
