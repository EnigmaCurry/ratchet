// Ratchet — minimal pass-through service worker.
//
// Exists purely so Chrome can satisfy TWA / PWA installability. It never caches
// anything: every request (including /api/* and the long-lived SSE stream) is
// passed straight through to the network, so decrypted Pod content and live
// events are never persisted by the browser and never go stale.

self.addEventListener("install", () => {
  self.skipWaiting();
});

self.addEventListener("activate", (event) => {
  event.waitUntil(self.clients.claim());
});

self.addEventListener("fetch", () => {
  // Intentionally no respondWith(): the default network fetch handles the
  // request. No Cache API, no stale responses, no caching of sensitive data.
});
