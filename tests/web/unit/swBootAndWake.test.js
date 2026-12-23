// unit/swBootAndWake.test.js -- behavioral tests for sw.js streaming bypass,
// boot.js one-reload-per-build guard, and sseWake.js mobile wake decisions.
import { describe, it, expect, vi } from 'vitest'
import { readFileSync } from 'node:fs'
import { resolve } from 'node:path'
import vm from 'node:vm'

vi.mock('../../../internal/web/static/app/main.js', () => ({}))

import { upgradeStaleServiceWorker, bootApp } from '../../../internal/web/static/app/boot.js'
import { shouldRecycleSSESource, isHiddenHideStale } from '../../../internal/web/static/app/sseWake.js'

const swSource = readFileSync(resolve(import.meta.dirname, '../../../internal/web/static/sw.js'), 'utf8')
  .replace('{{SW_BUILD_ID}}', 'test-v2-abcdef0123456789')

describe('sw.js: streaming bypass, deferred skipWaiting, and offline boot.js', () => {
  function loadSW() {
    const listeners = {}
    const stored = new Map()
    let skipWaitingCalls = 0
    const addAllCalls = []
    let resolveAddAll
    const addAllPending = new Promise((r) => { resolveAddAll = r })
    const keyFor = (req, opts) => {
      const raw = typeof req === 'string' ? req : req.url
      const u = new URL(raw, 'https://hub.example')
      return opts?.ignoreSearch ? u.origin + u.pathname : u.href
    }
    class FakeResponse {
      constructor(body, init = {}) {
        this.body = body
        this.status = init.status ?? 200
        this.ok = this.status >= 200 && this.status < 300
        this.redirected = !!init.redirected
        this.headers = init.headers || {}
      }
      clone() {
        return new FakeResponse(this.body, {
          status: this.status,
          redirected: this.redirected,
          headers: this.headers,
        })
      }
    }
    const fakeCache = {
      addAll: async (urls) => {
        addAllCalls.push(...urls)
        await addAllPending
        for (const u of urls) stored.set(keyFor(u), new FakeResponse('cached:' + u, { status: 200 }))
      },
      match: async (req, opts) => {
        const key = keyFor(req, opts)
        if (stored.has(key)) return stored.get(key)
        if (opts?.ignoreSearch) {
          for (const [k, v] of stored.entries()) {
            if (keyFor(k, { ignoreSearch: true }) === key) return v
          }
        }
        return undefined
      },
      put: async (req, res) => { stored.set(keyFor(req), res) },
    }
    let nextFetch = async () => new FakeResponse('ok', { status: 200 })
    const self = {
      location: { origin: 'https://hub.example' },
      addEventListener: (type, fn) => { listeners[type] = fn },
      skipWaiting: async () => { skipWaitingCalls += 1 },
      clients: { claim: async () => {} },
    }
    vm.runInNewContext(swSource, {
      self,
      clients: self.clients,
      caches: { open: async () => fakeCache, keys: async () => [], delete: async () => true },
      URL,
      JSON,
      Response: FakeResponse,
      fetch: (...args) => nextFetch(...args),
      console,
    })
    return {
      listeners,
      stored,
      addAllCalls,
      resolveAddAll,
      FakeResponse,
      getSkipWaitingCalls: () => skipWaitingCalls,
      setFetch: (fn) => { nextFetch = fn },
    }
  }

  it('waits for cache.addAll before skipWaiting and precaches boot.js without /static/index.html', async () => {
    const sw = loadSW()
    const waits = []
    sw.listeners.install({ waitUntil: (p) => waits.push(p) })
    await Promise.resolve()
    await Promise.resolve()
    expect(sw.getSkipWaitingCalls()).toBe(0)
    sw.resolveAddAll()
    await Promise.all(waits)
    expect(sw.getSkipWaitingCalls()).toBe(1)
    expect(sw.addAllCalls).toContain('/static/app/boot.js')
    expect(sw.addAllCalls).not.toContain('/static/index.html')
  })

  it('never intercepts /events/* or /ws/* requests', () => {
    const sw = loadSW()
    for (const p of ['/events/menu', '/events/command-center', '/ws/session/1', '/ws/remotes/h/sessions/1']) {
      let responded = false
      sw.listeners.fetch({
        request: { method: 'GET', url: 'https://hub.example' + p, mode: 'cors' },
        respondWith: () => { responded = true },
      })
      expect(responded).toBe(false)
    }
  })

  it('fetches versioned boot.js?v= online, falls back to precached boot.js offline, and skips caching 206/redirected', async () => {
    const sw = loadSW()
    const waits = []
    sw.listeners.install({ waitUntil: (p) => waits.push(p) })
    sw.resolveAddAll()
    await Promise.all(waits)

    // Online: a new ?v= tag MUST bypass the unversioned precached /static/app/boot.js
    sw.setFetch(async () => new sw.FakeResponse('fresh:boot-v2', { status: 200 }))
    let onlineBootPromise = null
    sw.listeners.fetch({
      request: { method: 'GET', url: 'https://hub.example/static/app/boot.js?v=newtag2222222222', mode: 'cors' },
      respondWith: (p) => { onlineBootPromise = p },
    })
    expect((await onlineBootPromise).body).toBe('fresh:boot-v2')

    // Offline: an unseen ?v= tag falls back to precached /static/app/boot.js via ignoreSearch
    sw.setFetch(async () => { throw new Error('offline') })
    let offlineBootPromise = null
    sw.listeners.fetch({
      request: { method: 'GET', url: 'https://hub.example/static/app/boot.js?v=offline333333333', mode: 'cors' },
      respondWith: (p) => { offlineBootPromise = p },
    })
    expect((await offlineBootPromise).body).toBe('cached:/static/app/boot.js')

    sw.setFetch(async () => new sw.FakeResponse('part', { status: 206 }))
    let p206 = null
    sw.listeners.fetch({
      request: { method: 'GET', url: 'https://hub.example/static/fonts/a.woff2', mode: 'cors' },
      respondWith: (p) => { p206 = p },
    })
    await p206
    expect(sw.stored.has('https://hub.example/static/fonts/a.woff2')).toBe(false)

    sw.setFetch(async () => new sw.FakeResponse('redir', { status: 200, redirected: true }))
    let pRedir = null
    sw.listeners.fetch({
      request: { method: 'GET', url: 'https://hub.example/static/redir.js', mode: 'cors' },
      respondWith: (p) => { pRedir = p },
    })
    await pRedir
    expect(sw.stored.has('https://hub.example/static/redir.js')).toBe(false)
  })
})

describe('boot.js: one-reload-per-build guard', () => {
  function makeEnv({ keys = [], controller = {}, storedTag = null, onLine = true, emitChange = false } = {}) {
    const deleted = []
    const storage = new Map()
    if (storedTag !== null) storage.set('agentdeck.swBuildReload', storedTag)
    let reloads = 0
    const listeners = new Set()
    const sw = {
      controller,
      addEventListener: (t, fn) => { if (t === 'controllerchange') listeners.add(fn) },
      removeEventListener: (t, fn) => { if (t === 'controllerchange') listeners.delete(fn) },
      register: async () => ({
        update: async () => {
          if (emitChange) {
            for (const fn of [...listeners]) { listeners.delete(fn); fn() }
          }
        },
      }),
    }
    return {
      env: {
        buildTag: 'abcdef0123456789',
        nav: { onLine, serviceWorker: sw },
        cacheStorage: { keys: async () => keys, delete: async (k) => { deleted.push(k); return true } },
        storage: { getItem: (k) => storage.get(k) ?? null, setItem: (k, v) => storage.set(k, v) },
        loc: { reload: () => { reloads += 1 } },
        timeoutMs: 30,
      },
      stats: () => ({ deleted, reloads, saved: storage.get('agentdeck.swBuildReload') ?? null }),
    }
  }

  it('evicts stale cache, stores tag, and reloads once on first visit', async () => {
    const { env, stats } = makeEnv({ keys: ['agentdeck-shell-old-1111111111111111'] })
    expect(await upgradeStaleServiceWorker(env)).toBe(true)
    expect(stats()).toEqual({
      deleted: ['agentdeck-shell-old-1111111111111111'],
      reloads: 1,
      saved: 'abcdef0123456789',
    })
  })

  it('skips reload when sessionStorage already recorded this build tag', async () => {
    const { env, stats } = makeEnv({ keys: ['agentdeck-shell-old-1111111111111111'], storedTag: 'abcdef0123456789' })
    expect(await upgradeStaleServiceWorker(env)).toBe(false)
    expect(stats().reloads).toBe(0)
    expect(stats().deleted).toEqual([])
  })

  it('skips reload when only current cache is present or controller is null or offline', async () => {
    for (const opts of [
      { keys: ['agentdeck-shell-1.16.46-abcdef0123456789'] },
      { keys: ['agentdeck-shell-old-1111111111111111'], controller: null },
      { keys: ['agentdeck-shell-old-1111111111111111'], onLine: false },
    ]) {
      const { env, stats } = makeEnv(opts)
      expect(await upgradeStaleServiceWorker(env)).toBe(false)
      expect(stats().reloads).toBe(0)
      expect(stats().deleted).toEqual([])
    }
  })

  it('still reloads exactly once when controllerchange fires immediately', async () => {
    const { env, stats } = makeEnv({ keys: ['agentdeck-shell-old-1111111111111111'], emitChange: true })
    expect(await upgradeStaleServiceWorker(env)).toBe(true)
    expect(stats().reloads).toBe(1)
    expect(stats().saved).toBe('abcdef0123456789')
  })

  it('skips reload when sessionStorage.setItem throws so a reload loop cannot occur', async () => {
    const { env, stats } = makeEnv({ keys: ['agentdeck-shell-old-1111111111111111'] })
    env.storage = {
      getItem: () => null,
      setItem: () => { throw new Error('QuotaExceededError') },
    }
    expect(await upgradeStaleServiceWorker(env)).toBe(false)
    expect(stats().reloads).toBe(0)
  })

  it('loads main.js even when sessionStorage or caches getters throw SecurityError', async () => {
    const prevStorage = Object.getOwnPropertyDescriptor(globalThis, 'sessionStorage')
    const prevCaches = Object.getOwnPropertyDescriptor(globalThis, 'caches')
    Object.defineProperty(globalThis, 'sessionStorage', {
      configurable: true,
      get() { throw new Error('SecurityError: Access is denied for this document.') },
    })
    Object.defineProperty(globalThis, 'caches', {
      configurable: true,
      get() { throw new Error('SecurityError: CacheStorage blocked.') },
    })
    try {
      let mainLoaded = 0
      await bootApp({
        buildTag: 'abcdef0123456789',
        nav: { onLine: true, serviceWorker: { controller: null } },
        loc: { reload: () => {} },
        loadMain: () => { mainLoaded += 1; return 'loaded' },
      })
      expect(mainLoaded).toBe(1)
    } finally {
      if (prevStorage) Object.defineProperty(globalThis, 'sessionStorage', prevStorage)
      else delete globalThis.sessionStorage
      if (prevCaches) Object.defineProperty(globalThis, 'caches', prevCaches)
      else delete globalThis.caches
    }
  })

  it('loads main.js even if an unexpected getter throws during upgrade check', async () => {
    let mainLoaded = 0
    const badNav = {
      onLine: true,
      get serviceWorker() { throw new Error('unexpected SW access failure') },
    }
    await bootApp({
      buildTag: 'abcdef0123456789',
      nav: badNav,
      cacheStorage: { keys: async () => [] },
      storage: { getItem: () => null, setItem: () => {} },
      loc: { reload: () => {} },
      loadMain: () => { mainLoaded += 1; return 'loaded' },
    })
    expect(mainLoaded).toBe(1)
  })
})

describe('sseWake.js: mobile vs desktop wake decisions', () => {
  it('recycles CONNECTING, disconnected menu, or forced sources, never CLOSED or healthy OPEN', () => {
    expect(shouldRecycleSSESource({ readyState: 0 }, { kind: 'menu', connectionState: 'connected' })).toBe(true)
    expect(shouldRecycleSSESource({ readyState: 1 }, { kind: 'menu', connectionState: 'disconnected' })).toBe(true)
    expect(shouldRecycleSSESource({ readyState: 1 }, { kind: 'menu', connectionState: 'connected', force: false })).toBe(false)
    expect(shouldRecycleSSESource({ readyState: 1 }, { kind: 'menu', connectionState: 'connected', force: true })).toBe(true)
    expect(shouldRecycleSSESource({ readyState: 2 }, { kind: 'menu', connectionState: 'disconnected', force: true })).toBe(false)
  })

  it('uses 15s threshold on coarse-pointer mobile and 120s on desktop', () => {
    expect(isHiddenHideStale(14999, true)).toBe(false)
    expect(isHiddenHideStale(15000, true)).toBe(true)
    expect(isHiddenHideStale(15000, false)).toBe(false)
    expect(isHiddenHideStale(120000, false)).toBe(true)
  })
})
