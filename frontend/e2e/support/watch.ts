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
 * Starts watching a page. A response the API gives with an error status is not
 * a problem of the page unless the test says so with `expected`: the harness has
 * no database, so the routes that need one answer 503 until the task that builds
 * their screen gives it a store (backend/internal/e2ebrowser).
 */
export async function watchPage(page: Page, expected: RegExp[] = []): Promise<PageWatch> {
  const watch: PageWatch = { problems: [] };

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
    watch.problems.push(`request failed: ${request.method()} ${request.url()} (${request.failure()?.errorText})`);
  });
  return watch;
}
