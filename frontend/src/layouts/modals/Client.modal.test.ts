import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import ClientModal from './Client.vue'
import QrCode from './QrCode.vue'
import { installTransport, ok, fail, type TestTransport } from '@/clients/testTransport'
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


const selectControls = (w: ReturnType<typeof mount>) => {
  const all = w.findAllComponents({ name: 'ASelect' })
  return {
    inbound: all.find(control => control.props('mode') === 'multiple')!,
    outbound: all.find(control => control.props('placeholder') === i18n.global.t('client.outboundPlaceholder'))!,
  }
}

const optionPage = (prefix: string, start: number, count: number, nextCursor = '') => ({
  items: Array.from({ length: count }, (_, index) => ({
    value: start + index,
    label: `${prefix}-${start + index}`,
  })),
  nextCursor,
})

const waitSearch = async () => {
  await new Promise(resolve => setTimeout(resolve, 300))
  await flushPromises()
}

describe('Client remote dropdowns load on open', () => {
  it('loads each unfiltered first page once on first open without changing a new client selection', async () => {
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/clients/options') {
        if (req.params.kind === 'inbound') return ok(optionPage('in', 1, 50, 'in-next'))
        if (req.params.kind === 'outbound') return ok(optionPage('out', 101, 50))
        return ok({ items: [], nextCursor: '' })
      }
      return ok({})
    })
    wrapper = await mountClient(0)
    const vm = wrapper.vm as unknown as { client: Client }
    const controls = selectControls(wrapper)
    const calls = (kind: string) => transport.requests.filter(
      req => req.url === 'api/clients/options' && req.params.kind === kind,
    )
    expect(calls('inbound')).toHaveLength(0)
    expect(calls('outbound')).toHaveLength(0)

    controls.inbound.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(calls('inbound')).toHaveLength(1)
    expect(calls('inbound')[0].params).toMatchObject({ kind: 'inbound', limit: 50 })
    expect(calls('inbound')[0].params.q).toBeUndefined()
    expect(calls('inbound')[0].params.ids).toBeUndefined()
    expect(calls('inbound')[0].params.cursor).toBeUndefined()
    expect(controls.inbound.props('options')).toHaveLength(50)
    expect(calls('outbound')).toHaveLength(0)
    expect(vm.client.inbounds).toEqual([])

    controls.inbound.vm.$emit('dropdownVisibleChange', false)
    controls.inbound.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(calls('inbound')).toHaveLength(1)

    controls.outbound.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(calls('outbound')).toHaveLength(1)
    expect(calls('outbound')[0].params).toMatchObject({ kind: 'outbound', limit: 50 })
    expect(calls('outbound')[0].params.q).toBeUndefined()
    expect(calls('outbound')[0].params.ids).toBeUndefined()
    expect(calls('outbound')[0].params.cursor).toBeUndefined()
    expect(vm.client.inbounds).toEqual([])
    expect(vm.client.outboundId ?? null).toBeNull()
  })

  it('lets an edit browse the first page while keeping off-page selected values and labels', async () => {
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/clients/1') {
        return ok({ ...detail(), inbounds: [1, 120], outboundId: 120 })
      }
      if (req.method === 'GET' && req.url === 'api/clients/options') {
        const kind = String(req.params.kind)
        const prefix = kind === 'inbound' ? 'in' : 'out'
        if (req.params.ids) {
          const ids = String(req.params.ids).split(',').map(Number)
          return ok({
            items: ids.map(id => ({ value: id, label: `${prefix}-${id}` })),
            nextCursor: '',
          })
        }
        if (kind === 'inbound') return ok(optionPage('in', 1, 50, 'in-next'))
        if (kind === 'outbound') return ok(optionPage('out', 1, 50))
        return ok({ items: [], nextCursor: '' })
      }
      return ok({})
    })
    wrapper = await mountClient(1)
    const vm = wrapper.vm as unknown as { client: Client }
    const controls = selectControls(wrapper)

    controls.inbound.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    const inboundPage = transport.requests.filter(req => req.url === 'api/clients/options'
      && req.params.kind === 'inbound' && req.params.ids === undefined)
    expect(inboundPage).toHaveLength(1)
    expect(inboundPage[0].params.q).toBeUndefined()
    expect(inboundPage[0].params.cursor).toBeUndefined()
    const inboundOptions = controls.inbound.props('options') as { title: string, value: number }[]
    expect(inboundOptions.map(option => option.value)).toHaveLength(51)
    expect(inboundOptions).toContainEqual({ title: 'in-120', value: 120 })
    expect(vm.client.inbounds).toEqual([1, 120])

    controls.outbound.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    const outboundPage = transport.requests.filter(req => req.url === 'api/clients/options'
      && req.params.kind === 'outbound' && req.params.ids === undefined)
    expect(outboundPage).toHaveLength(1)
    expect(outboundPage[0].params.q).toBeUndefined()
    expect(outboundPage[0].params.cursor).toBeUndefined()
    const outboundOptions = controls.outbound.props('options') as { title: string, value: number }[]
    expect(outboundOptions.map(option => option.value)).toHaveLength(51)
    expect(outboundOptions).toContainEqual({ title: 'out-120', value: 120 })
    expect(vm.client.outboundId).toBe(120)
  })

  it('keeps search, clear search and cursor paging without auto-selecting a result', async () => {
    const all = optionPage('in', 1, 120).items
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/clients/options' && req.params.kind === 'inbound') {
        const q = String(req.params.q ?? '')
        if (q) {
          return ok({
            items: all.filter(item => item.label.includes(q)),
            nextCursor: '',
          })
        }
        if (req.params.cursor === 'page-2') return ok({ items: all.slice(50, 100), nextCursor: 'page-3' })
        if (req.params.cursor === 'page-3') return ok({ items: all.slice(100), nextCursor: '' })
        return ok({ items: all.slice(0, 50), nextCursor: 'page-2' })
      }
      if (req.method === 'GET' && req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
      return ok({})
    })
    wrapper = await mountClient(0)
    const vm = wrapper.vm as unknown as { client: Client }
    const control = selectControls(wrapper).inbound
    const inboundCalls = () => transport.requests.filter(
      req => req.url === 'api/clients/options' && req.params.kind === 'inbound',
    )
    const values = () => (control.props('options') as { value: number }[]).map(option => option.value)

    control.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(values()).toHaveLength(50)
    expect(inboundCalls()[0].params).toMatchObject({ limit: 50 })

    control.vm.$emit('popupScroll', { target: { scrollTop: 100, clientHeight: 100, scrollHeight: 200 } })
    await flushPromises()
    expect(values()).toHaveLength(100)
    expect(inboundCalls().at(-1)?.params.cursor).toBe('page-2')
    expect(inboundCalls().at(-1)?.params.q).toBeUndefined()

    control.vm.$emit('popupScroll', { target: { scrollTop: 100, clientHeight: 100, scrollHeight: 200 } })
    await flushPromises()
    expect(values()).toHaveLength(120)
    expect(inboundCalls().at(-1)?.params.cursor).toBe('page-3')
    const loadedCount = inboundCalls().length
    control.vm.$emit('popupScroll', { target: { scrollTop: 100, clientHeight: 100, scrollHeight: 200 } })
    await flushPromises()
    expect(inboundCalls()).toHaveLength(loadedCount)

    control.vm.$emit('search', 'in-11')
    await waitSearch()
    expect(inboundCalls().at(-1)?.params.q).toBe('in-11')
    expect(inboundCalls().at(-1)?.params.cursor).toBeUndefined()
    expect(values()).toEqual([11, 110, 111, 112, 113, 114, 115, 116, 117, 118, 119])
    expect(vm.client.inbounds).toEqual([])

    control.vm.$emit('search', '')
    await waitSearch()
    expect(inboundCalls().at(-1)?.params.q).toBeUndefined()
    expect(inboundCalls().at(-1)?.params.cursor).toBeUndefined()
    expect(values()).toHaveLength(50)
    expect(values()[0]).toBe(1)
    expect(vm.client.inbounds).toEqual([])
  })

  it('distinguishes an empty successful page from a failed load and retries on reopen', async () => {
    let outboundFails = true
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/clients/options') {
        if (req.params.kind === 'inbound') return ok({ items: [], nextCursor: '' })
        if (req.params.kind === 'outbound') {
          if (outboundFails) return fail('outbound load failed', { code: 'UPSTREAM' }, 503)
          return ok({ items: [], nextCursor: '' })
        }
        return ok({ items: [], nextCursor: '' })
      }
      return ok({})
    })
    wrapper = await mountClient(0)
    const controls = selectControls(wrapper)
    const emptyText = i18n.global.t('noData')

    controls.inbound.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(controls.inbound.props('notFoundContent')).toBe(emptyText)

    controls.outbound.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(controls.outbound.props('notFoundContent')).not.toBe(emptyText)
    expect(String(controls.outbound.props('notFoundContent'))).toContain('outbound load failed')

    outboundFails = false
    controls.outbound.vm.$emit('dropdownVisibleChange', false)
    controls.outbound.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(controls.outbound.props('notFoundContent')).toBe(emptyText)
    const outboundCalls = transport.requests.filter(
      req => req.url === 'api/clients/options' && req.params.kind === 'outbound',
    )
    expect(outboundCalls).toHaveLength(2)
  })

  it('discards a stale search response and restores the unfiltered first page on reopen', async () => {
    let resolveOld: ((reply: ReturnType<typeof ok>) => void) | null = null
    let deferOld = true
    let unfiltered = 0
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/clients/options' && req.params.kind === 'inbound') {
        if (req.params.q === 'old') {
          if (deferOld) {
            return new Promise(resolve => { resolveOld = resolve as (reply: ReturnType<typeof ok>) => void })
          }
          return ok({ items: [{ value: 99, label: 'in-99' }], nextCursor: '' })
        }
        if (req.params.q === 'new') {
          return ok({ items: [{ value: 3, label: 'in-3' }], nextCursor: '' })
        }
        unfiltered++
        return ok({ items: [{ value: 1, label: 'in-1' }, { value: 2, label: 'in-2' }], nextCursor: '' })
      }
      if (req.method === 'GET' && req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
      return ok({})
    })
    wrapper = await mountClient(0)
    const control = selectControls(wrapper).inbound
    const values = () => (control.props('options') as { value: number }[]).map(option => option.value)

    control.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(values()).toEqual([1, 2])
    expect(unfiltered).toBe(1)

    control.vm.$emit('search', 'old')
    await waitSearch()
    expect(resolveOld).not.toBeNull()
    control.vm.$emit('search', 'new')
    await waitSearch()
    expect(values()).toEqual([3])
    resolveOld!(ok({ items: [{ value: 99, label: 'in-99' }], nextCursor: '' }))
    await flushPromises()
    expect(values()).toEqual([3])

    deferOld = false
    control.vm.$emit('search', 'old')
    await waitSearch()
    expect(values()).toEqual([99])
    control.vm.$emit('dropdownVisibleChange', false)
    control.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(unfiltered).toBe(2)
    expect(values()).toEqual([1, 2])
    expect(transport.requests.filter(req => req.url === 'api/clients/options'
      && req.params.kind === 'inbound').at(-1)?.params.q).toBeUndefined()
  })

  it('clears dropdown data when the modal is reopened for another client', async () => {
    let phase = 1
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/clients/1') {
        return ok({ ...detail(), inbounds: [1], outboundId: 5 })
      }
      if (req.method === 'GET' && req.url === 'api/clients/2') {
        return ok({ ...detail(), id: 2, inbounds: [7], outboundId: 8 })
      }
      if (req.method === 'GET' && req.url === 'api/clients/options') {
        const kind = String(req.params.kind)
        const prefix = kind === 'inbound' ? 'in' : 'out'
        if (req.params.ids) {
          const ids = String(req.params.ids).split(',').map(Number)
          return ok({ items: ids.map(id => ({ value: id, label: `${prefix}-${id}` })), nextCursor: '' })
        }
        if (kind === 'inbound') {
          return ok({
            items: phase === 1
              ? [{ value: 1, label: 'in-1' }, { value: 7, label: 'in-7' }, { value: 9, label: 'in-9' }]
              : [{ value: 7, label: 'in-7' }, { value: 9, label: 'in-9' }],
            nextCursor: '',
          })
        }
        if (kind === 'outbound') {
          return ok({
            items: phase === 1
              ? [{ value: 5, label: 'out-5' }, { value: 8, label: 'out-8' }, { value: 9, label: 'out-9' }]
              : [{ value: 8, label: 'out-8' }, { value: 9, label: 'out-9' }],
            nextCursor: '',
          })
        }
        return ok({ items: [], nextCursor: '' })
      }
      return ok({})
    })
    wrapper = await mountClient(1)
    let controls = selectControls(wrapper)
    controls.inbound.vm.$emit('dropdownVisibleChange', true)
    controls.outbound.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect((controls.inbound.props('options') as { value: number }[]).map(option => option.value)).toEqual([1, 7, 9])
    expect((controls.outbound.props('options') as { value: number }[]).map(option => option.value)).toEqual([5, 8, 9])

    phase = 2
    await wrapper.setProps({ visible: false })
    await wrapper.setProps({ visible: true, id: 2 })
    await flushPromises()
    await new Promise(resolve => setTimeout(resolve, 0))
    await flushPromises()
    controls = selectControls(wrapper)
    expect((controls.inbound.props('options') as { value: number }[]).map(option => option.value)).toEqual([7])
    expect((controls.outbound.props('options') as { value: number }[]).map(option => option.value)).toEqual([8])

    controls.inbound.vm.$emit('dropdownVisibleChange', true)
    controls.outbound.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect((controls.inbound.props('options') as { value: number, title: string }[]).map(option => option.title)).toEqual([
      'in-7', 'in-9',
    ])
    expect((controls.outbound.props('options') as { value: number, title: string }[]).map(option => option.title)).toEqual([
      'out-8', 'out-9',
    ])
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
