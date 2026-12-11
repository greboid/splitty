// Splitty service worker.
//
// Scope is "/" (served from the site root) and it does three things:
//   1. Precaches the offline fallback page so navigations work offline.
//   2. Serves navigations network-first, falling back to the offline page.
//   3. Serves /static/ assets stale-while-revalidate (they are content-hashed
//      via ?v=, so cached copies never go stale within a build).
//
// It also receives receipt images shared from other apps (the manifest's
// share_target): the image is parked in SHARE_CACHE and picked up by
// scan.js once the user has chosen where the expense goes.
//
// Authenticated pages and APIs are never cached: every response that is not
// a navigation or a /static/ asset passes through untouched.
//
// The worker is registered with the app's asset version as its query
// (?v=...), so a rebuild changes the script URL, the browser installs the
// new worker, and activation drops the previous version's cache.

const VERSION = new URLSearchParams(self.location.search).get('v') || 'dev';
const CACHE = `splitty-${VERSION}`;
const OFFLINE_PAGE = `/static/offline.html?v=${VERSION}`;
const OFFLINE_CSS = `/static/css/offline.css?v=${VERSION}`;
const PRECACHE = [OFFLINE_PAGE, OFFLINE_CSS];
// Must match scan.js. Not versioned, so a share survives a worker update.
const SHARE_CACHE = 'splitty-share';
const SHARED_RECEIPT = '/shared-receipt';

self.addEventListener('install', (event) => {
  event.waitUntil((async () => {
    const cache = await caches.open(CACHE);
    await Promise.all(PRECACHE.map(async (url) => {
      const res = await fetch(url);
      if (cacheable(res)) await cache.put(url, res);
    }));
    await self.skipWaiting();
  })());
});

self.addEventListener('activate', (event) => {
  event.waitUntil((async () => {
    const names = await caches.keys();
    await Promise.all(
      names.filter((name) => name !== CACHE && name !== SHARE_CACHE).map((name) => caches.delete(name)),
    );
    await self.clients.claim();
  })());
});

self.addEventListener('fetch', (event) => {
  const req = event.request;
  const url = new URL(req.url);
  if (url.origin !== self.location.origin) return;
  if (req.method === 'POST' && url.pathname === '/share') {
    event.respondWith(receiveShare(req));
    return;
  }
  if (req.method !== 'GET') return;

  if (req.mode === 'navigate') {
    event.respondWith(networkFirst(req));
    return;
  }
  if (url.pathname.startsWith('/static/')) {
    event.respondWith(staleWhileRevalidate(req));
  }
});

// Responses worth keeping: successful and not marked uncacheable. Dev mode
// (-static-dir) serves everything with no-store so local edits are never
// trapped in the cache.
function cacheable(res) {
  return res.ok && !(res.headers.get('Cache-Control') || '').includes('no-store');
}

async function networkFirst(req) {
  try {
    return await fetch(req);
  } catch (err) {
    const cache = await caches.open(CACHE);
    return (await cache.match(OFFLINE_PAGE)) || Response.error();
  }
}

async function staleWhileRevalidate(req) {
  const cache = await caches.open(CACHE);
  const cached = await cache.match(req);
  const refresh = fetch(req)
    .then((res) => {
      if (cacheable(res)) cache.put(req, res.clone());
      return res;
    })
    .catch(() => undefined);
  return cached || (await refresh) ||
    // offline.html links its stylesheet without the ?v= it is cached under.
    (await cache.match(req, { ignoreSearch: true })) || Response.error();
}

async function receiveShare(req) {
  try {
    const file = (await req.formData()).get('receipt');
    if (file instanceof File) {
      const cache = await caches.open(SHARE_CACHE);
      await cache.put(SHARED_RECEIPT, new Response(file, {
        headers: {
          'Content-Type': file.type || 'application/octet-stream',
          'X-Filename': encodeURIComponent(file.name || 'receipt'),
          'X-Shared-At': String(Date.now()),
        },
      }));
    }
  } catch (err) {
    console.error('receiving shared receipt failed', err);
  }
  return Response.redirect('/add?shared=1', 303);
}
