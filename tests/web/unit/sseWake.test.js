// unit/sseWake.test.js -- wake decisions for the app's EventSource streams:
// which streams to recycle on wake, and how long a hidden tab must have been
// hidden before an OPEN stream is treated as stale (shorter on touch devices).
import { describe, it, expect } from 'vitest'

import { shouldRecycleSSESource, isHiddenHideStale } from '../../../internal/web/static/app/sseWake.js'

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
