// What the app keeps in the browser that belongs to a person (issue #275), and
// how it is kept from the next one.
//
// Remove private data that older versions kept in the browser. Workspaces
// are restored from the server, and edits stay in memory in the current session.
const LEGACY_KEYS = ["gembo-auth", "gembo-session-owner", "arbitrage_workspaces_v1", "arbitrage_active_workspace_v1"];

export function reconcileClientState(clearSessionStorage: boolean) {
  try {
    for (const key of LEGACY_KEYS) localStorage.removeItem(key);
    if (clearSessionStorage) sessionStorage.clear();
  } catch {
    // Storage is not there to be read (a browser that refuses it).
  }
  void deleteCaches();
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
    // Storage may be unavailable.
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
