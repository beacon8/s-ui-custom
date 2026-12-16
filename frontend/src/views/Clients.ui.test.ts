import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import Clients from './Clients.vue'
import UserIps from '@/layouts/modals/UserIps.vue'
import { installTransport, ok, type TestTransport } from '@/clients/testTransport'
import type { ClientPageRow, ClientPageResponse } from '@/types/clients'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))
vi.mock('vue-router', async (importOriginal) => {
  const actual = await importOriginal<typeof import('vue-router')>()
  return {
    ...actual,
    useRouter: () => ({ currentRoute: { value: { query: {} } }, push: vi.fn() }),
  }
})

const baseRow = (id: number, extra: Partial<ClientPageRow> = {}): ClientPageRow => ({
  id,
  enable: true,
  name: `user-${id}`,
  group: 'g1',
  inbounds: [3, 1],
  volume: 0,
  expiry: 0,
  up: 10,
  down: 20,
  desc: '',
  remark: '',
  outboundId: id === 10 ? 5 : null,
  outboundAddress: id === 10 ? { status: 'ok', outbound: 'out-5', address: '203.0.113.10', port: 443 } : { status: 'unbound' },
  runtime: id === 10
    ? { online: true, connections: 2, ips: 1, upBps: 1000, downBps: 2000 }
    : null,
  ...extra,
})

const pageResponse = (items: ClientPageRow[], extra: Partial<ClientPageResponse> = {}): ClientPageResponse => ({
  items,
  total: items.length,
  nextCursor: '',
  sampledAt: 1700000000000,
  counts: { expired: 2, expiring: 1, quota: 3 },
  ...extra,
})

let transport: TestTransport
let wrapper: ReturnType<typeof mount> | null = null

beforeEach(() => {
  vi.useRealTimers()
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  transport = installTransport((req) => {
    if (req.url === 'api/clients/page') {
      return ok(pageResponse([baseRow(10), baseRow(11, { enable: false })], { total: 2 }))
    }
    if (req.url === 'api/clients/runtime') {
      return ok({
        sampledAt: 1700000001234,
        items: [
          { id: 10, runtime: { online: true, connections: 3, ips: 2, upBps: 3000, downBps: 4000 }, up: 10, down: 20, totalUp: 100, totalDown: 200, onlineAt: 55 },
          { id: 11, runtime: null, up: 0, down: 0, totalUp: 0, totalDown: 0, onlineAt: 0 },
        ],
      })
    }
    if (req.method === 'GET' && req.url === 'api/clients/options') {
      if (req.params.kind === 'inbound') {
        return ok({ items: [{ value: 1, label: 'in-1' }, { value: 3, label: 'in-3' }], nextCursor: '' })
      }
      if (req.params.kind === 'group') {
        return ok({ items: [{ value: 'g1', label: 'g1' }], nextCursor: '' })
      }
      return ok({ items: [], nextCursor: '' })
    }
    if (req.method === 'PATCH' && req.url === 'api/clients/10') {
      return ok({ id: 10, changes: { enable: false }, apply: { state: 'applied' } })
    }
    if (req.method === 'POST' && req.url === 'api/clients/selection') {
      return ok({ selectionId: 'snap-1', count: 2, expiresAt: Math.floor(Date.now() / 1000) + 300 })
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

describe('Clients.vue real UI through the HTTP transport', () => {
  it('loads one server page, polls runtime in one bounded POST, and never reads full data/addresses/rates', async () => {
    wrapper = mount(Clients, {
      global: {
        plugins: [antd, i18n],
        stubs: {
          ClientModal: true,
          ClientAddBulk: true,
          ClientImportNodes: true,
          SubscriptionsModal: true,
          ClientEditBulk: true,
          ClientNodesExport: true,
          QrCode: true,
          Stats: true,
          Sessions: true,
          UserIps: true,
        },
      },
    })
    await settle()
    expect(transport.find('GET', 'api/clients/page')).toHaveLength(1)
    expect(transport.find('GET', 'api/clients/page')[0].params).toMatchObject({ limit: 50, sort: 'id', order: 'asc' })
    expect(transport.find('POST', 'api/clients/runtime')).toHaveLength(1)
    expect(transport.find('POST', 'api/clients/runtime')[0].data).toEqual({ ids: [10, 11] })
    expect(transport.requests.some(r => r.url === 'api/load')).toBe(false)
    expect(transport.requests.some(r => r.url === 'api/outboundAddresses')).toBe(false)
    expect(transport.requests.some(r => r.url === 'api/userRates')).toBe(false)
    expect(transport.requests.some(r => r.url === 'api/clients')).toBe(false)
    // Only streamed options calls are allowed for selector labels.
    const optionsCalls = transport.find('GET', 'api/clients/options')
    expect(optionsCalls.every(r => ['inbound', 'group'].includes(String(r.params.kind)))).toBe(true)

    const text = wrapper.text()
    expect(text).toContain('user-10')
    expect(text).toContain('203.0.113.10')
    expect(text).toContain('3 / ∞')
    expect(text).toContain('Runtime unavailable')
    expect(text).toContain('in-3, in-1')
    expect(text).toContain('Expired (2)')
  })

  it('single switch sends one PATCH diff with no detail prefetch and updates only that row', async () => {
    wrapper = mount(Clients, {
      global: {
        plugins: [antd, i18n],
        stubs: {
          ClientModal: true, ClientAddBulk: true, ClientImportNodes: true, SubscriptionsModal: true,
          ClientEditBulk: true, ClientNodesExport: true, QrCode: true, Stats: true, Sessions: true, UserIps: true,
        },
      },
    })
    await settle()
    transport.reset()
    const switches = wrapper.findAll('.ant-switch')
    expect(switches.length).toBeGreaterThanOrEqual(2)
    await switches[0].trigger('click')
    await settle()
    const patches = transport.find('PATCH', 'api/clients/10')
    expect(patches).toHaveLength(1)
    expect(patches[0].data).toEqual({ enable: false })
    expect(transport.find('GET', 'api/clients/10')).toHaveLength(0)
    expect(transport.find('GET', 'api/clients/page')).toHaveLength(0)
    expect(transport.requests).toHaveLength(1)
  })

  it('freezes all filtered IDs via selection and shows snapshot selection', async () => {
    wrapper = mount(Clients, {
      global: {
        plugins: [antd, i18n],
        stubs: {
          ClientModal: true, ClientAddBulk: true, ClientImportNodes: true, SubscriptionsModal: true,
          ClientEditBulk: true, ClientNodesExport: true, QrCode: true, Stats: true, Sessions: true, UserIps: true,
        },
      },
    })
    await settle()
    const selectAll = wrapper.findAll('button').find(button => button.text().includes('Select all filtered'))
    expect(selectAll).toBeTruthy()
    await selectAll!.trigger('click')
    await settle()
    const selections = transport.find('POST', 'api/clients/selection')
    expect(selections).toHaveLength(1)
    expect(selections[0].data).toEqual({ filter: {} })
    expect(wrapper.text()).toContain('Selected all filtered (2)')
  })
})


describe('Clients.vue runtime unavailable, null-vs-zero and speed units', () => {
  it('uses unavailable for runtime:null and missing entries, and distinguishes null rates from reliable 0/0', async () => {
    const rows = [
      baseRow(20, { name: 'user-20', runtime: null }),
      baseRow(21, { name: 'user-21', runtime: { online: false, connections: 0, ips: 0, upBps: null, downBps: null } }),
      baseRow(22, { name: 'user-22', runtime: { online: false, connections: 0, ips: 0, upBps: 0, downBps: 0 } }),
      baseRow(23, { name: 'user-23', runtime: { online: false, connections: 0, ips: 0, upBps: 1000, downBps: 2000 } }),
    ]
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') return ok(pageResponse(rows, { total: 4, sampledAt: 1000 }))
      if (req.url === 'api/clients/runtime') {
        return ok({
          sampledAt: 2000,
          items: rows.map(r => ({
            id: r.id, runtime: r.runtime, up: 0, down: 0, totalUp: 0, totalDown: 0, onlineAt: 0,
          })),
        })
      }
      if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
      return ok({})
    })
    wrapper = mount(Clients, {
      global: {
        plugins: [antd, i18n],
        stubs: {
          ClientModal: true, ClientAddBulk: true, ClientImportNodes: true, SubscriptionsModal: true,
          ClientEditBulk: true, ClientNodesExport: true, QrCode: true, Stats: true, Sessions: true, UserIps: true,
        },
      },
    })
    await settle()
    expect(transport.find('POST', 'api/clients/runtime')).toHaveLength(1)
    expect(transport.find('POST', 'api/clients/runtime')[0].data).toEqual({ ids: [20, 21, 22, 23] })
    const rowText = (id: number) => wrapper!.find(`tr[data-row-key="${id}"]`).text()
    expect(rowText(20)).toContain('Runtime unavailable')
    expect(rowText(20)).not.toContain('0 / ∞')
    expect(rowText(20)).not.toContain('0 kbps')
    expect(rowText(21)).toContain('0 / ∞')
    expect(rowText(21)).toContain('—')
    expect(rowText(21)).not.toContain('Runtime unavailable')
    expect(rowText(21)).not.toContain('0 kbps')
    expect(rowText(22)).toContain('↓ 0 kbps / ↑ 0 kbps')
    // 2000/1000 bytes/s -> 16/8 kbps (multiplied by 8 exactly once).
    expect(rowText(23)).toContain('↓ 16.00 kbps / ↑ 8.00 kbps')
  })

  it('a runtime poll failure makes the current page unavailable instead of keeping stale online counters', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') {
        return ok(pageResponse([
          baseRow(10, { runtime: { online: true, connections: 2, ips: 1, upBps: 1000, downBps: 2000 } }),
          baseRow(11, { runtime: null }),
        ], { total: 2, sampledAt: 1000 }))
      }
      if (req.url === 'api/clients/runtime') {
        return { status: 503, data: { success: false, msg: 'Authorization: Bearer secret /api', obj: { code: 'UPSTREAM' } } }
      }
      if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
      return ok({})
    })
    wrapper = mount(Clients, {
      global: {
        plugins: [antd, i18n],
        stubs: {
          ClientModal: true, ClientAddBulk: true, ClientImportNodes: true, SubscriptionsModal: true,
          ClientEditBulk: true, ClientNodesExport: true, QrCode: true, Stats: true, Sessions: true, UserIps: true,
        },
      },
    })
    await settle()
    const text = wrapper.text()
    expect(text).not.toContain('2 / ∞')
    expect(text).toContain('Runtime unavailable')
    expect(text).not.toContain('secret')
    expect(text).not.toContain('Authorization')
  })
})


describe('Clients.vue stable session and IP identity', () => {
  const SessionsStub = {
    name: 'SessionsStub',
    props: {
      visible: { type: Boolean, default: false },
      resource: { type: String, default: '' },
      tag: { type: String, default: '' },
      clientId: { type: Number, default: undefined },
    },
    template: '<div class="sessions-stub" />',
  }

  it('passes the row client ID from same-name rows to sessions and requests IPs only by that stable ID', async () => {
    const runtime = (connections: number, ips: number) => ({ online: true, connections, ips, upBps: 1000, downBps: 2000 })
    const rows = [
      baseRow(101, { name: 'same-name', runtime: runtime(2, 1) }),
      baseRow(102, { name: 'same-name', runtime: runtime(3, 2) }),
    ]
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') return ok(pageResponse(rows, { total: 2 }))
      if (req.url === 'api/clients/runtime') {
        return ok({
          sampledAt: 1700000001234,
          items: rows.map(r => ({
            id: r.id, runtime: r.runtime, up: r.up, down: r.down, totalUp: 0, totalDown: 0, onlineAt: 0,
          })),
        })
      }
      if (req.url === 'api/clients/101/ips') {
        return ok({
          clientId: 101, count: 1, limit: 4, sampledAt: 1700000000123, nextCursor: '',
          ips: [{ ip: '198.51.100.101/32', sessions: 1, since: 1700000000 }],
        })
      }
      if (req.url === 'api/clients/102/ips') {
        return ok({
          clientId: 102, count: 1, limit: 4, sampledAt: 1700000000123, nextCursor: '',
          ips: [{ ip: '2001:db8:102::/64', sessions: 2, since: 1700000000 }],
        })
      }
      if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
      return ok({})
    })
    wrapper = mount(Clients, {
      global: {
        plugins: [antd, i18n],
        stubs: {
          teleport: true,
          ClientModal: true, ClientAddBulk: true, ClientImportNodes: true, SubscriptionsModal: true,
          ClientEditBulk: true, ClientNodesExport: true, QrCode: true, Stats: true,
          Sessions: SessionsStub,
        },
      },
    })
    await settle()
    expect(transport.find('POST', 'api/clients/runtime')).toHaveLength(1)
    const row101 = wrapper.find('tr[data-row-key="101"]')
    const row102 = wrapper.find('tr[data-row-key="102"]')
    expect(row101.exists()).toBe(true)
    expect(row102.exists()).toBe(true)

    const sessionsStub = wrapper.findComponent({ name: 'SessionsStub' })
    expect(sessionsStub.props('visible')).toBe(false)
    const onlineTag101 = row101.findAll('.ant-tag').find(tag => tag.text() === 'Online')
    expect(onlineTag101).toBeTruthy()
    await onlineTag101!.trigger('click')
    expect(sessionsStub.props('visible')).toBe(true)
    expect(sessionsStub.props('clientId')).toBe(101)
    expect(sessionsStub.props('tag')).toBe('same-name')
    expect(sessionsStub.props('resource')).toBe('user')

    // Close then open from the connections cell on the other same-name row.
    sessionsStub.vm.$emit('close')
    await settle()
    expect(sessionsStub.props('visible')).toBe(false)
    const connectionsTag102 = row102.findAll('.ant-tag').find(tag => tag.text() === '3 / ∞')
    expect(connectionsTag102).toBeTruthy()
    await connectionsTag102!.trigger('click')
    expect(sessionsStub.props('visible')).toBe(true)
    expect(sessionsStub.props('clientId')).toBe(102)
    expect(sessionsStub.props('tag')).toBe('same-name')

    // IPs from the first same-name row open the modal with that stable ID only.
    const ipTag101 = row101.findAll('.ant-tag').find(tag => tag.text() === '1 / ∞')
    expect(ipTag101).toBeTruthy()
    expect(ipTag101!.attributes('title')).toBeUndefined()
    expect(ipTag101!.attributes('aria-disabled')).toBeUndefined()
    await ipTag101!.trigger('click')
    await settle()
    await vi.waitFor(() => expect(transport.find('GET', 'api/clients/101/ips')).toHaveLength(1))
    expect(transport.find('GET', 'api/clients/101/ips')[0].params).toEqual({ limit: 50 })
    expect(wrapper.findComponent(UserIps).props('visible')).toBe(true)
    expect(wrapper.findComponent(UserIps).props('clientId')).toBe(101)
    expect(wrapper.findComponent(UserIps).props('user')).toBe('same-name')
    expect(wrapper.text()).toContain('198.51.100.101/32')
    expect(transport.requests.some(r => r.url === 'api/userIps')).toBe(false)

    wrapper.findComponent(UserIps).vm.$emit('close')
    await settle()
    expect(wrapper.findComponent(UserIps).props('visible')).toBe(false)

    // The other same-name row must use its own numeric ID, never the shared name.
    const ipTag102 = wrapper.find('tr[data-row-key="102"]').findAll('.ant-tag').find(tag => tag.text() === '2 / ∞')
    expect(ipTag102).toBeTruthy()
    await ipTag102!.trigger('click')
    await settle()
    await vi.waitFor(() => expect(transport.find('GET', 'api/clients/102/ips')).toHaveLength(1))
    expect(transport.find('GET', 'api/clients/102/ips')[0].params).toEqual({ limit: 50 })
    expect(wrapper.findComponent(UserIps).props('clientId')).toBe(102)
    expect(wrapper.text()).toContain('2001:db8:102::/64')
    expect(transport.find('GET', 'api/userIps')).toHaveLength(0)
    expect(transport.requests.some(r => r.url === 'api/userIps' || r.url === 'api/closeSessions')).toBe(false)
  })
})
