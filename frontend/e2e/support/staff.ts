// What a test does that no user of the app can: halt and resume the platform as
// staff, through the admin API of the harness, and switch the harness itself.

import { expect, type APIRequestContext } from "@playwright/test";
import { readSession } from "./stack";

async function staffBearer(request: APIRequestContext): Promise<Record<string, string>> {
  const { control_url, staff } = readSession();
  const res = await request.post(`${control_url}/v1/auth/login`, { data: staff });
  expect(res.status(), "staff sign in to the admin API").toBe(200);
  const body = (await res.json()) as { data: { token: string } };
  return { Authorization: `Bearer ${body.data.token}` };
}

export async function haltPlatform(
  request: APIRequestContext,
  halt: { kind: "maintenance" | "incident"; message: string; note?: string; expected_back?: string },
) {
  const { control_url } = readSession();
  const res = await request.post(`${control_url}/v1/order-guard/halt`, {
    headers: await staffBearer(request),
    data: halt,
  });
  expect(res.status(), await res.text()).toBe(200);
}

export async function resumePlatform(request: APIRequestContext) {
  const { control_url } = readSession();
  const res = await request.post(`${control_url}/v1/order-guard/resume`, { headers: await staffBearer(request) });
  expect(res.status(), await res.text()).toBe(200);
}

/** Lets a browser session send orders, as the server's switch does. */
export async function allowBrowserTrading(request: APIRequestContext) {
  const { control_url } = readSession();
  const res = await request.put(`${control_url}/harness/browser-trading`, { data: { on: true } });
  expect(res.status()).toBe(204);
}

/** No halt, nobody paused, and the browser order switch off. */
export async function resetHarness(request: APIRequestContext) {
  const { control_url } = readSession();
  const res = await request.post(`${control_url}/harness/reset`);
  expect(res.status()).toBe(204);
}
