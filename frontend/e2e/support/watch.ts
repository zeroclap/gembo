// What a page says is wrong with it while a test runs (issue #273): a script
// error, an error in the console, and above all a Content Security Policy
// violation, which is how a script or style the policy refuses shows up.

import type { Page } from "@playwright/test";

export interface PageWatch {
  /** What went wrong so far, one line each. */
  problems: string[];
}

// Reported from the page through a binding, which survives a navigation, and not
// kept in the page, which does not.
const reportBinding = "gemboReportProblem";

/**
 * What the API answers by design, and the page is not at fault for (issue #275):
 * a page that is not signed in asks who it is signed in as, and is told that
 * nobody is, which is a 401. It is how the app finds out that it must show the
 * sign-in.
 */
const byDesign = [/^401 GET \/api\/v1\/auth\/session$/];

/**
 * Starts watching a page. A response the API gives with an error status is not
 * a problem of the page unless the test says so with `expected`: the harness has
 * no database, so the routes that need one answer 503 until the task that builds
 * their screen gives it a store (backend/internal/e2ebrowser). A request that the
 * page itself cancels (it leaves, or its session changes, which cancels what is
 * in flight) is not a failure.
 */
export async function watchPage(page: Page, expected: RegExp[] = []): Promise<PageWatch> {
  const watch: PageWatch = { problems: [] };
  expected = [...byDesign, ...expected];

  await page.exposeFunction(reportBinding, (line: string) => {
    watch.problems.push(line);
  });
  await page.addInitScript((binding) => {
    document.addEventListener("securitypolicyviolation", (event) => {
      const report = (window as unknown as Record<string, (line: string) => void>)[binding];
      report(`CSP violation: ${event.violatedDirective} blocked ${event.blockedURI || "inline"} (${event.sourceFile}:${event.lineNumber})`);
    });
  }, reportBinding);

  page.on("pageerror", (error) => watch.problems.push(`page error: ${error.message}`));
  page.on("console", (message) => {
    if (message.type() !== "error") return;
    const text = message.text();
    // The browser logs a failed request itself; the response below says which.
    if (/^Failed to load resource/.test(text)) return;
    watch.problems.push(`console error: ${text}`);
  });
  page.on("response", (response) => {
    const url = new URL(response.url());
    if (response.status() < 400 || !url.pathname.startsWith("/api/")) return;
    const line = `${response.status()} ${response.request().method()} ${url.pathname}`;
    if (!expected.some((pattern) => pattern.test(line))) watch.problems.push(`unexpected response: ${line}`);
  });
  page.on("requestfailed", (request) => {
    if (request.failure()?.errorText === "net::ERR_ABORTED") return;
    watch.problems.push(`request failed: ${request.method()} ${request.url()} (${request.failure()?.errorText})`);
  });
  return watch;
}
