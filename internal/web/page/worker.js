// kode writes the version and the names of the fixed files above this line. The worker keeps
// those, so that the page opens and says what is wrong while the computer sleeps. Nothing that
// a session holds is ever kept here.
const patience = 1000 // milliseconds until the kept file is shown
let silent = 0 // when the computer last gave no answer: the other files need not wait for it again

self.addEventListener('install', e => e.waitUntil(caches.open(version).then(c => c.addAll(files)).then(() => self.skipWaiting())))

self.addEventListener('activate', e => e.waitUntil(caches.keys()
  .then(all => Promise.all(all.filter(name => name !== version).map(name => caches.delete(name)))).then(() => self.clients.claim())))

self.addEventListener('fetch', e => {
  const url = new URL(e.request.url)
  if (e.request.method !== 'GET' || url.origin !== location.origin || !files.includes(url.pathname)) return
  e.respondWith((async () => {
    const kept = await caches.match(url.pathname, { cacheName: version })
    if (kept && Date.now() - silent < 10000) return kept
    try {
      return await fetch(e.request, kept ? { signal: AbortSignal.timeout(patience) } : {})
    } catch (problem) {
      silent = Date.now()
      if (kept) return kept
      throw problem
    }
  })())
})

self.addEventListener('push', e => e.waitUntil((async () => {
  let news
  try { news = e.data.json() } catch { return }
  const waiting = news.waiting || []
  if (waiting.length) await self.navigator.setAppBadge?.(waiting.length)
  else await self.navigator.clearAppBadge?.()
  if (news.gone) {
    for (const n of await self.registration.getNotifications({ tag: news.session })) n.close()
    return
  }
  await self.registration.showNotification(news.title, { body: news.text, tag: news.session, renotify: true, icon: '/icon-192.png', badge: '/badge.png', data: { session: news.session } })
})()))

self.addEventListener('notificationclick', e => {
  e.notification.close()
  const session = e.notification.data.session, to = '/#chat/' + encodeURIComponent(session)
  e.waitUntil((async () => {
    const [page] = await self.clients.matchAll({ type: 'window', includeUncontrolled: true })
    if (!page) return self.clients.openWindow(to)
    page.postMessage({ open: session })
    return page.focus()
  })())
})
