// Gembo service worker, retired (issue #275).
//
// Earlier versions of the app registered a worker here that cached the API's
// replies and served the cached copy when the network failed: a private reply,
// stale, shown as live and possibly to the next person to sign in. The app has
// no service worker any more, and offline use contradicts telling the operator
// what is current, what is stale and what is unavailable.
//
// This file is what is left for the browsers that still have the old worker
// installed. They fetch it, as they check a worker for an update on every
// navigation, and it takes the old worker's place only to delete every cache and
// unregister itself. It has no fetch handler, so while it lives every request
// goes to the network. Remove this file once the installs have had time to update
// (the app also unregisters workers and deletes caches itself, when it loads:
// lib/client-state.ts).

self.addEventListener("install", () => {
  // Take the old worker's place now, without waiting for its tabs to close.
  self.skipWaiting();
});

self.addEventListener("activate", (event) => {
  event.waitUntil(
    (async () => {
      for (const name of await caches.keys()) {
        await caches.delete(name);
      }
      await self.registration.unregister();
    })(),
  );
});
