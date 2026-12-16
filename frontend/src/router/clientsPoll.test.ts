import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { flushPromises } from '@vue/test-utils'
import { installTransport, ok, type TestTransport, type TransportReply } from '@/clients/testTransport'
import { setAuthenticated, clearAuthenticated } from '@/plugins/auth'
import Data from '@/store/modules/data'
import router from '@/router'
import { legacyPollPath, registerLegacyPollRoute } from './legacyPollFixture'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

let transport: TestTransport

let removeLegacyRoute: () => void

beforeEach(async () => {
  removeLegacyRoute = registerLegacyPollRoute(router)
  vi.useFakeTimers()
  setActivePinia(createPinia())
  localStorage.clear()
  localStorage.setItem('locale', 'en')
  setAuthenticated()
  transport = installTransport((req) => {
    if (req.url === 'api/clients/bootstrap') {
      return ok({ revision: 'r1', maintenance: false, subURI: 'https://sub/', enableTraffic: true, os: 'linux' })
    }
    if (req.url === 'api/onlines') {
      return ok({ outbound: ['out-1'], inbound: [], user: [] })
    }
    if (req.url === 'api/load') {
      return ok({ maintenance: false, onlines: { user: [] }, connections: {}, ipCounts: {} })
    }
    return ok({})
  })
})

afterEach(async () => {
  clearAuthenticated()
  await router.push('/login').catch(() => {})
  removeLegacyRoute()
  vi.useRealTimers()
  transport.restore()
})

describe('router polling for the clients route', () => {
  it('direct /clients entry polls only clients/bootstrap and never api/load', async () => {
    await router.push('/clients')
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(Data().clientRevision).toBe('r1')

    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(2)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(Data().clients).toEqual([])
  })

  it('switching from an unmigrated page to /clients replaces the interval without duplicate polling', async () => {
    setActivePinia(createPinia())
    await router.push(legacyPollPath)
    await flushPromises()
    expect(transport.find('GET', 'api/load')).toHaveLength(1)
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(0)

    transport.reset()
    await router.push('/clients')
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)

    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(2)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)

    transport.reset()
    await router.push(legacyPollPath)
    await flushPromises()
    expect(transport.find('GET', 'api/load')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')[0].params.lu).toBeUndefined()
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('GET', 'api/load')).toHaveLength(2)
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(0)
  })

  it('bootstrap meanwhile keeps maintenance and small globals updated without touching clients', async () => {
    setActivePinia(createPinia())
    transport.setHandler((req) => {
      if (req.url === 'api/clients/bootstrap') {
        return ok({ revision: 'r2', maintenance: true, subURI: 'https://sub2/', enableTraffic: false, os: 'linux', lastLog: 'core down' })
      }
      return ok({})
    })
    await router.push('/clients')
    await flushPromises()
    expect(Data().maintenance).toBe(true)
    expect(Data().subURI).toBe('https://sub2/')
    expect(Data().enableTraffic).toBe(false)
    expect(Data().clients).toEqual([])
    expect(Data().onlines.user).toEqual([])
  })
})

describe('router polling for the outbounds route', () => {
  it('direct /outbounds entry starts no full or global-online poll', async () => {
    await router.push('/outbounds')
    await flushPromises()
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.requests.map(req => req.url)).toEqual(['api/clients/bootstrap'])
    expect(Data().enableTraffic).toBe(true)

    await vi.advanceTimersByTimeAsync(30000)
    await flushPromises()
    expect(transport.requests.map(req => req.url)).toEqual(Array(4).fill('api/clients/bootstrap'))
  })

  it('switches between outbounds, migrated and legacy routes with one interval and fresh full loads', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/load') {
        return ok({ config: {}, maintenance: false, outbounds: [{ id: 1, tag: 'old' }], onlines: { user: [] } })
      }
      if (req.url === 'api/onlines') return ok({ outbound: ['out-1'] })
      if (req.url === 'api/clients/bootstrap') return ok({ revision: 'r1', maintenance: false })
      return ok({})
    })
    await router.push(legacyPollPath)
    await flushPromises()
    expect(transport.find('GET', 'api/load')).toHaveLength(1)
    expect(Data().lastLoad).toBeGreaterThan(0)

    transport.reset()
    await router.push('/outbounds')
    await flushPromises()
    expect(transport.requests.map(req => req.url)).toEqual(['api/clients/bootstrap'])
    await vi.advanceTimersByTimeAsync(20000)
    await flushPromises()
    expect(transport.requests.map(req => req.url)).toEqual(Array(3).fill('api/clients/bootstrap'))

    transport.reset()
    await router.push('/clients')
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(2)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)

    transport.reset()
    await router.push(legacyPollPath)
    await flushPromises()
    expect(transport.find('GET', 'api/load')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')[0].params.lu).toBeUndefined()
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('GET', 'api/load')).toHaveLength(2)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(0)
  })

  it('stops polling on logout/login and does not stack timers after re-entry', async () => {
    await router.push('/clients')
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)

    clearAuthenticated()
    await router.push('/login')
    await flushPromises()
    await vi.advanceTimersByTimeAsync(30000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)

    setAuthenticated()
    await router.push('/outbounds')
    await flushPromises()
    expect(transport.requests.map(req => req.url)).toEqual(Array(2).fill('api/clients/bootstrap'))
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.requests.map(req => req.url)).toEqual(Array(3).fill('api/clients/bootstrap'))

    await router.push('/clients')
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(4)
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(5)

    clearAuthenticated()
    await router.push('/inbounds')
    await flushPromises()
    expect(router.currentRoute.value.path).toBe('/login')
    await vi.advanceTimersByTimeAsync(20000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(5)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
  })

  it('ignores late responses from the previous route', async () => {
    let resolveLoad: ((value: TransportReply) => void) | undefined
    transport.setHandler((req) => {
      if (req.url === 'api/load') {
        return new Promise<TransportReply>((resolve) => { resolveLoad = resolve })
      }
      if (req.url === 'api/onlines') return ok({ outbound: ['out-1'] })
      return ok({})
    })
    await router.push(legacyPollPath)
    expect(transport.find('GET', 'api/load')).toHaveLength(1)
    await router.push('/outbounds')
    await flushPromises()
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
    resolveLoad!(ok({ config: {}, maintenance: true, outbounds: [{ id: 1, tag: 'late' }] }))
    await flushPromises()
    expect(Data().outbounds).toEqual([])
    expect(Data().maintenance).toBe(false)
    expect(Data().lastLoad).toBe(0)

    let resolveBootstrap: ((value: TransportReply) => void) | undefined
    transport.setHandler((req) => {
      if (req.url === 'api/clients/bootstrap') {
        if (resolveBootstrap) return ok({ revision: 'outbounds-current', maintenance: false })
        return new Promise<TransportReply>((resolve) => { resolveBootstrap = resolve })
      }
      if (req.url === 'api/load') return ok({ config: {}, maintenance: false, onlines: { user: [] } })
      return ok({})
    })
    await router.push('/clients')
    await flushPromises()
    expect(resolveBootstrap).toBeTruthy()
    await router.push('/outbounds')
    await flushPromises()
    resolveBootstrap!(ok({ revision: 'late-r', maintenance: true }))
    await flushPromises()
    expect(Data().clientRevision).toBe('outbounds-current')
    expect(Data().maintenance).toBe(false)
  })
})
