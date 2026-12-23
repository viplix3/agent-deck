// boot.js -- upgrades stale Service Workers before main.js opens SSE streams,
// then imports ./main.js at its canonical URL so module singletons stay shared.
const RELOAD_KEY = 'agentdeck.swBuildReload'
const UPDATE_TIMEOUT_MS = 1200

function currentBuildTag() {
  try {
    return new URL(import.meta.url).searchParams.get('v') || ''
  } catch (_e) {
    return ''
  }
}

async function upgradeStaleServiceWorker() {
  const buildTag = currentBuildTag()
  if (!buildTag) return false
  if (typeof navigator === 'undefined' || navigator.onLine === false) return false
  if (!('serviceWorker' in navigator) || !navigator.serviceWorker.controller) {
    return false
  }
  if (typeof caches === 'undefined') return false
  try {
    if (sessionStorage.getItem(RELOAD_KEY) === buildTag) return false
  } catch (_e) {
    return false
  }

  let staleKeys = []
  try {
    const keys = await caches.keys()
    staleKeys = keys.filter((k) => k.startsWith('agentdeck-shell-') && !k.includes(buildTag))
  } catch (_e) {
    return false
  }
  if (staleKeys.length === 0) return false

  // Evict stale shell caches immediately: even if an older SW stays pinned in
  // "active" by an open /events/* FetchEvent in another tab, reloading once
  // fetches fresh CSS, JS, and webfonts instead of stale cached copies.
  try {
    await Promise.all(staleKeys.map((k) => caches.delete(k)))
  } catch (_e) {}

  try {
    let timer = null
    const switched = new Promise((resolve) => {
      const onChange = () => {
        if (timer) clearTimeout(timer)
        resolve(true)
      }
      navigator.serviceWorker.addEventListener('controllerchange', onChange, { once: true })
      timer = setTimeout(() => {
        navigator.serviceWorker.removeEventListener('controllerchange', onChange)
        resolve(false)
      }, UPDATE_TIMEOUT_MS)
    })
    const reg = await navigator.serviceWorker.register('/sw.js', { scope: '/' })
    reg.update().catch(() => {})
    await switched
  } catch (_e) {
    // Still reload once below so the cleared shell cache repopulates fresh.
  }

  try { sessionStorage.setItem(RELOAD_KEY, buildTag) } catch (_e) {}
  window.location.reload()
  return true
}

upgradeStaleServiceWorker().then((reloading) => {
  if (!reloading) return import('./main.js')
})
