import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import ClientEditBulk from './ClientEditBulk.vue'
import ClientAddBulk from './ClientAddBulk.vue'
import ClientImportNodes from './ClientImportNodes.vue'
import { installTransport, ok, fail, type TestTransport } from '@/clients/testTransport'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

let transport: TestTransport
let wrapper: ReturnType<typeof mount> | null = null

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  transport = installTransport((req) => {
    if (req.method === 'GET' && req.url === 'api/clients/options') {
      if (req.params.kind === 'inbound') return ok({ items: [{ value: 2, label: 'in-2' }, { value: 4, label: 'in-4' }], nextCursor: '' })
      return ok({ items: [], nextCursor: '' })
    }
    if (req.method === 'POST' && req.url === 'api/clients/selection') {
      return ok({ selectionId: 'snap-new', count: 50000, expiresAt: Math.floor(Date.now() / 1000) + 300 })
    }
    if (req.method === 'POST' && req.url === 'api/clients/batch') {
      return ok({ matched: 1, changed: 1, apply: { state: 'applied', version: 'v9' } })
    }
    return ok({})
  })
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  transport.restore()
})

const mountEdit = async (props: Record<string, unknown> = {}) => {
  const w = mount(ClientEditBulk, {
    props: { visible: false, selectedIds: [], filter: {}, snapshot: null, excludeIds: [], ...props },
    global: { plugins: [antd, i18n] },
  })
  await w.setProps({ visible: true })
  await flushPromises()
  await new Promise(resolve => setTimeout(resolve, 0))
  await flushPromises()
  return w
}

describe('ClientEditBulk batch writes', () => {
  it('patch sends explicit 0/false fields once for selected cross-page IDs', async () => {
    wrapper = await mountEdit({ selectedIds: [1, 2] })
    const vm = wrapper.vm as unknown as Record<string, any>
    vm.editData.enableMode = 'enable'
    vm.editData.maxConns = 0
    vm.editData.dynamicMode = 'disable'
    await vm.saveChanges()
    await flushPromises()
    const calls = transport.find('POST', 'api/clients/batch')
    expect(calls).toHaveLength(1)
    expect(calls[0].data).toEqual({
      target: { ids: [1, 2] },
      action: 'patch',
      params: { enable: true, maxConns: 0, dynamicDownEnabled: false },
    })
    expect(calls[0].headers['idempotency-key']).toBeTruthy()
    expect(vm.applyState).toBe('Applied')
    expect(vm.done).toBe(true)
  })

  it('combined renew + limits stays one atomic renew request with nested patch', async () => {
    wrapper = await mountEdit({ selectedIds: [1] })
    const vm = wrapper.vm as unknown as Record<string, any>
    vm.editData.addDays = 7
    vm.editData.addVolume = 2
    vm.editData.enableMode = 'disable'
    vm.editData.maxConns = 0
    vm.editData.ipLimit = 3
    await vm.saveChanges()
    await flushPromises()
    const calls = transport.find('POST', 'api/clients/batch')
    expect(calls).toHaveLength(1)
    expect(calls[0].data).toEqual({
      target: { ids: [1] },
      action: 'renew',
      params: {
        addDays: 7,
        addVolume: 2,
        patch: { enable: false, maxConns: 0, ipLimit: 3 },
      },
    })
  })

  it('frozen snapshot with excludes sends addInbounds/removeInbounds once for large target', async () => {
    wrapper = await mountEdit({
      selectedIds: [],
      snapshot: { selectionId: 'snap-1', count: 100000, expiresAt: Math.floor(Date.now() / 1000) + 300 },
      excludeIds: [9, 10],
    })
    const vm = wrapper.vm as unknown as Record<string, any>
    expect(vm.targetMode).toBe('snapshot')
    expect(vm.targetCount).toBe(99998)
    vm.actionMode = 'add_inbounds'
    vm.editData.inboundTags = [4, 2]
    await vm.saveChanges()
    await flushPromises()
    let calls = transport.find('POST', 'api/clients/batch')
    expect(calls).toHaveLength(1)
    expect(calls[0].data).toEqual({
      target: { selectionId: 'snap-1', excludeIds: [9, 10] },
      action: 'patch',
      params: { addInbounds: [4, 2] },
    })

    // Second modal for remove action (fresh guard/result state).
    wrapper.unmount()
    transport.reset()
    wrapper = await mountEdit({
      selectedIds: [],
      snapshot: { selectionId: 'snap-2', count: 1000, expiresAt: Math.floor(Date.now() / 1000) + 300 },
    })
    const vm2 = wrapper.vm as unknown as Record<string, any>
    vm2.actionMode = 'remove_inbounds'
    vm2.editData.inboundTags = [2]
    await vm2.saveChanges()
    await flushPromises()
    calls = transport.find('POST', 'api/clients/batch')
    expect(calls).toHaveLength(1)
    expect(calls[0].data).toEqual({
      target: { selectionId: 'snap-2', excludeIds: [] },
      action: 'patch',
      params: { removeInbounds: [2] },
    })
  })

  it('resetUsage and delete send params {} with no per-client requests', async () => {
    wrapper = await mountEdit({ selectedIds: [5] })
    const vm = wrapper.vm as unknown as Record<string, any>
    vm.actionMode = 'reset_usage'
    await vm.saveChanges()
    await flushPromises()
    expect(transport.find('POST', 'api/clients/batch')[0].data).toEqual({
      target: { ids: [5] }, action: 'resetUsage', params: {},
    })
    wrapper.unmount()
    transport.reset()
    wrapper = await mountEdit({ selectedIds: [5] })
    const vm2 = wrapper.vm as unknown as Record<string, any>
    vm2.actionMode = 'delete_bulk'
    await vm2.saveChanges()
    await flushPromises()
    expect(transport.find('POST', 'api/clients/batch')[0].data).toEqual({
      target: { ids: [5] }, action: 'delete', params: {},
    })
    expect(transport.requests.filter(r => r.url.startsWith('api/clients/5'))).toHaveLength(0)
  })

  it('keeps input and reuses the same Idempotency-Key when retrying a failed batch', async () => {
    let attempts = 0
    transport.setHandler((req) => {
      if (req.url === 'api/clients/batch') {
        attempts++
        if (attempts === 1) return fail('network down', { code: 'NETWORK' }, 503)
        return ok({ matched: 1, changed: 1, apply: { state: 'pending' } })
      }
      return ok({ items: [], nextCursor: '' })
    })
    wrapper = await mountEdit({ selectedIds: [7] })
    const vm = wrapper.vm as unknown as Record<string, any>
    vm.actionMode = 'delete_bulk'
    await vm.saveChanges()
    await flushPromises()
    expect(vm.errorMessage).toBe('network down')
    expect(vm.done).toBe(false)
    expect(vm.actionMode).toBe('delete_bulk')
    await vm.saveChanges()
    await flushPromises()
    const calls = transport.find('POST', 'api/clients/batch')
    expect(calls).toHaveLength(2)
    expect(calls[0].headers['idempotency-key']).toBe(calls[1].headers['idempotency-key'])
    expect(calls[0].data).toEqual(calls[1].data)
    expect(vm.applyState).toBe('Pending apply')
  })

  it('expired snapshot requires an explicit re-freeze before target count is usable', async () => {
    wrapper = await mountEdit({
      selectedIds: [],
      snapshot: { selectionId: 'old', count: 10, expiresAt: Math.floor(Date.now() / 1000) - 1 },
    })
    const vm = wrapper.vm as unknown as Record<string, any>
    expect(vm.targetMode).toBe('snapshot')
    expect(vm.targetCount).toBe(0)
    await vm.saveChanges()
    expect(transport.find('POST', 'api/clients/batch')).toHaveLength(0)
    await vm.freezeTargetSnapshot()
    await flushPromises()
    expect(transport.find('POST', 'api/clients/selection')).toHaveLength(1)
    expect(vm.targetCount).toBe(50000)
  })
})

describe('ClientAddBulk batch create', () => {
  it('creates through clients/batch action create with sanitized items and reuses key on retry', async () => {
    let attempts = 0
    transport.setHandler((req) => {
      if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
      if (req.url === 'api/clients/batch') {
        attempts++
        if (attempts === 1) return fail('temporary', { code: 'NETWORK' }, 503)
        return ok({ matched: 2, changed: 2, apply: { state: 'applied' } })
      }
      return ok({})
    })
    wrapper = mount(ClientAddBulk, {
      props: { visible: false },
      global: { plugins: [antd, i18n] },
    })
    await wrapper.setProps({ visible: true })
    await flushPromises()
    const vm = wrapper.vm as unknown as Record<string, any>
    vm.count = 2
    await vm.saveChanges()
    await flushPromises()
    expect(vm.errorMessage).toBe('temporary')
    expect(vm.done).toBe(false)
    await vm.saveChanges()
    await flushPromises()
    const calls = transport.find('POST', 'api/clients/batch')
    expect(calls).toHaveLength(2)
    expect(calls[0].headers['idempotency-key']).toBe(calls[1].headers['idempotency-key'])
    const body = calls[0].data as { action: string, target?: unknown, params: { items: Record<string, unknown>[] } }
    expect(body.action).toBe('create')
    expect('target' in body).toBe(false)
    expect(body.params.items).toHaveLength(2)
    for (const item of body.params.items) {
      expect(item.id).toBeUndefined()
      expect(item.up).toBeUndefined()
      expect(item.down).toBeUndefined()
      expect(item.totalUp).toBeUndefined()
      expect(item.totalDown).toBeUndefined()
      expect(item.createdAt).toBeUndefined()
      expect(item.onlineAt).toBeUndefined()
      expect(item.runtime).toBeUndefined()
      expect(item.config).toBeDefined()
      expect(item.uuid).toBeTruthy()
    }
    expect(vm.applyState).toBe('Applied')
    expect(vm.done).toBe(true)
  })
})

describe('ClientImportNodes refresh contract', () => {
  it('emits refresh after import instead of calling full api/load', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/options') return ok({ items: [{ value: 1, label: 'in-1' }], nextCursor: '' })
      if (req.url === 'api/importClientNodes') {
        return ok({
          batchId: 'b1', batchStatus: 'applied', prefix: 'US', group: 'US-1-1', count: 1,
          startId: 1, endId: 1, idWidth: 3, inboundIds: [1], inboundTags: ['in-1'],
          items: [{ clientId: 9, clientName: 'US-1-1', line: 1, outboundTag: '', protocol: 'socks5', address: '192.0.2.1:1080' }],
          errors: [], core: { status: 'applied' }, dryRun: false, valid: true,
        })
      }
      return ok({})
    })
    wrapper = mount(ClientImportNodes, {
      props: { visible: false },
      global: { plugins: [antd, i18n] },
    })
    await wrapper.setProps({ visible: true })
    await flushPromises()
    const vm = wrapper.vm as unknown as Record<string, any>
    vm.form.inboundIds = [1]
    vm.form.nodesText = '192.0.2.1:1080:u:p'
    await flushPromises()
    await vm.submit()
    await flushPromises()
    expect(transport.find('POST', 'api/importClientNodes')).toHaveLength(1)
    expect(wrapper.emitted('refresh')).toBeTruthy()
    expect(transport.requests.some(r => r.url === 'api/load')).toBe(false)
  })
})


describe('ClientAddBulk inbound order and select-all', () => {
  it('keeps selection order and select-all pages without filter, failure keeps old selection', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/options') {
        if (req.params.kind === 'inbound' && req.params.ids === undefined && req.params.q === undefined) {
          if (req.params.cursor === 'c2') return ok({ items: [{ value: 7, label: 'in-7' }], nextCursor: '' })
          return ok({ items: [{ value: 12, label: 'in-12' }, { value: 10, label: 'in-10' }, { value: 11, label: 'in-11' }], nextCursor: 'c2' })
        }
        return ok({ items: [], nextCursor: '' })
      }
      return ok({})
    })
    wrapper = mount(ClientAddBulk, { props: { visible: false }, global: { plugins: [antd, i18n] } })
    await wrapper.setProps({ visible: true })
    await flushPromises()
    const vm = wrapper.vm as unknown as Record<string, any>
    vm.bulkData = { ...vm.bulkData, clientInbounds: [12, 10, 11] }
    vm.clientInbounds = [12, 11]
    expect(vm.bulkData.clientInbounds).toEqual([12, 11])
    vm.clientInbounds = [12, 11, 5]
    expect(vm.bulkData.clientInbounds).toEqual([12, 11, 5])
    transport.reset()
    vm.bulkData = { ...vm.bulkData, clientInbounds: [12, 10, 11] }
    await vm.setAllInbounds()
    expect(vm.bulkData.clientInbounds).toEqual([7, 10, 11, 12])
    const allCalls = transport.requests.filter(r => r.url === 'api/clients/options'
      && r.params.kind === 'inbound' && r.params.ids === undefined && r.params.q === undefined)
    expect(allCalls.map(r => r.params.cursor ?? '')).toEqual(['', 'c2'])

    const before = [...vm.bulkData.clientInbounds]
    let count = 0
    transport.setHandler((req) => {
      if (req.url === 'api/clients/options') {
        if (req.params.kind === 'inbound' && req.params.ids === undefined && req.params.q === undefined) {
          count++
          if (count === 1) return ok({ items: [{ value: 5, label: 'in-5' }], nextCursor: 'c2' })
          return { status: 503, data: { success: false, msg: 'page2 failed', obj: { code: 'UPSTREAM' } } }
        }
        return ok({ items: [], nextCursor: '' })
      }
      return ok({})
    })
    await vm.setAllInbounds()
    expect(vm.bulkData.clientInbounds).toEqual(before)
  })
})
