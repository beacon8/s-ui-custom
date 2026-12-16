import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { RouterView } from 'vue-router'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import { clearAuthenticated, setAuthenticated } from '@/plugins/auth'
import { installTransport, ok, type TestTransport, type TransportReply } from '@/clients/testTransport'
import router from '@/router'
import Data from '@/store/modules/data'

vi.hoisted(() => {
  Object.defineProperty(window, 'BASE_URL', { configurable: true, value: '/test-panel/' })
})
vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

const bootstrap = 'api/clients/bootstrap'
const page = 'api/outbounds/page'
const online = 'api/outbounds/onlines'
const missing = '/unmatched-216'
let transport: TestTransport
let wrapper: VueWrapper | undefined
let originalVisibility: PropertyDescriptor | undefined

async function visibility(state: 'visible' | 'hidden') {
  Object.defineProperty(document, 'visibilityState', { configurable: true, value: state })
  document.dispatchEvent(new Event('visibilitychange'))
  await flushPromises()
}

const flushRoute = async (path: string) => {
  await router.push(path)
  await flushPromises()
}

function noFullReads() {
  for (const path of ['api/load', 'api/onlines', 'api/clients', 'api/outbounds']) {
    expect(transport.requests.some(req => req.url === path), path).toBe(false)
  }
}

beforeEach(() => {
  vi.useFakeTimers()
  originalVisibility = Object.getOwnPropertyDescriptor(document, 'visibilityState')
  Object.defineProperty(document, 'visibilityState', { configurable: true, value: 'visible' })
  setActivePinia(createPinia())
  localStorage.clear()
  setAuthenticated()
  transport = installTransport(req => {
    if (req.url === bootstrap) return ok({ revision: 'outbounds-rev', maintenance: true, enableTraffic: true })
    if (req.url === page) return ok({
      items: [{ id: 16, tag: 'out-page', type: 'socks' }], total: 1, revision: 'row-rev',
      counts: { total: 1, testable: 1, selectable: 1, filteredTestable: 1, filteredSelectable: 1 },
    })
    if (req.url === online) return ok({ online: [] })
    return ok({})
  })
})

afterEach(async () => {
  wrapper?.unmount()
  wrapper = undefined
  clearAuthenticated()
  await flushRoute('/login')
  if (originalVisibility) Object.defineProperty(document, 'visibilityState', originalVisibility)
  else Reflect.deleteProperty(document, 'visibilityState')
  transport.restore()
  vi.useRealTimers()
})

describe('unmatched routes and outbound bootstrap', () => {
  it('keeps a cold unknown path under the configured base and starts no data timer', async () => {
    await flushRoute(missing)
    expect(router.currentRoute.value.matched).toEqual([])
    expect(window.location.pathname).toBe(`/test-panel${missing}`)
    await visibility('hidden')
    await vi.advanceTimersByTimeAsync(10000)
    await visibility('visible')
    await vi.advanceTimersByTimeAsync(10000)
    expect(transport.requests).toEqual([])
  })

  it('stops active polling on an unknown path and ignores a late bootstrap before returning', async () => {
    let reply: ((value: TransportReply) => void) | undefined
    transport.setHandler(req => req.url === bootstrap && !reply
      ? new Promise(resolve => { reply = resolve })
      : ok({ revision: 'current', maintenance: false, enableTraffic: true }))
    await flushRoute('/clients')
    expect(transport.find('GET', bootstrap)).toHaveLength(1)
    expect(reply).toBeDefined()
    await flushRoute(missing)
    reply!(ok({ revision: 'old', maintenance: true, enableTraffic: false }))
    await flushPromises()
    expect(Data().clientRevision).not.toBe('old')
    await vi.advanceTimersByTimeAsync(20000)
    expect(transport.find('GET', bootstrap)).toHaveLength(1)
    noFullReads()
    await flushRoute('/clients')
    expect(Data().clientRevision).toBe('current')
    await vi.advanceTimersByTimeAsync(10000)
    expect(transport.find('GET', bootstrap)).toHaveLength(3)
    noFullReads()
  })

  it('sends unauthenticated unknown paths and protected outbounds to login with no polling', async () => {
    clearAuthenticated()
    await flushRoute(missing)
    expect(window.location.pathname).toBe('/test-panel/login')
    await flushRoute('/outbounds')
    expect(router.currentRoute.value.path).toBe('/login')
    await vi.advanceTimersByTimeAsync(20000)
    expect(transport.requests).toEqual([])
  })

  it('direct outbound entry loads flags and keeps the page and public timers on separate cadences', async () => {
    await flushRoute('/outbounds')
    wrapper = mount(RouterView, { global: { plugins: [router, antd, i18n], stubs: { AppIcon: true, UpdateModal: true } } })
    await flushPromises()
    expect(transport.find('GET', bootstrap)).toHaveLength(1)
    expect(Data().maintenance).toBe(true)
    expect(Data().enableTraffic).toBe(true)
    expect(transport.find('GET', page)).toHaveLength(1)
    expect(transport.find('POST', online)[0].data).toEqual({ ids: [16] })
    await vi.advanceTimersByTimeAsync(5000)
    expect(transport.find('GET', page)).toHaveLength(2)
    expect(transport.find('GET', bootstrap)).toHaveLength(1)
    await vi.advanceTimersByTimeAsync(5000)
    expect(transport.find('GET', page)).toHaveLength(3)
    expect(transport.find('GET', bootstrap)).toHaveLength(2)
    expect(transport.find('POST', online)).toHaveLength(3)
    await visibility('hidden')
    await vi.advanceTimersByTimeAsync(15000)
    expect(transport.find('GET', page)).toHaveLength(3)
    expect(transport.find('GET', bootstrap)).toHaveLength(2)
    await visibility('visible')
    expect(transport.find('GET', page)).toHaveLength(4)
    expect(transport.find('GET', bootstrap)).toHaveLength(3)
    clearAuthenticated()
    await flushRoute('/login')
    await vi.advanceTimersByTimeAsync(20000)
    expect(transport.find('GET', page)).toHaveLength(4)
    expect(transport.find('GET', bootstrap)).toHaveLength(3)
    noFullReads()
  })

  it('refreshes on entry from a lightweight route and fences stale replies on departure', async () => {
    let late: ((value: TransportReply) => void) | undefined
    let calls = 0
    transport.setHandler(req => {
      if (req.url !== bootstrap) return ok({})
      calls++
      if (calls === 2) return new Promise(resolve => { late = resolve })
      return ok({ revision: `rev-${calls}`, maintenance: calls === 4, enableTraffic: calls === 4 })
    })
    await flushRoute('/clients')
    expect(Data().clientRevision).toBe('rev-1')
    await flushRoute('/outbounds')
    expect(transport.find('GET', bootstrap)).toHaveLength(2)
    expect(late).toBeDefined()
    await flushRoute('/settings')
    expect(Data().clientRevision).toBe('rev-3')
    late!(ok({ revision: 'stale-outbound', maintenance: true }))
    await flushPromises()
    expect(Data().clientRevision).toBe('rev-3')
    await flushRoute('/outbounds')
    expect(Data().clientRevision).toBe('rev-4')
    expect(Data().maintenance).toBe(true)
    expect(Data().enableTraffic).toBe(true)
    await vi.advanceTimersByTimeAsync(10000)
    expect(calls).toBe(5)
    noFullReads()
  })
})
