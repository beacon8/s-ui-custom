import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { defineComponent } from 'vue'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import Data from '@/store/modules/data'
import Clients from './Clients.vue'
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

const StatsStub = defineComponent({
  name: 'Stats',
  props: {
    visible: { type: Boolean, default: false },
    resource: { type: String, default: '' },
    tag: { type: String, default: '' },
    displayName: { type: String, default: '' },
  },
  template: '<div class="stats-stub" :data-visible="String(visible)" :data-resource="resource" :data-tag="tag" :data-name="displayName" />',
})

const row = (id: number, name: string): ClientPageRow => ({
  id,
  enable: true,
  name,
  group: 'g1',
  inbounds: [],
  volume: 0,
  expiry: 0,
  up: 10,
  down: 20,
  desc: '',
  remark: '',
  outboundId: null,
  outboundAddress: { status: 'unbound' },
  runtime: null,
})

const page = (items: ClientPageRow[]): ClientPageResponse => ({
  items,
  total: items.length,
  nextCursor: '',
  sampledAt: 1700000000000,
  counts: { expired: 0, expiring: 0, quota: 0 },
})

let transport: TestTransport
let wrapper: ReturnType<typeof mount> | null = null

beforeEach(() => {
  vi.useRealTimers()
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  Data().enableTraffic = true
  transport = installTransport((req) => {
    if (req.url === 'api/clients/page') {
      return ok(page([row(42, 'Alice'), row(43, 'Alice'), row(0, 'NoId')]))
    }
    if (req.url === 'api/clients/runtime') {
      return ok({ sampledAt: 1700000001234, items: [] })
    }
    if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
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

describe('Clients chart entry', () => {
  it('passes stable ID and display name per row, and never invents an ID when missing', async () => {
    wrapper = mount(Clients, {
      global: {
        plugins: [antd, i18n],
        stubs: {
          ClientModal: true, ClientAddBulk: true, ClientImportNodes: true, SubscriptionsModal: true,
          ClientEditBulk: true, ClientNodesExport: true, QrCode: true, Sessions: true, UserIps: true,
          Stats: StatsStub,
        },
      },
    })
    await settle()
    const stub = () => wrapper!.find('.stats-stub')
    const openFor = async (id: number) => {
      const chart = wrapper!.find(`tr[data-row-key="${id}"] button[aria-label="Traffic Chart"]`)
      expect(chart.exists()).toBe(true)
      await chart.trigger('click')
      await settle()
    }

    await openFor(42)
    expect(stub().attributes()).toMatchObject({
      'data-visible': 'true',
      'data-resource': 'client',
      'data-tag': '42',
      'data-name': 'Alice',
    })

    // Same display name, different stable ID.
    await openFor(43)
    expect(stub().attributes()).toMatchObject({
      'data-visible': 'true',
      'data-resource': 'client',
      'data-tag': '43',
      'data-name': 'Alice',
    })

    // Missing/zero ID falls back to the by-name entry without pretending to be stable.
    await openFor(0)
    expect(stub().attributes()).toMatchObject({
      'data-visible': 'true',
      'data-resource': 'user',
      'data-tag': 'NoId',
      'data-name': 'NoId',
    })
  })
})
