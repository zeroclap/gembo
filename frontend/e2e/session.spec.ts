import http from "node:http";
import { expect, test, type APIRequestContext, type BrowserContext, type Page } from "@playwright/test";
import {
  bearerOf,
  endEverySessionElsewhere,
  envelope,
  sessionCookieName,
  signInAs,
  signInHere,
  signOutOfTheHeader,
  openAccountMenu,
  openAccountPage,
} from "./support/session";
import { apiURL, appPort, appURL, readSession, type Account } from "./support/stack";
import { watchPage, type PageWatch } from "./support/watch";

// The browser's session (issue #275, task 4 of epic #270): sign-in, who and where
// the app is signed in, what happens when the session ends or cannot be checked,
// and that nothing of one session reaches the next. They run against the real API
// handlers, so the API's own checks (token id, denylist, logout everywhere, a
// deleted user) are the ones that end a session here. These are the tests that
// make POST and GET /v1/auth/session, GET /v1/account and the two logouts count
// as covered (route_coverage_test.go).

/** The users of the run and the environment the API says it is. The file the
 * harness writes them to does not exist until Playwright has started it, so a
 * test reads it when it runs and not when the spec is loaded. */
function run() {
  const session = readSession();
  return { session, first: { email: session.email, password: session.password }, second: session.second };
}

// What a script on the page could use to speak for the operator: a signed token.
const looksLikeAToken = /eyJ[A-Za-z0-9_-]{8,}\.[A-Za-z0-9_-]{8,}\./;

interface Reading {
  cookie: string;
  local: Record<string, string>;
  sessionStorage: Record<string, string>;
}

/** Everything a script on the page can read of the browser's storage. */
async function readStorage(page: Page): Promise<Reading> {
  return page.evaluate(() => ({
    cookie: document.cookie,
    local: Object.fromEntries(Object.entries(localStorage)),
    sessionStorage: Object.fromEntries(Object.entries(window.sessionStorage)),
  }));
}

test("signing in keeps the session where no script can read it", async ({ page, context }) => {
  const { session, first } = run();
  const watch = await watchPage(page);

  await page.goto("/login");
  await page.getByLabel("Email").fill(first.email);
  await page.getByLabel("Password").fill(first.password);
  const [reply] = await Promise.all([
    page.waitForResponse((r) => r.url().endsWith("/api/v1/auth/session") && r.request().method() === "POST"),
    page.getByRole("button", { name: "Sign in" }).click(),
  ]);
  await expect(page).toHaveURL(/\/dashboard$/);

  // The reply says who and where, and holds no token.
  expect(reply.status()).toBe(200);
  const body = await reply.text();
  expect(body).not.toMatch(looksLikeAToken);
  expect(body).not.toContain('"token"');
  const served = JSON.parse(body) as { data: { user: { email: string }; environment: string; expires_at: string } };
  expect(served.data.user.email).toBe(first.email);
  expect(served.data.environment).toBe(session.environment);
  expect(Date.parse(served.data.expires_at)).toBeGreaterThan(Date.now());

  // The session is a cookie with every flag that keeps it from a script, from
  // another site and from another subdomain.
  const cookies = await context.cookies();
  const held = cookies.find((c) => c.name === sessionCookieName);
  expect(held, "the API set the session cookie").toBeDefined();
  expect(held).toMatchObject({ httpOnly: true, secure: true, sameSite: "Strict", path: "/" });
  expect(held?.value).toMatch(looksLikeAToken); // the cookie holds the token: the page cannot read it

  // Nothing a script can read holds it, and the old place for it is gone.
  await page.waitForLoadState("networkidle");
  const storage = await readStorage(page);
  expect(storage.cookie).not.toContain(sessionCookieName);
  expect(JSON.stringify(storage)).not.toMatch(looksLikeAToken);
  expect(storage.local["gembo-auth"]).toBeUndefined();
  expect(JSON.stringify(storage)).not.toContain(held?.value ?? "no cookie");

  expect(watch.problems).toEqual([]);
});

test("the environment and the user are shown as the API says them, on every screen", async ({ page }) => {
  const { session, first } = run();
  const watch = await watchPage(page, [/^503 GET \/api\/v1\/positions/]);

  // Before there is a session, the sign-in says where the password is going.
  await page.goto("/login");
  await expect(page.getByTestId("environment")).toHaveAttribute("data-environment", session.environment);

  // That is the API's word: an API that says another thing is believed, whatever
  // address the app was opened at.
  await page.route("**/api/v1/health", (route) =>
    route.fulfill({ json: envelope({ status: "ok", environment: "prod" }) }),
  );
  await page.reload();
  await expect(page.getByTestId("environment")).toHaveAttribute("data-environment", "prod");
  await page.unroute("**/api/v1/health");

  await signInAs(page, first);
  for (const screen of ["/dashboard", "/arbitrage", "/account"]) {
    await page.goto(screen);
    await expect(page.getByTestId("environment").first()).toHaveAttribute("data-environment", session.environment);
    await expect(page.getByTestId("environment").first()).toHaveText(session.environment.toUpperCase());
    await expect(page.getByTestId("signed-in-as").first()).toHaveText(first.email);
  }

  // The same on a screen too narrow for the top bar.
  await page.setViewportSize({ width: 390, height: 800 });
  await expect(page.getByTestId("environment").locator("visible=true").first()).toBeVisible();
  await expect(page.getByTestId("signed-in-as").locator("visible=true").first()).toHaveText(first.email);

  expect(watch.problems).toEqual([]);
});

test("the account screen says who the session is for and until when", async ({ page }) => {
  const { first } = run();
  const watch = await watchPage(page);
  await signInAs(page, first);
  await openAccountPage(page);
  await expect(page).toHaveURL(/\/account$/);

  // GET /v1/account: the profile; GET /v1/auth/session: the session.
  await expect(page.getByText(first.email, { exact: true }).first()).toBeVisible();
  await expect(page.getByTestId("session-user")).toHaveText(first.email);
  await expect(page.getByTestId("session-expiry")).not.toBeEmpty();
  expect(watch.problems).toEqual([]);
});

test("signing out ends the session at the API, and the cookie with it", async ({ page, context, request }) => {
  const { first } = run();
  const watch = await watchPage(page);
  await signInAs(page, first);
  const before = (await context.cookies()).find((c) => c.name === sessionCookieName);
  expect(before).toBeDefined();

  await signOutOfTheHeader(page);
  await expect(page.getByTestId("signed-out-reason")).toHaveText("You signed out.");
  expect((await context.cookies()).find((c) => c.name === sessionCookieName)).toBeUndefined();

  // The token the cookie held is ended at the API, not only forgotten here.
  const reuse = await request.get(`${apiURL}/v1/account`, { headers: { Authorization: `Bearer ${before?.value}` } });
  expect(reuse.status()).toBe(401);

  // And another page of the app is not let in on the strength of what it kept.
  await page.goto("/dashboard");
  await expect(page).toHaveURL(/\/login$/);
  expect(watch.problems).toEqual([]);
});

test("signing out everywhere ends the sessions of every machine, after a confirmation", async ({
  page,
  context,
  request,
}) => {
  const { second } = run();
  const watch = await watchPage(page, [/^401 GET \/api\/v1\/auth\/session$/]);
  await signInAs(page, second);

  // Another machine of the same user, signed in with a token.
  const token = (await (await request.post(`${apiURL}/v1/auth/login`, { data: second })).json()) as {
    data: { token: string };
  };
  const elsewhere = { Authorization: `Bearer ${token.data.token}` };
  expect((await request.get(`${apiURL}/v1/account`, { headers: elsewhere })).status()).toBe(200);

  await openAccountPage(page);
  await page.getByRole("button", { name: "Sign out everywhere" }).click();
  // Asked first: nothing is ended by the button, and it can be called off.
  await expect(page.getByRole("alertdialog")).toContainText("every session of");
  expect((await request.get(`${apiURL}/v1/account`, { headers: elsewhere })).status()).toBe(200);
  await page.getByRole("button", { name: "Cancel" }).click();
  await expect(page.getByRole("alertdialog")).toHaveCount(0);
  expect((await request.get(`${apiURL}/v1/account`, { headers: elsewhere })).status()).toBe(200);

  await page.getByRole("button", { name: "Sign out everywhere" }).click();
  await page.getByRole("button", { name: "Confirm: sign out everywhere" }).click();
  await expect(page).toHaveURL(/\/login$/);
  expect((await context.cookies()).find((c) => c.name === sessionCookieName)).toBeUndefined();
  expect((await request.get(`${apiURL}/v1/account`, { headers: elsewhere })).status()).toBe(401);

  await page.waitForTimeout(1100); // a sign-in in the second of the cutoff is ended too
  expect(watch.problems).toEqual([]);
});

/**
 * Deletes the exchange accounts and the workspaces of a user, as a script does
 * with a token: whatever state the browser is in, and whatever an earlier run
 * that failed left behind.
 */
async function wipeDataOf(request: APIRequestContext, account: Account) {
  const headers = await bearerOf(request, account);
  const list = (await (await request.get(`${apiURL}/v1/account/credentials`, { headers })).json()) as {
    data?: { id: string; title: string }[];
  };
  for (const c of list.data ?? []) {
    if (c.title === "FIRST-USERS-ACCOUNT") await request.delete(`${apiURL}/v1/account/credentials/${c.id}`, { headers });
  }
  await request.put(`${apiURL}/v1/account/workspaces`, { headers, data: { workspaces: [] } });
}

async function isolation(
  page: Page,
  context: BrowserContext,
  first: Account,
  second: Account,
  watch: PageWatch,
) {
  // The first user has data of their own: on the server, in the app's storage and
  // in what the app has read and kept (the exchange accounts, below).
  const saved = await page.evaluate(async () => {
    const post = (path: string, body: unknown, method = "POST") =>
      fetch(`/api/v1${path}`, { method, headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) });
    const credential = await post("/account/credentials", {
      exchange_id: "binance",
      title: "FIRST-USERS-ACCOUNT",
      api_key: "FIRSTKEYFIRSTKEY1234",
      api_secret: "first-secret",
      is_default: true,
    });
    const workspaces = await post(
      "/account/workspaces",
      { workspaces: [{ id: "w1", symbol: "FIRSTONLY/USDT:USDT", long_exchange: "bybit", short_exchange: "okx" }] },
      "PUT",
    );
    localStorage.setItem(
      "arbitrage_workspaces_v1",
      JSON.stringify([{ id: "w1", symbol: "FIRSTONLY/USDT:USDT", longExchange: "bybit", shortExchange: "okx" }]),
    );
    localStorage.setItem("arbitrage_active_workspace_v1", "w1");
    sessionStorage.setItem("scratch", "FIRSTONLY");
    return { credential: credential.status, workspaces: workspaces.status };
  });
  expect(saved).toEqual({ credential: 201, workspaces: 200 });
  await openAccountPage(page);
  await expect(page.getByText("FIRST-USERS-ACCOUNT")).toBeVisible();

  // Signing out forgets all of it in the browser.
  await signOutOfTheHeader(page);
  let storage = await readStorage(page);
  expect(storage.local["arbitrage_workspaces_v1"]).toBeUndefined();
  expect(storage.local["arbitrage_active_workspace_v1"]).toBeUndefined();
  expect(storage.sessionStorage).toEqual({});

  // The second user signs in at the same screen, with nothing loaded again, and
  // the exchange accounts they ask for are slow to arrive: what the first user's
  // screen held must not be shown while they do.
  let answered = 0;
  await page.route("**/api/v1/account/credentials", async (route) => {
    await new Promise((resolve) => setTimeout(resolve, 1500));
    answered++;
    await route.continue();
  });
  await signInHere(page, second);
  await openAccountPage(page);
  await expect(page).toHaveURL(/\/account$/);
  await page.waitForTimeout(700);
  expect(answered, "the second user's accounts are still on their way").toBe(0);
  await expect(page.getByText("FIRST-USERS-ACCOUNT")).toHaveCount(0);
  await expect.poll(() => answered).toBeGreaterThan(0);
  await expect(page.getByText("FIRST-USERS-ACCOUNT")).toHaveCount(0);
  await page.unroute("**/api/v1/account/credentials");

  // Nothing of the first user: not on the page, not in storage, not on the server.
  expect(await page.content()).not.toContain(first.email);
  storage = await readStorage(page);
  expect(JSON.stringify(storage)).not.toContain("FIRSTONLY");
  const mine = await page.evaluate(async () => {
    const res = await fetch("/api/v1/account/workspaces");
    return ((await res.json()) as { data: unknown[] }).data;
  });
  expect(mine).toEqual([]);

  // After a reload, and with the network lost, nothing is served from a copy.
  await page.reload();
  await expect(page.getByTestId("signed-in-as").first()).toHaveText(second.email);
  expect(await page.content()).not.toContain("FIRST-USERS-ACCOUNT");
  expect(
    await page.evaluate(async () => ({
      workers: (await navigator.serviceWorker.getRegistrations()).length,
      caches: await caches.keys(),
    })),
  ).toEqual({ workers: 0, caches: [] });
  await context.setOffline(true);
  await expect(page.reload()).rejects.toThrow();
  await context.setOffline(false);

  expect(watch.problems.filter((p) => !/request failed/.test(p))).toEqual([]);
}

test("a second user never receives what the first one had", async ({ page, context, request }) => {
  const { first, second } = run();
  const watch = await watchPage(page);
  await wipeDataOf(request, first); // what an earlier run that failed may have left
  try {
    await signInAs(page, first);
    await isolation(page, context, first, second, watch);
  } finally {
    // Whatever happened, what the first user stored goes, for the tests that follow.
    await wipeDataOf(request, first);
  }
});

test("a session ended from another machine is refused on the next request, and tells why", async ({
  page,
  context,
  request,
}) => {
  const { second } = run();
  const watch = await watchPage(page, [/^401 /]);
  await signInAs(page, second);

  await endEverySessionElsewhere(request, second);

  // The next read of the app is refused, and the app leaves for the sign-in.
  await openAccountMenu(page);
  await page.getByRole("link", { name: "Exchanges and keys" }).click();
  await expect(page).toHaveURL(/\/login$/);
  await expect(page.getByTestId("signed-out-reason")).toContainText("Your session was ended");
  // The API told the browser to drop the cookie it refused.
  expect((await context.cookies()).find((c) => c.name === sessionCookieName)).toBeUndefined();
  // And nothing of the session is left to read.
  expect(JSON.stringify(await readStorage(page))).not.toContain(second.email);
  expect(watch.problems).toEqual([]);
});

test("an open feed ends when its session does", async ({ page, request }) => {
  const { second } = run();
  const watch = await watchPage(page);
  await signInAs(page, second);

  // The feed is opened through the app's own origin: the browser sends the cookie
  // and the app's origin, and the app forwards the upgrade to the API.
  await page.evaluate(() => {
    const w = window as unknown as { __feed: { opened: boolean; closed: number | null } };
    w.__feed = { opened: false, closed: null };
    const ws = new WebSocket(`ws://${location.host}/api/v1/arbitrage/ws`);
    ws.onopen = () => {
      w.__feed.opened = true;
    };
    ws.onclose = (e) => {
      w.__feed.closed = e.code;
    };
  });
  const feed = () => page.evaluate(() => (window as unknown as { __feed: { opened: boolean; closed: number | null } }).__feed);
  await expect.poll(async () => (await feed()).opened, { message: "the feed opens with a session" }).toBe(true);
  expect((await feed()).closed).toBeNull();

  await endEverySessionElsewhere(request, second);

  // The API ends the socket, saying that the session ended (4401) and not that it
  // could not tell (4503), within a few of its checks.
  await expect.poll(async () => (await feed()).closed, { timeout: 15_000 }).toBe(4401);
  expect(watch.problems).toEqual([]);
});

test("a feed is not opened without a session, or from another origin", async ({ browser, page }) => {
  const { first } = run();
  await watchPage(page);
  await signInAs(page, first);

  const attempt = (target: Page) =>
    target.evaluate(
      (url) =>
        new Promise<{ opened: boolean; closed: number }>((resolve) => {
          let opened = false;
          const ws = new WebSocket(url);
          ws.onopen = () => {
            opened = true;
            ws.close();
          };
          ws.onclose = (e) => resolve({ opened, closed: e.code });
        }),
      `ws://127.0.0.1:${appPort}/api/v1/arbitrage/ws`,
    );

  // A browser with no session: refused, and never opened.
  const stranger = await browser.newContext();
  const strangerPage = await stranger.newPage();
  await strangerPage.goto("/login");
  expect((await attempt(strangerPage)).opened).toBe(false);
  await stranger.close();

  // A page of another origin, in the browser that is signed in: the browser sends
  // the cookie (it is the same site), and the API refuses the origin.
  const attacker = await startAttacker();
  try {
    await page.goto(attacker.url);
    expect((await attempt(page)).opened).toBe(false);
  } finally {
    await attacker.stop();
  }

  // The same, from the app: it opens.
  await page.goto("/dashboard");
  expect((await attempt(page)).opened).toBe(true);
});

/** A page of another origin on this machine: another port of the same host, which
 * the browser's rules about sites do not keep from sending the session cookie. */
async function startAttacker() {
  const port = appPort + 1;
  const server = http.createServer((_, res) => {
    res.setHeader("Content-Type", "text/html");
    res.end("<!doctype html><title>another origin</title><p>another origin</p>");
  });
  await new Promise<void>((resolve) => server.listen(port, "127.0.0.1", resolve));
  return {
    url: `http://127.0.0.1:${port}/`,
    stop: () => new Promise<void>((resolve) => server.close(() => resolve())),
  };
}

test("a write from another origin is refused, though the browser sends the session", async ({ page }) => {
  const { first } = run();
  const watch = await watchPage(page);
  await signInAs(page, first);

  const credential = {
    exchange_id: "binance",
    title: "PLANTED-BY-ANOTHER-ORIGIN",
    api_key: "ATTACKERKEYATTACKERKEY1",
    api_secret: "attacker-secret",
    is_default: false,
  };

  // A page cannot read the reply of a cross-origin request that the API does not
  // allow (and the browser reports no response for it), so what the browser sent
  // and what the API answered is read from the network layer: the DevTools
  // protocol sees both.
  const cdp = await page.context().newCDPSession(page);
  await cdp.send("Network.enable");
  const sent = new Map<string, { url: string; method: string; headers: Record<string, string> }>();
  const sentExtra = new Map<string, Record<string, string>>();
  const answered = new Map<string, number>();
  cdp.on("Network.requestWillBeSent", (e) =>
    sent.set(e.requestId, { url: e.request.url, method: e.request.method, headers: e.request.headers }),
  );
  cdp.on("Network.requestWillBeSentExtraInfo", (e) => sentExtra.set(e.requestId, e.headers));
  cdp.on("Network.responseReceivedExtraInfo", (e) => answered.set(e.requestId, e.statusCode));

  // A simple cross-origin request: no preflight, the cookie sent, the body read
  // as JSON whatever its type says. Only the API's check of the origin stops it.
  const attacker = await startAttacker();
  try {
    await page.goto(attacker.url);
    await page.evaluate(
      ([appUrl, body]) =>
        fetch(`${appUrl}/api/v1/account/credentials`, {
          method: "POST",
          credentials: "include",
          headers: { "Content-Type": "text/plain" },
          body,
        }).catch(() => "the page may not read the reply"),
      [appURL, JSON.stringify(credential)],
    );
  } finally {
    await attacker.stop();
  }

  // The app's own read of the credentials can still be under way when the
  // listening starts: the one asked about is the other page's write.
  const id = [...sent].find(([, r]) => r.method === "POST" && r.url.endsWith("/api/v1/account/credentials"))?.[0];
  expect(id, "the browser sent the request").toBeDefined();
  // It carried the session and the origin of the page that made it...
  const headers = Object.fromEntries(Object.entries(sentExtra.get(id ?? "") ?? {}).map(([k, v]) => [k.toLowerCase(), v]));
  expect(headers["cookie"], "the browser attached the session").toContain(sessionCookieName);
  expect(headers["origin"]).toBe(`http://127.0.0.1:${appPort + 1}`);
  // ...and the API refused it as 403, not 401: it knew the session, and refused the origin.
  await expect.poll(() => answered.get(id ?? "")).toBe(403);

  // Nothing was created.
  await page.goto("/dashboard");
  const listed = await page.evaluate(async () => {
    const res = await fetch("/api/v1/account/credentials");
    return ((await res.json()) as { data: { title: string }[] }).data.map((c) => c.title);
  });
  expect(listed).not.toContain("PLANTED-BY-ANOTHER-ORIGIN");

  // The control: from the app's own origin the same request is accepted.
  const own = await page.evaluate(async (body) => {
    const res = await fetch("/api/v1/account/credentials", {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body,
    });
    return { status: res.status, id: ((await res.json()) as { data: { id: string } }).data.id };
  }, JSON.stringify({ ...credential, title: "ADDED-BY-THE-APP" }));
  expect(own.status).toBe(201);
  await page.evaluate((id) => fetch(`/api/v1/account/credentials/${id}`, { method: "DELETE" }), own.id);

  // The browser's own refusal to let the page read the reply is not a fault of the app.
  expect(watch.problems.filter((p) => !/blocked by CORS policy|request failed: POST .*\/account\/credentials/.test(p))).toEqual([]);
});

test("the API refuses a sign-in from another origin or from none", async ({ request }) => {
  const { first } = run();
  const refused: Record<string, string>[] = [{ Origin: "https://attacker.example" }, {}];
  for (const headers of refused) {
    const res = await request.post(`${apiURL}/v1/auth/session`, { headers, data: first });
    expect(res.status(), JSON.stringify(headers)).toBe(403);
    expect(res.headers()["set-cookie"]).toBeUndefined();
    expect(await res.text()).toContain("origin_refused");
  }
  const own = await request.post(`${apiURL}/v1/auth/session`, { headers: { Origin: appURL }, data: first });
  expect(own.status()).toBe(200);
  expect(own.headers()["set-cookie"]).toContain(sessionCookieName);
});

test("a session that cannot be checked is not one that ended", async ({ page }) => {
  const { first } = run();
  const watch = await watchPage(page, [/^503 GET \/api\/v1\/auth\/session$/]);
  await signInAs(page, first);

  // The API cannot say whether the session stands (its denylist or its database
  // is down): that is a 503, and not a reason to sign the operator out.
  await page.route("**/api/v1/auth/session", (route) =>
    route.request().method() === "GET"
      ? route.fulfill({
          status: 503,
          json: envelope(null, { code: "auth_unavailable", message: "token check is unavailable: try again" }),
        })
      : route.continue(),
  );
  await page.evaluate(() => window.dispatchEvent(new Event("focus")));
  await expect(page.getByTestId("session-unverified")).toBeVisible();
  await expect(page).toHaveURL(/\/dashboard$/);
  await expect(page.getByTestId("signed-in-as").first()).toHaveText(first.email);

  // When it can be checked again, the notice goes.
  await page.unroute("**/api/v1/auth/session");
  await page.evaluate(() => window.dispatchEvent(new Event("focus")));
  await expect(page.getByTestId("session-unverified")).toHaveCount(0);
  await expect(page).toHaveURL(/\/dashboard$/);
  expect(watch.problems).toEqual([]);
});

test("a session that runs out is told apart from one that was ended", async ({ page }) => {
  const { first } = run();
  const watch = await watchPage(page, [/^401 GET \/api\/v1\/auth\/session$/]);
  await signInAs(page, first);

  // The API says the session ends in two seconds, and then that it is over.
  let answers = 0;
  await page.route("**/api/v1/auth/session", async (route) => {
    if (route.request().method() !== "GET") return route.continue();
    answers++;
    if (answers === 1) {
      const real = await route.fetch();
      const body = (await real.json()) as { data: { expires_at: string } };
      body.data.expires_at = new Date(Date.now() + 2000).toISOString();
      return route.fulfill({ response: real, json: body });
    }
    return route.fulfill({
      status: 401,
      json: envelope(null, { code: "unauthorized", message: "invalid or expired token" }),
    });
  });
  await page.evaluate(() => window.dispatchEvent(new Event("focus")));

  // At that time the app asks, is refused, and says that the session expired.
  await expect(page).toHaveURL(/\/login$/, { timeout: 10_000 });
  await expect(page.getByTestId("signed-out-reason")).toContainText("Your session expired");
  expect(watch.problems).toEqual([]);
});

test("a session that moves to another environment starts from nothing", async ({ page }) => {
  const { first } = run();
  const watch = await watchPage(page);
  await signInAs(page, first);
  await page.evaluate(() =>
    localStorage.setItem(
      "arbitrage_workspaces_v1",
      JSON.stringify([{ id: "w1", symbol: "BEFORE/USDT:USDT", longExchange: "bybit", shortExchange: "okx" }]),
    ),
  );

  // The same user, but the API now says it is another environment: whatever was
  // read or kept in the first is not the second's.
  await page.route("**/api/v1/auth/session", async (route) => {
    if (route.request().method() !== "GET") return route.continue();
    const real = await route.fetch();
    const body = (await real.json()) as { data: { environment: string } };
    body.data.environment = "prod";
    return route.fulfill({ response: real, json: body });
  });
  await page.evaluate(() => window.dispatchEvent(new Event("focus")));
  await expect(page.getByTestId("environment").first()).toHaveAttribute("data-environment", "prod");
  expect((await readStorage(page)).local["arbitrage_workspaces_v1"]).toBeUndefined();
  expect(watch.problems).toEqual([]);
});

test("another tab's sign-out, and the next sign-in, reach this tab", async ({ context }) => {
  const { first, second } = run();
  const one = await context.newPage();
  const two = await context.newPage();
  await watchPage(one, [/^401 /]);
  await watchPage(two, [/^401 /]);

  await signInAs(one, first);
  await two.goto("/dashboard");
  await expect(two.getByTestId("signed-in-as").first()).toHaveText(first.email);

  // Signing out in one tab takes the other to the sign-in, without a request of its own.
  await signOutOfTheHeader(one);
  await expect(two).toHaveURL(/\/login$/, { timeout: 10_000 });

  // And a sign-in in one reaches the other, as the user it is.
  await signInAs(one, second);
  await expect(two).toHaveURL(/\/dashboard$/, { timeout: 10_000 });
  await expect(two.getByTestId("signed-in-as").first()).toHaveText(second.email);
  expect(await two.content()).not.toContain(first.email);
});

test("what an older version of the app left is removed", async ({ page }) => {
  // The old app kept its token in localStorage, and a service worker kept the
  // replies of the API: here is a browser that has both.
  await page.goto("/sw.js"); // a page of the app's origin that runs none of its code
  await page.evaluate(async () => {
    localStorage.setItem("gembo-auth", JSON.stringify({ state: { token: "legacy.token.value" }, version: 0 }));
    const cache = await caches.open("gembo-v2");
    await cache.put("/api/v1/account", new Response('{"data":{"email":"someone-else@example.test"}}'));
    await navigator.serviceWorker.register("/sw.js", { scope: "/" });
  });

  // The worker that /sw.js serves takes its place only to delete the caches and
  // to unregister itself.
  await expect
    .poll(
      () =>
        page.evaluate(async () => ({
          workers: (await navigator.serviceWorker.getRegistrations()).length,
          caches: await caches.keys(),
        })),
      { timeout: 15_000 },
    )
    .toEqual({ workers: 0, caches: [] });

  // And the app removes the token it kept, whatever the worker did.
  await page.goto("/login");
  await expect.poll(() => page.evaluate(() => localStorage.getItem("gembo-auth"))).toBeNull();
});
