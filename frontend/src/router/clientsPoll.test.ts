import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { flushPromises } from '@vue/test-utils'
import { installTransport, ok, type TestTransport } from '@/clients/testTransport'
import { setAuthenticated, clearAuthenticated } from '@/plugins/auth'
import Data from '@/store/modules/data'
import router from '@/router'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

let transport: TestTransport

beforeEach(async () => {
  vi.useFakeTimers()
  setActivePinia(createPinia())
  localStorage.clear()
  localStorage.setItem('locale', 'en')
  setAuthenticated()
  transport = installTransport((req) => {
    if (req.url === 'api/clients/bootstrap') {
      return ok({ revision: 'r1', maintenance: false, subURI: 'https://sub/', enableTraffic: true, os: 'linux' })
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
    await router.push('/inbounds')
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
    await router.push('/outbounds')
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
