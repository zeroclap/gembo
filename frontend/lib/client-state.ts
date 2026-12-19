// What the app keeps in the browser that belongs to a person (issue #275), and
// how it is kept from the next one.
//
// The app keeps no token: the session is a cookie that no script can read. What
// it does keep is the layout of its workspaces (the pairs an operator watches),
// in localStorage, and until this change a service worker kept copies of the
// API's replies. That is a person's data on a machine that another person may
// sign in on, so it is tied to who wrote it:
//
//   - `reconcileClientState` is called with every session the app is given. The
//     state is kept only when it was written for that same user in that same
//     environment (the marker below); anything else, and everything when nobody
//     is signed in, is forgotten before a screen can read it.
//   - `purgeLegacyClient` removes what an older version of the app left: its token
//     in localStorage ("gembo-auth"), the caches its service worker filled, and the
//     worker itself.
//
// A key that holds private data is added to `PRIVATE_KEYS` with the change that
// writes it. #276 gives the workspaces a server-saved copy, which is the one that
// a sign-in restores.

/** Who the private state in this browser was written for: the environment and
 * the user's id, which are no secret, and are removed when nobody is signed in. */
const OWNER_KEY = "gembo-session-owner";

/** The keys of localStorage that hold a signed-in person's data. */
const PRIVATE_KEYS = ["arbitrage_workspaces_v1", "arbitrage_active_workspace_v1"];

/** What an older version of the app left behind. */
const LEGACY_KEYS = ["gembo-auth"];

/** Forgets what the app keeps of the person who was signed in. */
export function clearPrivateClientState() {
  try {
    for (const key of PRIVATE_KEYS) localStorage.removeItem(key);
    sessionStorage.clear();
  } catch {
    // Storage is not there to be read (a browser that refuses it): nothing to forget.
  }
  void deleteCaches();
}

/**
 * Keeps the private state only for whom it was written. `identity` is the
 * session's (its environment and user); null means nobody is signed in.
 */
export function reconcileClientState(identity: string | null) {
  try {
    const owner = localStorage.getItem(OWNER_KEY);
    if (identity === null || owner !== identity) clearPrivateClientState();
    if (identity === null) localStorage.removeItem(OWNER_KEY);
    else localStorage.setItem(OWNER_KEY, identity);
  } catch {
    clearPrivateClientState();
  }
}

async function deleteCaches() {
  if (typeof caches === "undefined") return;
  try {
    for (const name of await caches.keys()) await caches.delete(name);
  } catch {
    // Not allowed to read them: there is nothing the app can do about it.
  }
}

/**
 * Removes what an older version of the app left in this browser: the API token it
 * kept in localStorage, the copies of the API's replies its service worker
 * cached, and the worker. The worker that /sw.js now serves does the same, to the
 * installs that are not open; this does it for the tab that is (and for a browser
 * that has not fetched the new worker yet). It is safe to run on every load.
 */
export async function purgeLegacyClient() {
  try {
    for (const key of LEGACY_KEYS) localStorage.removeItem(key);
  } catch {
    // See clearPrivateClientState.
  }
  await deleteCaches();
  if ("serviceWorker" in navigator) {
    try {
      for (const registration of await navigator.serviceWorker.getRegistrations()) {
        await registration.unregister();
      }
    } catch {
      // A browser that will not list them has none the app can remove.
    }
  }
}
