// Where the browser tests find the stack they run against (issue #273). The
// config and the tests both read this file, and a worker loads the config again,
// so nothing here is chosen at random.

import { readFileSync } from "node:fs";
import path from "node:path";

/** The port of the API of the harness, which the app is built to forward /api to. */
export const apiPort = Number(process.env.E2E_API_PORT ?? 18080);

/** The port the app is served on. */
export const appPort = Number(process.env.E2E_APP_PORT ?? 13000);

/** The origin of the app, which is what a test opens. */
export const appURL = `http://127.0.0.1:${appPort}`;

/** The origin of the API of the harness. */
export const apiURL = `http://127.0.0.1:${apiPort}`;

/** The file the harness writes the sign-in of its run to, and removes when it stops. */
export const sessionFile = path.join(__dirname, "..", "..", ".e2e", "session.json");

/** A user of the run and the password made for it. */
export interface Account {
  email: string;
  password: string;
}

/** What the harness says about its run: who to sign in as, another user for what
 * one user never receives of another's, the environment the API says it is, and
 * which venues it replays. */
export interface Session {
  url: string;
  email: string;
  password: string;
  second: Account;
  /** The admin API of the run and its switches, and the member of staff who
   * halts the platform with it. */
  control_url: string;
  staff: Account;
  environment: "dev" | "ci" | "prod";
  exchanges: string[];
}

/** The sign-in of the run. The password is made for the run and is in no file of the repository. */
export function readSession(): Session {
  return JSON.parse(readFileSync(sessionFile, "utf8")) as Session;
}
