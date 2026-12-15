import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { mount, flushPromises } from '@vue/test-utils'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import { push } from 'notivue'
import ClientEditBulk from '@/layouts/modals/ClientEditBulk.vue'
import ClientAddBulk from '@/layouts/modals/ClientAddBulk.vue'
import ClientModal from '@/layouts/modals/Client.vue'
import type { Client } from '@/types/clients'
import { installTransport, ok, fail, type TestTransport } from './testTransport'
import { useClientPage } from './useClientPage'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

let transport: TestTransport
let wrapper: ReturnType<typeof mount> | null = null
const successMsg = () => (vi.mocked(push.success).mock.calls.at(-1)?.[0] as { message?: string } | undefined)?.message
const errorMsg = () => (vi.mocked(push.error).mock.calls.at(-1)?.[0] as { message?: string } | undefined)?.message

const row = (id: number) => ({
  id, enable: true, name: `c-${id}`, inbounds: [], volume: 0, expiry: 0,
  up: 0, down: 0, desc: '', group: '', remark: '', runtime: null,
})

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  vi.mocked(push.success).mockClear()
  vi.mocked(push.error).mockClear()
  transport = installTransport((req) => {
    if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
    if (req.url === 'api/clients/page') return ok({ items: [row(1)], total: 1, nextCursor: '', sampledAt: 1, counts: { expired: 0, expiring: 0, quota: 0 } })
    return ok({})
  })
})
afterEach(() => {
  wrapper?.unmount(); wrapper = null
  transport.restore()
})

const before = (seconds: number) => Math.floor(Date.now() / 1000) + seconds
const expired = () => Math.floor(Date.now() / 1000) - 10

describe('apply.failed and pending outcomes', () => {
  it('runBatch never reports success on apply.failed and uses an explicit pending message', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/batch') {
        return ok({ matched: 1, changed: 1, apply: { state: 'failed', error: 'core apply failed' } })
      }
      return ok({})
    })
    const page = useClientPage()
    page.setSelectedIds([1])
    await page.runBatch('delete', {})
    expect(push.success).not.toHaveBeenCalled()
    expect(errorMsg()).toBe('core apply failed')
    page.stop()

    vi.mocked(push.success).mockClear(); vi.mocked(push.error).mockClear()
    transport.setHandler((req) => {
      if (req.url === 'api/clients/batch') return ok({ matched: 1, changed: 1, apply: { state: 'pending' } })
      return ok({})
    })
    page.setSelectedIds([1])
    await page.runBatch('patch', { enable: false })
    expect(successMsg()).toBe(i18n.global.t('client.applyPendingSaved'))
    page.stop()
  })

  it('toggle and delete report apply.failed without ordinary success', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') return ok({ items: [row(1)], total: 1, nextCursor: '', sampledAt: 1, counts: { expired: 0, expiring: 0, quota: 0 } })
      if (req.method === 'PATCH') return ok({ id: 1, changes: { enable: false }, apply: { state: 'failed', error: 'apply down' } })
      if (req.method === 'DELETE') return ok({ id: 1, changes: {}, apply: { state: 'pending' } })
      return ok({})
    })
    const page = useClientPage()
    await page.loadPage()
    await page.toggleEnable(page.items.value[0], false)
    expect(push.success).not.toHaveBeenCalled()
    expect(errorMsg()).toBe('apply down')
    vi.mocked(push.success).mockClear()
    await page.deleteClient(1)
    expect(successMsg()).toBe(i18n.global.t('client.applyPendingSaved'))
    page.stop()
  })

  it('ClientEditBulk apply.failed shows failure, blocks repeat, and pending is explicit', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
      if (req.url === 'api/clients/batch') {
        return ok({ matched: 1, changed: 1, apply: { state: 'failed', error: 'runtime apply failed' } })
      }
      return ok({})
    })
    wrapper = mount(ClientEditBulk, {
      props: { visible: false, selectedIds: [1], filter: {}, snapshot: null, excludeIds: [] },
      global: { plugins: [antd, i18n] },
    })
    await wrapper.setProps({ visible: true })
    await flushPromises()
    const vm = wrapper.vm as unknown as Record<string, any>
    vm.actionMode = 'delete_bulk'
    await vm.saveChanges()
    await flushPromises()
    expect(push.success).not.toHaveBeenCalled()
    expect(vm.done).toBe(true)
    expect(vm.applyState).toBe('Apply failed')
    expect(vm.errorMessage).toBe('runtime apply failed')
    // Save is no longer offered; a second call is ignored.
    await vm.saveChanges()
    expect(transport.find('POST', 'api/clients/batch')).toHaveLength(1)
    wrapper.unmount(); wrapper = null
    transport.reset()
    vi.mocked(push.success).mockClear(); vi.mocked(push.error).mockClear()

    transport.setHandler((req) => {
      if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
      if (req.url === 'api/clients/batch') return ok({ matched: 1, changed: 1, apply: { state: 'pending' } })
      return ok({})
    })
    wrapper = mount(ClientEditBulk, {
      props: { visible: false, selectedIds: [1], filter: {}, snapshot: null, excludeIds: [] },
      global: { plugins: [antd, i18n] },
    })
    await wrapper.setProps({ visible: true })
    await flushPromises()
    const vm2 = wrapper.vm as unknown as Record<string, any>
    vm2.actionMode = 'delete_bulk'
    await vm2.saveChanges()
    await flushPromises()
    expect(vm2.applyState).toBe('Pending apply')
    expect(successMsg()).toBe(i18n.global.t('client.applyPendingSaved'))
  })

  it('ClientAddBulk apply.failed does not claim success and stays done', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
      if (req.url === 'api/clients/batch') return ok({ matched: 1, changed: 1, apply: { state: 'failed', error: 'create apply failed' } })
      return ok({})
    })
    wrapper = mount(ClientAddBulk, { props: { visible: false }, global: { plugins: [antd, i18n] } })
    await wrapper.setProps({ visible: true })
    await flushPromises()
    const vm = wrapper.vm as unknown as Record<string, any>
    await vm.saveChanges()
    await flushPromises()
    expect(push.success).not.toHaveBeenCalled()
    expect(vm.done).toBe(true)
    expect(vm.errorMessage).toBe('create apply failed')
    expect(transport.find('POST', 'api/clients/batch')).toHaveLength(1)
  })

  it('Client create/edit/resetUsage respect apply states and do not show ordinary success on failure', async () => {
    const detail: Client = {
      id: 1, enable: true, name: 'alice', group: '', inbounds: [], links: [], volume: 0, expiry: 0,
      up: 0, down: 0, desc: '', remark: '', uuid: 'u', config: { vmess: { name: 'alice', uuid: 'u' } },
      maxConns: 0, ipLimit: 0, upMbps: 0, downMbps: 0,
    }
    transport.setHandler((req) => {
      if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
      if (req.method === 'GET' && req.url === 'api/clients/1') return ok(detail)
      if (req.method === 'POST' && req.url === 'api/clients') {
        return ok({ id: 2, changes: {}, apply: { state: 'failed', error: 'create apply down' } })
      }
      if (req.method === 'PATCH' && req.url === 'api/clients/1') {
        return ok({ id: 1, changes: { remark: 'x' }, apply: { state: 'pending' } })
      }
      if (req.method === 'POST' && req.url === 'api/clients/1/actions') {
        return ok({ id: 1, changes: {}, apply: { state: 'failed', error: 'reset apply down' } })
      }
      return ok({})
    })
    wrapper = mount(ClientModal, { props: { visible: false, id: 0 }, global: { plugins: [antd, i18n], stubs: { DatePick: true } } })
    await wrapper.setProps({ visible: true, id: 0 })
    await flushPromises()
    const vm = wrapper.vm as unknown as Record<string, any>
    vm.client.name = 'created'
    await vm.saveChanges()
    await flushPromises()
    expect(push.success).not.toHaveBeenCalled()
    expect(errorMsg()).toBe('create apply down')
    expect(wrapper.emitted('saved')).toBeTruthy()
    expect(transport.find('POST', 'api/clients')).toHaveLength(1)
    wrapper.unmount(); wrapper = null
    vi.mocked(push.success).mockClear(); vi.mocked(push.error).mockClear()

    wrapper = mount(ClientModal, { props: { visible: false, id: 1 }, global: { plugins: [antd, i18n], stubs: { DatePick: true } } })
    await wrapper.setProps({ visible: true, id: 1 })
    await flushPromises()
    const vm2 = wrapper.vm as unknown as Record<string, any>
    vm2.client.remark = 'x'
    await vm2.saveChanges()
    await flushPromises()
    expect(successMsg()).toBe(i18n.global.t('client.applyPendingSaved'))
    await vm2.resetUsage()
    await flushPromises()
    expect(errorMsg()).toBe('reset apply down')
  })
})

describe('same-key replay after an unknown batch outcome despite snapshot expiry', () => {
  const snapshot = (expiresAt: number) => ok({
    selectionId: 'sel-replay', count: 4, expiresAt,
  })

  it('useClientPage allows only the identical payload+key replay after expiry, and blocks changed payload', async () => {
    let attempts = 0
    transport.setHandler((req) => {
      if (req.url === 'api/clients/selection') return snapshot(before(300))
      if (req.url === 'api/clients/batch') {
        attempts++
        if (attempts === 1) return { data: { success: false, msg: 'lost' }, networkError: true, message: 'socket closed' }
        return ok({ matched: 4, changed: 4, apply: { state: 'applied' } })
      }
      return ok({})
    })
    const page = useClientPage()
    await page.freezeFilterSnapshot()
    const first = await page.runBatch('patch', { enable: false })
    expect(first.ok).toBe(false)
    expect(page.snapshot.value).not.toBeNull()
    // Snapshot expires while the response is unknown/lost.
    page.snapshot.value!.expiresAt = expired()
    expect(page.targetInfo()).not.toBeNull()
    expect(page.targetInfo()?.count).toBe(4)
    const retry = await page.runBatch('patch', { enable: false })
    expect(retry.ok).toBe(true)
    const calls = transport.find('POST', 'api/clients/batch')
    expect(calls).toHaveLength(2)
    expect(calls[0].headers['idempotency-key']).toBe(calls[1].headers['idempotency-key'])
    expect(calls[0].data).toEqual(calls[1].data)
    page.stop()
  })

  it('useClientPage blocks changed params/excludes after expiry and clears on known selection failure', async () => {
    let attempts = 0
    transport.setHandler((req) => {
      if (req.url === 'api/clients/selection') return snapshot(before(300))
      if (req.url === 'api/clients/batch') {
        attempts++
        if (attempts === 1) return { data: { success: false, msg: 'lost' }, networkError: true }
        return ok({ matched: 4, changed: 4, apply: { state: 'applied' } })
      }
      return ok({})
    })
    const page = useClientPage()
    await page.freezeFilterSnapshot()
    await page.runBatch('patch', { enable: false })
    page.snapshot.value!.expiresAt = expired()
    // Different params must not reuse the old replay permission.
    const changed = await page.runBatch('patch', { enable: true })
    expect(changed.ok).toBe(false)
    expect(transport.find('POST', 'api/clients/batch')).toHaveLength(1)
    expect(page.snapshot.value).toBeNull()
    page.stop()

    // Known SELECTION_EXPIRED answer is not an unknown outcome; reselect required.
    vi.mocked(push.error).mockClear()
    transport.reset()
    transport.setHandler((req) => {
      if (req.url === 'api/clients/selection') return snapshot(before(300))
      if (req.url === 'api/clients/batch') return fail('selection expired', { code: 'SELECTION_EXPIRED' }, 409)
      return ok({})
    })
    const page2 = useClientPage()
    await page2.freezeFilterSnapshot()
    const knownFail = await page2.runBatch('delete', {})
    expect(knownFail.ok).toBe(false)
    expect(page2.snapshot.value).toBeNull()
    const again = await page2.runBatch('delete', {})
    expect(again.ok).toBe(false)
    expect(transport.find('POST', 'api/clients/batch')).toHaveLength(1)
    page2.stop()
  })

  it('ClientEditBulk retries the exact lost payload with the same key after props snapshot expiry', async () => {
    let attempts = 0
    const snap = { selectionId: 'sel-edit', count: 10, expiresAt: before(300) }
    transport.setHandler((req) => {
      if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
      if (req.url === 'api/clients/batch') {
        attempts++
        if (attempts === 1) return { data: { success: false, msg: 'lost' }, networkError: true }
        return ok({ matched: 10, changed: 10, apply: { state: 'applied' } })
      }
      return ok({})
    })
    wrapper = mount(ClientEditBulk, {
      props: { visible: false, selectedIds: [], filter: {}, snapshot: snap, excludeIds: [] },
      global: { plugins: [antd, i18n] },
    })
    await wrapper.setProps({ visible: true })
    await flushPromises()
    const vm = wrapper.vm as unknown as Record<string, any>
    vm.actionMode = 'delete_bulk'
    await vm.saveChanges()
    await flushPromises()
    expect(vm.done).toBe(false)
    expect(vm.snapshotError).toBe('')
    snap.expiresAt = expired()
    expect(vm.targetCount).toBe(10)
    await vm.saveChanges()
    await flushPromises()
    const calls = transport.find('POST', 'api/clients/batch')
    expect(calls).toHaveLength(2)
    expect(calls[0].headers['idempotency-key']).toBe(calls[1].headers['idempotency-key'])
    expect(calls[0].data).toEqual(calls[1].data)
    expect(vm.done).toBe(true)
    expect(transport.find('POST', 'api/clients/selection')).toHaveLength(0)
  })

  it('ClientEditBulk blocks changed payload after expiry and requires re-freeze', async () => {
    const snap = { selectionId: 'sel-edit-2', count: 10, expiresAt: before(300) }
    transport.setHandler((req) => {
      if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
      if (req.url === 'api/clients/batch') return { data: { success: false, msg: 'lost' }, networkError: true }
      if (req.url === 'api/clients/selection') return ok({ selectionId: 'sel-new', count: 10, expiresAt: before(300) })
      return ok({})
    })
    wrapper = mount(ClientEditBulk, {
      props: { visible: false, selectedIds: [], filter: {}, snapshot: snap, excludeIds: [] },
      global: { plugins: [antd, i18n] },
    })
    await wrapper.setProps({ visible: true })
    await flushPromises()
    const vm = wrapper.vm as unknown as Record<string, any>
    vm.actionMode = 'delete_bulk'
    await vm.saveChanges()
    await flushPromises()
    snap.expiresAt = expired()
    vm.actionMode = 'reset_usage'
    await vm.saveChanges()
    await flushPromises()
    expect(transport.find('POST', 'api/clients/batch')).toHaveLength(1)
    expect(vm.snapshotError).toBe(i18n.global.t('client.selectionExpired'))
    expect(vm.done).toBe(false)
    expect(vm.targetMode).toBe('snapshot')
  })
})
