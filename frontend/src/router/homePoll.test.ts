import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { flushPromises } from '@vue/test-utils'
import { installTransport, ok, fail, type TestTransport, type TransportReply } from '@/clients/testTransport'
import { setAuthenticated, clearAuthenticated } from '@/plugins/auth'
import Data from '@/store/modules/data'
import router from '@/router'
import { legacyPollPath, registerLegacyPollRoute } from './legacyPollFixture'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

const summary = (count = 100000) => ({
  user: {
    count,
    items: Array.from({ length: Math.min(20, count) }, (_, i) => `user-${i + 1}`),
  },
  inbound: { count: 2, items: ['in1', 'in2'] },
  outbound: { count: 0, items: [] },
})

const restoreVisibility = (descriptor: PropertyDescriptor | undefined) => {
  if (descriptor) Object.defineProperty(document, 'visibilityState', descriptor)
  else Reflect.deleteProperty(document, 'visibilityState')
}

let transport: TestTransport
let visibilityDescriptor: PropertyDescriptor | undefined

let removeLegacyRoute: () => void

beforeEach(() => {
  removeLegacyRoute = registerLegacyPollRoute(router)
  vi.useFakeTimers()
  visibilityDescriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState')
  setActivePinia(createPinia())
  localStorage.clear()
  localStorage.setItem('locale', 'en')
  setAuthenticated()
  transport = installTransport((req) => {
    if (req.url === 'api/clients/bootstrap') {
      return ok({ revision: 'r-home', maintenance: true, subURI: 'https://sub/', enableTraffic: true, os: 'linux' })
    }
    if (req.url === 'api/onlineSummary') return ok(summary())
    if (req.url === 'api/onlines') return ok({ user: ['legacy-user'], inbound: [], outbound: [] })
    if (req.url === 'api/load') {
      return ok({ config: {}, maintenance: false, outbounds: [{ id: 1, tag: 'old' }], onlines: { user: ['legacy-user'] } })
    }
    return ok({})
  })
})

afterEach(async () => {
  clearAuthenticated()
  await router.push('/login').catch(() => {})
  removeLegacyRoute()
  restoreVisibility(visibilityDescriptor)
  vi.useRealTimers()
  transport.restore()
})

describe('router home bounded polling and login redirect', () => {
  it('direct / and authenticated /login redirect poll only clients/bootstrap and onlineSummary, never api/load or api/onlines', async () => {
    await router.push('/')
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    expect(transport.find('GET', 'api/onlineSummary')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
    expect(Data().clientRevision).toBe('r-home')
    expect(Data().maintenance).toBe(true)
    expect(Data().onlineSummary?.user.count).toBe(100000)
    expect(Data().onlineSummaryStatus).toBe('ready')
    expect(Data().clients).toEqual([])

    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(2)
    expect(transport.find('GET', 'api/onlineSummary')).toHaveLength(2)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)

    // Unauthenticated /login stops home polling.
    clearAuthenticated()
    await router.push('/login')
    await flushPromises()
    expect(router.currentRoute.value.path).toBe('/login')
    const summaryAfterLogout = transport.find('GET', 'api/onlineSummary').length
    const bootstrapAfterLogout = transport.find('GET', 'api/clients/bootstrap').length
    await vi.advanceTimersByTimeAsync(30000)
    await flushPromises()
    expect(transport.find('GET', 'api/onlineSummary')).toHaveLength(summaryAfterLogout)
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(bootstrapAfterLogout)

    // Authenticated /login redirects to / and starts only bounded home polls.
    setAuthenticated()
    await router.push('/outbounds')
    await flushPromises()
    transport.reset()
    await router.push('/login')
    await flushPromises()
    expect(router.currentRoute.value.path).toBe('/')
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    expect(transport.find('GET', 'api/onlineSummary')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
  })

  it('keeps clients/outbounds/legacy compatibility and fresh full reload when leaving partial routes', async () => {
    await router.push('/')
    await flushPromises()
    transport.reset()

    await router.push('/clients')
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    expect(transport.find('GET', 'api/onlineSummary')).toHaveLength(0)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(2)
    expect(transport.find('GET', 'api/onlineSummary')).toHaveLength(0)

    transport.reset()
    await router.push('/outbounds')
    await flushPromises()
    expect(transport.requests.map(req => req.url)).toEqual(['api/clients/bootstrap'])
    await vi.advanceTimersByTimeAsync(20000)
    await flushPromises()
    expect(transport.requests.map(req => req.url)).toEqual(Array(3).fill('api/clients/bootstrap'))

    transport.reset()
    await router.push(legacyPollPath)
    await flushPromises()
    expect(transport.find('GET', 'api/load')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')[0].params.lu).toBeUndefined()
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('GET', 'api/load')).toHaveLength(2)
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlineSummary')).toHaveLength(0)

    // Returning from partial routes to home resets to bounded home polling and
    // leaving again reloads legacy data from scratch (no lu).
    await router.push('/')
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    expect(transport.find('GET', 'api/onlineSummary')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')).toHaveLength(2)
    transport.reset()
    await router.push(legacyPollPath)
    await flushPromises()
    expect(transport.find('GET', 'api/load')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')[0].params.lu).toBeUndefined()
  })

  it('pauses home polling while hidden and ignores late replies after hide/logout', async () => {
    const pending: Array<{ url: string; resolve: (reply: TransportReply) => void }> = []
    transport.setHandler((req) => {
      if (req.url === 'api/clients/bootstrap' || req.url === 'api/onlineSummary') {
        return new Promise<TransportReply>((resolve) => { pending.push({ url: req.url, resolve }) })
      }
      return ok({})
    })
    await router.push('/')
    await flushPromises()
    expect(pending).toHaveLength(2)
    expect(pending.map(p => p.url).sort()).toEqual(['api/clients/bootstrap', 'api/onlineSummary'])

    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => 'hidden' })
    document.dispatchEvent(new Event('visibilitychange'))
    for (const item of pending) {
      if (item.url === 'api/clients/bootstrap') item.resolve(ok({ revision: 'late-r', maintenance: true }))
      else item.resolve(ok(summary(999)))
    }
    await flushPromises()
    expect(Data().clientRevision).toBe('')
    expect(Data().maintenance).toBe(false)
    expect(Data().onlineSummary).toBeNull()
    await vi.advanceTimersByTimeAsync(30000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    expect(transport.find('GET', 'api/onlineSummary')).toHaveLength(1)

    transport.setHandler((req) => {
      if (req.url === 'api/clients/bootstrap') return ok({ revision: 'r-visible', maintenance: true })
      if (req.url === 'api/onlineSummary') return ok(summary(2))
      return ok({})
    })
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => 'visible' })
    document.dispatchEvent(new Event('visibilitychange'))
    await flushPromises()
    expect(Data().clientRevision).toBe('r-visible')
    expect(Data().onlineSummary?.user.count).toBe(2)
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(3)
    expect(transport.find('GET', 'api/onlineSummary')).toHaveLength(3)

    // A stale bootstrap/summary failure after logout cannot repopulate state.
    clearAuthenticated()
    await router.push('/login')
    await flushPromises()
    await vi.advanceTimersByTimeAsync(30000)
    await flushPromises()
    expect(Data().onlineSummary).toBeNull()
    expect(transport.requests.some(r => r.url === 'api/load' || r.url === 'api/onlines')).toBe(false)
  })

  it('shows an unavailable state on failed summary without zero/full fallback and recovers on next poll', async () => {
    let failSummary = true
    transport.setHandler((req) => {
      if (req.url === 'api/clients/bootstrap') return ok({ revision: 'r-home', maintenance: false })
      if (req.url === 'api/onlineSummary') {
        return failSummary ? fail('secret upstream', { code: 'UPSTREAM' }, 503) : ok(summary(3))
      }
      return ok({})
    })
    await router.push('/')
    await flushPromises()
    expect(Data().onlineSummary).toBeNull()
    expect(Data().onlineSummaryStatus).toBe('unavailable')
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)

    failSummary = false
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(Data().onlineSummaryStatus).toBe('ready')
    expect(Data().onlineSummary?.user.count).toBe(3)
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(2)
    expect(transport.find('GET', 'api/onlineSummary')).toHaveLength(2)
  })
})
