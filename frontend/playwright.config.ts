import { defineConfig, devices } from "@playwright/test";
import { apiPort, apiURL, appPort, appURL, sessionFile } from "./e2e/support/stack";

// The browser tests of the operator's app (issue #273). They run against the
// real API handlers over recorded market data, with no order sent and no venue
// read: see ../backend/internal/e2ebrowser. Playwright starts both and stops
// both, so that `npm run test:e2e` is the whole of it. It needs the Go
// toolchain and redis-server in PATH (README.md).

// An installed browser other than the one this version of Playwright downloads,
// by its path. Left unset, Playwright uses its own.
const chromium = process.env.E2E_CHROMIUM_PATH;

const FRAME_TESTS = /(frame|gallery|trading-pause)\.spec\.ts/;

export default defineConfig({
  testDir: "./e2e",
  // One stack, and one user in it: the tests of a file run in order, and files
  // run one after the other, until a test needs a user of its own.
  fullyParallel: false,
  workers: 1,
  forbidOnly: !!process.env.CI,
  retries: 0,
  reporter: process.env.CI ? [["list"], ["github"]] : "list",
  timeout: 30_000,
  expect: { timeout: 10_000 },
  use: {
    baseURL: appURL,
    // Off, since a trace costs a third of the run's CPU. Run a failing test again
    // with --trace on.
    trace: "off",
    launchOptions: chromium ? { executablePath: chromium } : {},
  },
  // The whole of the app on a desktop; the frame, the pause, the halt and the
  // shared components also on a phone's size and in the dark theme.
  projects: [
    { name: "chromium", use: { ...devices["Desktop Chrome"] } },
    { name: "phone", testMatch: FRAME_TESTS, use: { ...devices["Pixel 7"] } },
    { name: "dark", testMatch: FRAME_TESTS, use: { ...devices["Desktop Chrome"], colorScheme: "dark" } },
  ],
  webServer: [
    {
      // The API: the replay collector and worker over Redis, and the real
      // handlers with one user. It is stopped with SIGTERM and given time,
      // since it stops its own processes and a kill would leave them behind.
      command:
        `make -s e2e-browser-build && exec ./bin/e2e-browser -bin-dir bin/e2e ` +
        `-listen 127.0.0.1:${apiPort} -web-origin ${appURL} -session-file ${sessionFile}`,
      cwd: "../backend",
      url: `${apiURL}/v1/health`,
      timeout: 240_000,
      reuseExistingServer: false,
      gracefulShutdown: { signal: "SIGTERM", timeout: 20_000 },
      stdout: "pipe",
      stderr: "pipe",
    },
    {
      // The app, built for production as it would be deployed, against that API.
      // The rewrite of /api to the API is fixed by the build (next.config.ts).
      command: `npm run build && npm run start -- --hostname 127.0.0.1 --port ${appPort}`,
      url: `${appURL}/login`,
      timeout: 240_000,
      reuseExistingServer: false,
      gracefulShutdown: { signal: "SIGTERM", timeout: 10_000 },
      // The build that is tested also holds the gallery of the shared
      // components, which a release build does not (next.config.ts).
      env: { GEMBO_API_URL: apiURL, GEMBO_GALLERY: "1" },
    },
  ],
});
