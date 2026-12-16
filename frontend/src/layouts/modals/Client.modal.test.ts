import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import ClientModal from './Client.vue'
import QrCode from './QrCode.vue'
import { installTransport, ok, type TestTransport } from '@/clients/testTransport'
import type { Client } from '@/types/clients'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

const detail = (): Client => ({
  id: 1,
  enable: true,
  name: 'alice',
  group: 'g1',
  inbounds: [1, 3],
  links: [
    { type: 'local', uri: 'vless://local-1', remark: 'local' },
    { type: 'external', uri: 'https://ext.example/sub', remark: 'ext' },
  ],
  volume: 1024 ** 3,
  expiry: 0,
  up: 10,
  down: 20,
  totalUp: 30,
  totalDown: 40,
  desc: 'd',
  remark: 'r',
  maxConns: 5,
  ipLimit: 2,
  upMbps: 10,
  downMbps: 20,
  delayStart: false,
  autoReset: false,
  resetDays: 0,
  nextReset: 0,
  uuid: 'uuid-original',
  config: {
    mixed: { username: 'alice', password: 'pw' },
    vmess: { name: 'alice', uuid: 'uuid-original' },
  },
  outboundId: 5,
  dynamicDownEnabled: false,
  dynamicDownThresholdMbps: 100,
  dynamicDownTriggerSeconds: 60,
  dynamicDownLimitMbps: 30,
  dynamicDownLimitSeconds: 600,
})

let transport: TestTransport
let wrapper: ReturnType<typeof mount> | null = null

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  transport = installTransport((req) => {
    if (req.method === 'GET' && req.url === 'api/clients/1') return ok(detail())
    if (req.method === 'PATCH' && req.url === 'api/clients/1') {
      return ok({ id: 1, changes: {}, apply: { state: 'applied', version: 'v1' } })
    }
    if (req.method === 'POST' && req.url === 'api/clients') {
      return ok({ id: 2, changes: {}, apply: { state: 'notRequired' } })
    }
    if (req.method === 'POST' && req.url === 'api/clients/1/actions') {
      return ok({ id: 1, changes: {}, apply: { state: 'applied' } })
    }
    if (req.method === 'GET' && req.url === 'api/clients/options') {
      if (req.params.kind === 'inbound') return ok({ items: [{ value: 1, label: 'in-1' }, { value: 3, label: 'in-3' }], nextCursor: '' })
      if (req.params.kind === 'outbound') return ok({ items: [{ value: 5, label: 'out-5' }], nextCursor: '' })
      if (req.params.kind === 'group') return ok({ items: [{ value: 'g1', label: 'g1' }], nextCursor: '' })
      return ok({ items: [], nextCursor: '' })
    }
    return ok({})
  })
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  transport.restore()
})

const mountClient = async (id: number) => {
  const w = mount(ClientModal, {
    props: { visible: false, id },
    global: { plugins: [antd, i18n], stubs: { DatePick: true } },
  })
  await w.setProps({ visible: true, id })
  await flushPromises()
  await new Promise(resolve => setTimeout(resolve, 0))
  await flushPromises()
  return w
}

describe('Client modal single writes', () => {
  it('loads detail on open and saves only the changed remark without credentials or a prefetch write', async () => {
    wrapper = await mountClient(1)
    expect(transport.find('GET', 'api/clients/1')).toHaveLength(1)
    const vm = wrapper.vm as unknown as { client: Client, saveChanges: () => Promise<void> }
    vm.client.remark = 'new remark'
    await vm.saveChanges()
    await flushPromises()
    const patches = transport.find('PATCH', 'api/clients/1')
    expect(patches).toHaveLength(1)
    expect(patches[0].data).toEqual({ remark: 'new remark' })
    expect(JSON.stringify(patches[0].data)).not.toContain('uuid-original')
    expect(JSON.stringify(patches[0].data)).not.toContain('config')
    expect(transport.find('POST', 'api/save')).toHaveLength(0)
  })

  it('a rename alone does not resend or clear credentials', async () => {
    wrapper = await mountClient(1)
    const vm = wrapper.vm as unknown as { client: Client, saveChanges: () => Promise<void> }
    vm.client.name = 'alice2'
    await vm.saveChanges()
    await flushPromises()
    const patch = transport.find('PATCH', 'api/clients/1')[0].data as Record<string, unknown>
    expect(patch).toEqual({ name: 'alice2' })
    expect('config' in patch).toBe(false)
    expect('uuid' in patch).toBe(false)
  })

  it('sends explicit 0, false and empty strings/arrays only for changed fields', async () => {
    wrapper = await mountClient(1)
    const vm = wrapper.vm as unknown as { client: Client, saveChanges: () => Promise<void> }
    vm.client.maxConns = 0
    vm.client.ipLimit = 0
    vm.client.remark = ''
    vm.client.enable = false
    vm.client.inbounds = []
    await vm.saveChanges()
    await flushPromises()
    const patch = transport.find('PATCH', 'api/clients/1')[0].data as Record<string, unknown>
    expect(patch).toEqual({
      maxConns: 0,
      ipLimit: 0,
      remark: '',
      enable: false,
      inbounds: [],
    })
  })

  it('creates with a sanitized whitelist and no id/counters/server fields', async () => {
    wrapper = await mountClient(0)
    const vm = wrapper.vm as unknown as { client: Client, saveChanges: () => Promise<void> }
    vm.client.name = 'created'
    vm.client.volume = 0
    vm.client.enable = false
    await vm.saveChanges()
    await flushPromises()
    const creates = transport.find('POST', 'api/clients')
    expect(creates).toHaveLength(1)
    const payload = creates[0].data as Record<string, unknown>
    expect(payload.name).toBe('created')
    expect(payload.enable).toBe(false)
    expect(payload.volume).toBe(0)
    expect(payload.id).toBeUndefined()
    expect(payload.up).toBeUndefined()
    expect(payload.down).toBeUndefined()
    expect(payload.createdAt).toBeUndefined()
    expect(payload.runtime).toBeUndefined()
    expect((creates[0].headers['content-type'] ?? '').includes('application/json')).toBe(true)
  })

  it('reset usage is an explicit action with Idempotency-Key and re-reads detail', async () => {
    wrapper = await mountClient(1)
    const vm = wrapper.vm as unknown as { resetUsage: () => Promise<void> }
    await vm.resetUsage()
    await flushPromises()
    const actions = transport.find('POST', 'api/clients/1/actions')
    expect(actions).toHaveLength(1)
    expect(actions[0].data).toEqual({ action: 'resetUsage', params: {} })
    expect(actions[0].headers['idempotency-key']).toBeTruthy()
    expect(transport.find('GET', 'api/clients/1')).toHaveLength(2)
    expect(transport.find('POST', 'api/clients/1/actions')[0].data).not.toHaveProperty('up')
  })
})

describe('QrCode detail loading', () => {
  it('uses GET clients/:id instead of the legacy list endpoint', async () => {
    wrapper = mount(QrCode, {
      props: { visible: false, id: 1 },
      global: { plugins: [antd, i18n] },
    })
    await wrapper.setProps({ visible: true, id: 1 })
    await flushPromises()
    expect(transport.find('GET', 'api/clients/1')).toHaveLength(1)
    expect(transport.requests.filter(r => r.url === 'api/clients')).toHaveLength(0)
  })
})


describe('Client inbound selector order and explicit select-all', () => {
  const orderedDetail = (): Client => ({ ...detail(), inbounds: [12, 10, 11] })

  beforeEach(() => {
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/clients/1') return ok(orderedDetail())
      if (req.method === 'GET' && req.url === 'api/clients/options') {
        if (req.params.ids) {
          const ids = String(req.params.ids).split(',').map(Number)
          return ok({ items: ids.map(id => ({ value: id, label: `in-${id}` })), nextCursor: '' })
        }
        if (req.params.kind === 'inbound') {
          if (req.params.cursor === 'c2') return ok({ items: [{ value: 9, label: 'in-9' }, { value: 8, label: 'in-8' }], nextCursor: '' })
          return ok({ items: [{ value: 12, label: 'in-12' }, { value: 10, label: 'in-10' }, { value: 11, label: 'in-11' }], nextCursor: 'c2' })
        }
        return ok({ items: [], nextCursor: '' })
      }
      if (req.method === 'GET' && req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
      return ok({})
    })
  })

  it('keeps existing inbound order and does not reorder on add/remove', async () => {
    wrapper = await mountClient(1)
    const vm = wrapper.vm as unknown as { client: Client, clientInbounds: number[] }
    expect(vm.client.inbounds).toEqual([12, 10, 11])
    expect(vm.clientInbounds).toEqual([12, 10, 11])
    vm.clientInbounds = [12, 11]
    expect(vm.client.inbounds).toEqual([12, 11])
    vm.clientInbounds = [12, 11, 5]
    expect(vm.client.inbounds).toEqual([12, 11, 5])
  })

  it('select-all reads all unfiltered pages once and sets a deterministic order; failure keeps old selection', async () => {
    wrapper = await mountClient(1)
    const vm = wrapper.vm as unknown as { client: Client, setAllInbounds: () => Promise<void> }
    await vm.setAllInbounds()
    expect(vm.client.inbounds).toEqual([8, 9, 10, 11, 12])
    const allCalls = transport.requests.filter(r => r.url === 'api/clients/options'
      && r.params.kind === 'inbound' && r.params.ids === undefined && r.params.q === undefined)
    expect(allCalls.map(r => r.params.cursor ?? '')).toEqual(['', 'c2'])

    // Second page failure must leave the previous selection untouched.
    const before = [...vm.client.inbounds]
    let call = 0
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/clients/1') return ok(orderedDetail())
      if (req.method === 'GET' && req.url === 'api/clients/options') {
        if (req.params.kind === 'inbound' && req.params.ids === undefined && req.params.q === undefined) {
          call++
          if (call === 1) return ok({ items: [{ value: 2, label: 'in-2' }], nextCursor: 'next' })
          return { status: 503, data: { success: false, msg: 'second page down', obj: { code: 'UPSTREAM' } } }
        }
        return ok({ items: [], nextCursor: '' })
      }
      return ok({})
    })
    await vm.setAllInbounds()
    expect(vm.client.inbounds).toEqual(before)
  })
})
