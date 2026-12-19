import { expect, test } from "@playwright/test";
import { watchPage } from "./support/watch";

// The Content Security Policy is on the pages themselves, as served (issue #273,
// lib/csp.ts), and not only in the code that builds it.

const policyOf = async (response: { headers(): Record<string, string> }) => response.headers()["content-security-policy"] ?? "";

test("every page is served with a strict policy and a nonce of its own", async ({ request }) => {
  const first = await request.get("/login");
  const second = await request.get("/login");
  const policy = await policyOf(first);

  const directive = (name: string) => policy.split(";").map((d) => d.trim()).find((d) => d.startsWith(`${name} `)) ?? "";

  // Scripts only with the nonce of the request, never inline without it and
  // never evaluated, and no origin other than this one is named anywhere.
  expect(directive("script-src")).toMatch(/'nonce-[A-Za-z0-9+/=]{20,}'/);
  expect(directive("script-src")).toContain("'strict-dynamic'");
  expect(directive("script-src")).not.toContain("'unsafe-inline'");
  expect(directive("script-src")).not.toContain("'unsafe-eval'");
  expect(directive("style-src")).not.toContain("'unsafe-inline'");
  expect(policy).not.toMatch(/https?:|\*/);
  for (const name of ["default-src", "connect-src", "object-src", "base-uri", "form-action", "frame-ancestors"]) {
    expect(directive(name), `${name} is set`).not.toBe("");
  }
  expect(directive("object-src")).toBe("object-src 'none'");
  expect(directive("frame-ancestors")).toBe("frame-ancestors 'none'");

  // Every script of the page carries that nonce, and a second request has another.
  const nonce = /'nonce-([^']+)'/.exec(policy)?.[1];
  const html = await first.text();
  const scripts = [...html.matchAll(/<script\b[^>]*>/g)].map((m) => m[0]);
  expect(scripts.length).toBeGreaterThan(0);
  for (const tag of scripts) expect(tag, "a script without the nonce of the request").toContain(`nonce="${nonce}"`);
  expect(/'nonce-([^']+)'/.exec(await policyOf(second))?.[1]).not.toBe(nonce);
});

test("a nonce sent by the client is not the one the page carries", async ({ request }) => {
  const response = await request.get("/login", { headers: { "x-nonce": "chosen-by-the-client", "content-security-policy": "default-src *" } });
  const policy = await policyOf(response);
  expect(policy).not.toContain("chosen-by-the-client");
  expect(policy).not.toContain("default-src *");
  expect(await response.text()).not.toContain("chosen-by-the-client");
});

// What the policy is for: markup that gets into a page, by a flaw of ours or of a
// library of ours, must not run. The browser says it refused, and the script did not run.
test("markup that is put into a page cannot run script", async ({ page }) => {
  const watch = await watchPage(page);
  await page.goto("/login");
  await page.evaluate(() => {
    document.body.insertAdjacentHTML("beforeend", '<img src="data:image/gif;base64,R0lGODlhAQABAAAAACw=" onload="window.__handler = true">');
    document.body.insertAdjacentHTML("beforeend", '<a id="injected" href="javascript:window.__jsurl = true">x</a>');
    (document.getElementById("injected") as HTMLAnchorElement).click();
  });
  await expect.poll(() => watch.problems.filter((p) => p.startsWith("CSP violation")).length).toBe(2);

  const ran = await page.evaluate(() => {
    const w = window as unknown as Record<string, unknown>;
    return [w.__handler, w.__jsurl];
  });
  expect(ran).toEqual([undefined, undefined]);
  expect(watch.problems.join("\n")).toContain("script-src-attr");
  expect(watch.problems.join("\n")).toContain("script-src-elem");
});
