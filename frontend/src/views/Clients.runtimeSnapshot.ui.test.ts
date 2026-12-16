import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import Clients from './Clients.vue'
import { installTransport, ok, fail, type TestTransport } from '@/clients/testTransport'
import type { ClientPageRow, ClientPageResponse } from '@/types/clients'
import { formatDateTime } from '@/utils/formatDate'
import { push } from 'notivue'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))
vi.mock('vue-router', async (importOriginal) => {
  const actual = await importOriginal<typeof import('vue-router')>()
  return { ...actual, useRouter: () => ({ currentRoute: { value: { query: {} } }, push: vi.fn() }) }
})

const row = (id: number): ClientPageRow => ({
  id,
  enable: true,
  name: `user-${id}`,
  group: 'g1',
  inbounds: [],
  volume: 0,
  expiry: 0,
  up: 10,
  down: 20,
  desc: '',
  remark: '',
  runtime: null,
})

const pageResponse = (items: ClientPageRow[], extra: Partial<ClientPageResponse> = {}): ClientPageResponse => ({
  items,
  total: items.length,
  nextCursor: '',
  sampledAt: 1700000000000,
  counts: { expired: 1, expiring: 2, quota: 3 },
  ...extra,
})

let transport: TestTransport
let wrapper: ReturnType<typeof mount> | null = null
let stalePage2 = false
let freshSnapshot = false

beforeEach(() => {
  vi.useRealTimers()
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  stalePage2 = false
  freshSnapshot = false
  vi.mocked(push.error).mockClear()
  vi.mocked(push.success).mockClear()
  transport = installTransport((req) => {
    if (req.url === 'api/clients/page') {
      if (req.params.state === 'online') {
        if (req.params.page === 2) {
          if (stalePage2) {
            return fail('secret stale snapshot', { code: 'RUNTIME_SNAPSHOT_STALE', message: 'secret stale snapshot' }, 200)
          }
          return ok(pageResponse([row(21)], { total: 60, sampledAt: 1700000222000, runtimeSnapshot: 'snap-ui-1' }))
        }
        if (freshSnapshot || req.params.runtimeSnapshot === 'snap-ui-2') {
          return ok(pageResponse([row(30)], { total: 60, sampledAt: 1700000333000, runtimeSnapshot: 'snap-ui-2' }))
        }
        return ok(pageResponse([row(20), row(10)], { total: 60, sampledAt: 1700000222000, runtimeSnapshot: 'snap-ui-1' }))
      }
      return ok(pageResponse([row(1), row(2)], { total: 2, sampledAt: 1700000000000 }))
    }
    if (req.url === 'api/clients/runtime') {
      return ok({
        sampledAt: 1700000999000,
        items: [
          { id: 1, runtime: { online: true, connections: 2, ips: 1, upBps: 100, downBps: 200 }, up: 1, down: 2, totalUp: 3, totalDown: 4, onlineAt: 5 },
          { id: 2, runtime: null, up: 0, down: 0, totalUp: 0, totalDown: 0, onlineAt: 0 },
          { id: 20, runtime: { online: true, connections: 3, ips: 1, upBps: 100, downBps: 200 }, up: 1, down: 2, totalUp: 3, totalDown: 4, onlineAt: 5 },
          { id: 10, runtime: { online: true, connections: 1, ips: 1, upBps: 100, downBps: 200 }, up: 1, down: 2, totalUp: 3, totalDown: 4, onlineAt: 5 },
          { id: 30, runtime: { online: true, connections: 4, ips: 1, upBps: 100, downBps: 200 }, up: 1, down: 2, totalUp: 3, totalDown: 4, onlineAt: 5 },
        ],
      })
    }
    if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
    if (req.url === 'api/clients/selection') {
      return ok({ selectionId: `sel-${transport.find('POST', 'api/clients/selection').length}`, count: 60, expiresAt: Math.floor(Date.now() / 1000) + 300 })
    }
    return ok({})
  })
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  transport.restore()
})

const settle = async () => {
  await flushPromises()
  await new Promise(resolve => setTimeout(resolve, 0))
  await flushPromises()
}

const mountClients = async () => {
  const w = mount(Clients, {
    global: {
      plugins: [antd, i18n],
      stubs: {
        ClientModal: true, ClientAddBulk: true, ClientImportNodes: true, SubscriptionsModal: true,
        ClientEditBulk: true, ClientNodesExport: true, QrCode: true, Stats: true, Sessions: true, UserIps: true,
      },
    },
  })
  await settle()
  return w
}

describe('Clients.vue runtime snapshot UI', () => {
  it('shows the page snapshot sampledAt instead of the later runtime poll time', async () => {
    wrapper = await mountClients()
    const vm = wrapper.vm as unknown as {
      applyFilter: (f: Record<string, unknown>) => Promise<unknown>
      refreshRuntime: () => Promise<{ ok: boolean }>
    }
    await vm.applyFilter({ state: 'online' })
    await settle()
    expect(wrapper.text()).toContain(formatDateTime(1700000222))
    const polled = await vm.refreshRuntime()
    expect(polled.ok).toBe(true)
    await settle()
    expect(transport.find('POST', 'api/clients/runtime').at(-1)?.data).toEqual({ ids: [20, 10] })
    expect(wrapper.text()).toContain(formatDateTime(1700000222))
    expect(wrapper.text()).not.toContain(formatDateTime(1700000999))
    const calls = transport.find('GET', 'api/clients/page')
    expect(calls.at(-1)?.params.state).toBe('online')
    expect('runtimeSnapshot' in (calls.at(-1)?.params ?? {})).toBe(false)
  })

  it('sends runtimeSnapshot with select-all and keeps frozen selection through stale paging, then prompts manual refresh', async () => {
    wrapper = await mountClients()
    const vm = wrapper.vm as unknown as {
      applyFilter: (f: Record<string, unknown>) => Promise<unknown>
      goToPage: (p: number) => Promise<unknown>
      refreshPage: () => Promise<unknown>
    }
    await vm.applyFilter({ state: 'online' })
    await settle()
    expect(transport.find('GET', 'api/clients/page').at(-1)?.params.state).toBe('online')

    const selectAll = wrapper.findAll('button').find(button => button.text().includes('Select all filtered'))
    expect(selectAll).toBeTruthy()
    await selectAll!.trigger('click')
    await settle()
    const selectionCalls = transport.find('POST', 'api/clients/selection')
    expect(selectionCalls).toHaveLength(1)
    expect(selectionCalls[0].data).toEqual({ filter: { state: 'online' }, runtimeSnapshot: 'snap-ui-1' })
    expect(wrapper.text()).toContain('Selected all filtered (60)')

    stalePage2 = true
    await vm.goToPage(2)
    await settle()
    const getCalls = transport.find('GET', 'api/clients/page')
    expect(getCalls).toHaveLength(3)
    expect(getCalls[2].params).toMatchObject({ page: 2, state: 'online', runtimeSnapshot: 'snap-ui-1' })
    expect(wrapper.text()).toContain(i18n.global.t('client.runtimeSnapshotStale'))
    expect(wrapper.text()).not.toContain('secret stale snapshot')
    expect(wrapper.text()).toContain('user-20')
    expect(wrapper.text()).toContain('Selected all filtered (60)')
    expect(selectAll!.attributes('disabled')).toBeDefined()
    await settle()
    expect(transport.find('GET', 'api/clients/page')).toHaveLength(3)

    // Stale snapshot cannot start another cross-page selection; no fallback request is sent.
    await selectAll!.trigger('click')
    await settle()
    expect(transport.find('POST', 'api/clients/selection')).toHaveLength(1)
    expect(vi.mocked(push.error).mock.calls.some(call => JSON.stringify(call).includes(i18n.global.t('client.runtimeSnapshotStale')))).toBe(true)

    stalePage2 = false
    freshSnapshot = true
    await vm.refreshPage()
    await settle()
    const refreshed = transport.find('GET', 'api/clients/page').at(-1)!
    expect(refreshed.params.state).toBe('online')
    expect(refreshed.params.page ?? 1).toBe(1)
    expect('runtimeSnapshot' in refreshed.params).toBe(false)
    expect(wrapper.text()).toContain('user-30')
    expect(wrapper.text()).not.toContain(i18n.global.t('client.runtimeSnapshotStale'))

    await selectAll!.trigger('click')
    await settle()
    const afterRefresh = transport.find('POST', 'api/clients/selection')
    expect(afterRefresh).toHaveLength(2)
    expect(afterRefresh[1].data).toEqual({ filter: { state: 'online' }, runtimeSnapshot: 'snap-ui-2' })
  })
})

describe('Clients.vue runtime snapshot active refresh recovery', () => {
  const runtimeItems = (ids: number[]) => ok({
    sampledAt: 1700000999000,
    items: ids.map(id => ({
      id,
      runtime: { online: true, connections: 2, ips: 1, upBps: 100, downBps: 200 },
      up: 1, down: 2, totalUp: 3, totalDown: 4, onlineAt: 5,
    })),
  })

  it('shows a visible refresh action and disables desktop pagination on stale, recovering page 1 while keeping the frozen selection', async () => {
    let fresh = false
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') {
        if (req.params.state === 'online') {
          if (req.params.page === 2) {
            return fail('secret stale', { code: 'RUNTIME_SNAPSHOT_STALE', message: 'secret stale' }, 200)
          }
          if (fresh || req.params.runtimeSnapshot === 'snap-ui-2') {
            return ok(pageResponse([row(30)], { total: 60, sampledAt: 1700000333000, runtimeSnapshot: 'snap-ui-2' }))
          }
          return ok(pageResponse([row(20), row(10)], { total: 60, sampledAt: 1700000222000, runtimeSnapshot: 'snap-ui-1' }))
        }
        return ok(pageResponse([row(1), row(2)], { total: 2, sampledAt: 1700000000000 }))
      }
      if (req.url === 'api/clients/runtime') return runtimeItems([1, 2, 20, 10, 30])
      if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
      if (req.url === 'api/clients/selection') {
        return ok({ selectionId: 'sel-ui', count: 60, expiresAt: Math.floor(Date.now() / 1000) + 300 })
      }
      return ok({})
    })
    wrapper = await mountClients()
    const vm = wrapper.vm as unknown as {
      applyFilter: (f: Record<string, unknown>) => Promise<unknown>
      goToPage: (p: number) => Promise<unknown>
    }
    await vm.applyFilter({ state: 'online' })
    await settle()
    const selectAll = wrapper.findAll('button').find(button => button.text().includes('Select all filtered'))
    expect(selectAll).toBeTruthy()
    await selectAll!.trigger('click')
    await settle()
    expect(wrapper.text()).toContain('Selected all filtered (60)')
    expect(transport.find('POST', 'api/clients/selection')[0].data).toEqual({ filter: { state: 'online' }, runtimeSnapshot: 'snap-ui-1' })

    await vm.goToPage(2)
    await settle()
    expect(wrapper.text()).toContain(i18n.global.t('client.runtimeSnapshotStale'))
    expect(wrapper.text()).not.toContain('secret stale')
    expect(wrapper.text()).toContain('Selected all filtered (60)')

    const refreshButton = wrapper.find(`button[aria-label="${i18n.global.t('client.refreshRuntime')}"]`)
    expect(refreshButton.exists()).toBe(true)
    expect(refreshButton.attributes('disabled')).toBeUndefined()
    const pagination = wrapper.find('.ant-pagination')
    expect(pagination.exists()).toBe(true)
    expect(pagination.classes().includes('ant-pagination-disabled')).toBe(true)

    fresh = true
    await refreshButton.trigger('click')
    await settle()
    await vi.waitFor(() => expect(wrapper!.text()).toContain('user-30'))
    const last = transport.find('GET', 'api/clients/page').at(-1)!
    expect(last.params.state).toBe('online')
    expect(last.params.page ?? 1).toBe(1)
    expect('runtimeSnapshot' in last.params).toBe(false)
    expect(wrapper.text()).not.toContain(i18n.global.t('client.runtimeSnapshotStale'))
    expect(wrapper.text()).toContain('Selected all filtered (60)')
  })

  it('offers mobile refresh recovery with disabled mobile pagination when the runtime snapshot credential is missing', async () => {
    const originalWidth = window.innerWidth
    window.innerWidth = 375
    let fresh = false
    try {
      transport.setHandler((req) => {
        if (req.url === 'api/clients/page') {
          if (req.params.state === 'online') {
            if (fresh) return ok(pageResponse([row(30)], { total: 60, sampledAt: 1700000333000, runtimeSnapshot: 'snap-m2' }))
            return ok(pageResponse([row(20)], { total: 60, sampledAt: 1700000222000 }))
          }
          return ok(pageResponse([row(1)], { total: 1, sampledAt: 1700000000000 }))
        }
        if (req.url === 'api/clients/runtime') return runtimeItems([1, 20, 30])
        if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
        return ok({})
      })
      wrapper = await mountClients()
      const vm = wrapper.vm as unknown as { applyFilter: (f: Record<string, unknown>) => Promise<unknown> }
      await vm.applyFilter({ state: 'online' })
      await settle()
      expect(wrapper.find('.client-cards').exists()).toBe(true)
      expect(wrapper.text()).toContain('user-20')
      expect(wrapper.text()).toContain(i18n.global.t('client.runtimeSnapshotStale'))

      const refreshButton = wrapper.find(`button[aria-label="${i18n.global.t('client.refreshRuntime')}"]`)
      expect(refreshButton.exists()).toBe(true)
      expect(refreshButton.attributes('disabled')).toBeUndefined()
      const pagination = wrapper.find('.client-cards-pagination')
      expect(pagination.exists()).toBe(true)
      expect(pagination.classes().includes('ant-pagination-disabled')).toBe(true)

      fresh = true
      await refreshButton.trigger('click')
      await settle()
      await vi.waitFor(() => expect(wrapper!.text()).toContain('user-30'))
      expect(wrapper.text()).not.toContain(i18n.global.t('client.runtimeSnapshotStale'))
      const last = transport.find('GET', 'api/clients/page').at(-1)!
      expect(last.params.state).toBe('online')
      expect('runtimeSnapshot' in last.params).toBe(false)
      expect(last.params.page ?? 1).toBe(1)
    } finally {
      window.innerWidth = originalWidth
    }
  })

  it('keeps deep page rows, snapshot time, page number and frozen selection visible when refresh fails, then recovers on retry', async () => {
    let failRefresh = false
    let fresh = false
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') {
        if (req.params.state === 'online') {
          if (req.params.page === 2) {
            return ok(pageResponse([row(21)], { total: 60, sampledAt: 1700000222000, runtimeSnapshot: 'snap-ui-1' }))
          }
          if (failRefresh) return fail('gateway failed', { code: 'UPSTREAM' }, 503)
          if (fresh) return ok(pageResponse([row(30)], { total: 60, sampledAt: 1700000333000, runtimeSnapshot: 'snap-ui-2' }))
          return ok(pageResponse([row(20), row(10)], { total: 60, sampledAt: 1700000222000, runtimeSnapshot: 'snap-ui-1' }))
        }
        return ok(pageResponse([row(1), row(2)], { total: 2, sampledAt: 1700000000000 }))
      }
      if (req.url === 'api/clients/runtime') return runtimeItems([1, 2, 20, 10, 21, 30])
      if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
      if (req.url === 'api/clients/selection') {
        return ok({ selectionId: 'sel-ui', count: 60, expiresAt: Math.floor(Date.now() / 1000) + 300 })
      }
      return ok({})
    })
    wrapper = await mountClients()
    const vm = wrapper.vm as unknown as {
      applyFilter: (f: Record<string, unknown>) => Promise<unknown>
      goToPage: (p: number) => Promise<unknown>
    }
    await vm.applyFilter({ state: 'online' })
    await settle()
    const selectAll = wrapper.findAll('button').find(button => button.text().includes('Select all filtered'))
    await selectAll!.trigger('click')
    await settle()
    await vm.goToPage(2)
    await settle()
    expect(wrapper.text()).toContain('user-21')
    expect(wrapper.text()).toContain('Selected all filtered (60)')
    expect(wrapper.find('.ant-pagination-item-active').text()).toBe('2')

    failRefresh = true
    fresh = true
    const refreshButton = wrapper.find(`button[aria-label="${i18n.global.t('client.refreshRuntime')}"]`)
    expect(refreshButton.exists()).toBe(true)
    await refreshButton.trigger('click')
    await settle()
    expect(wrapper.text()).toContain('user-21')
    expect(wrapper.text()).not.toContain('user-30')
    expect(wrapper.text()).toContain(formatDateTime(1700000222))
    expect(wrapper.find('.ant-pagination-item-active').text()).toBe('2')
    expect(wrapper.text()).toContain('Selected all filtered (60)')
    expect(wrapper.text()).toContain('gateway failed')
    expect(refreshButton.attributes('disabled')).toBeUndefined()

    failRefresh = false
    const retryButton = wrapper.find(`button[aria-label="${i18n.global.t('client.refreshRuntime')}"]`)
    expect(retryButton.exists()).toBe(true)
    await retryButton.trigger('click')
    await settle()
    await vi.waitFor(() => expect(wrapper!.text()).toContain('user-30'))
    expect(wrapper.text()).toContain(formatDateTime(1700000333))
    expect(wrapper.find('.ant-pagination-item-active').text()).toBe('1')
    expect(wrapper.text()).toContain('Selected all filtered (60)')
    expect(wrapper.text()).not.toContain('gateway failed')
  })
})
