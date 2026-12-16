import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { nextTick } from 'vue'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import ClientEditBulk from './ClientEditBulk.vue'
import { installTransport, ok, fail, type TestTransport, type TransportReply } from '@/clients/testTransport'
import { push } from 'notivue'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

let transport: TestTransport
let wrapper: ReturnType<typeof mount> | null = null

const settle = async () => {
  await flushPromises()
  await new Promise(resolve => setTimeout(resolve, 0))
  await flushPromises()
  await nextTick()
}

beforeEach(() => {
  vi.useRealTimers()
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  vi.mocked(push.error).mockClear()
  vi.mocked(push.success).mockClear()
  transport = installTransport((req) => {
    if (req.method === 'GET' && req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
    if (req.method === 'POST' && req.url === 'api/clients/selection') {
      return ok({ selectionId: 'snap-new', count: 3, expiresAt: Math.floor(Date.now() / 1000) + 300 })
    }
    if (req.method === 'POST' && req.url === 'api/clients/batch') {
      const data = req.data as { params?: { dryRun?: boolean } }
      if (data?.params?.dryRun) return ok({ matched: 2, changed: 2, dryRun: true })
      return ok({ matched: 2, changed: 2, apply: { state: 'applied', version: 'v1' } })
    }
    return ok({})
  })
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
  transport.restore()
})

const mountEdit = async (props: Record<string, unknown> = {}) => {
  const w = mount(ClientEditBulk, {
    props: { visible: false, selectedIds: [], filter: {}, snapshot: null, excludeIds: [], ...props },
    global: { plugins: [antd, i18n], stubs: { teleport: true } },
    attachTo: document.body,
  })
  await w.setProps({ visible: true })
  await settle()
  return w
}

const enterRebind = async (w: ReturnType<typeof mount>, text: string) => {
  // eslint-disable-next-line @typescript-eslint/no-explicit-any
  const vm = w.vm as unknown as Record<string, any>
  vm.actionMode = 'rebind_outbounds'
  vm.onActionChange()
  vm.onRebindTextInput(text)
  await nextTick()
  await settle()
  return vm
}

const primaryButton = (w: ReturnType<typeof mount>) => {
  const button = w.findAll('button').find(item =>
    ['Precheck rebind', 'Confirm rebind', 'Retry confirm'].some(label => item.text().includes(label)))
  expect(button).toBeTruthy()
  return button!
}

describe('ClientEditBulk outbound rebind precheck and confirm', () => {
  it('prechecks via rebindOutbounds dryRun then confirms same target/pairs with a new independent key', async () => {
    wrapper = await mountEdit({ selectedIds: [1, 2] })
    const vm = await enterRebind(wrapper, '1 5 8\n2 null 9')
    expect(wrapper.text()).toContain('Client ID')
    expect(wrapper.text()).toContain('Positive integer, e.g. 101')
    expect(wrapper.text()).toContain('null when unbound')
    expect(wrapper.text()).toContain('One mapping per line')
    expect(primaryButton(wrapper).text()).toContain('Precheck rebind')

    await primaryButton(wrapper).trigger('click')
    await settle()
    let calls = transport.find('POST', 'api/clients/batch')
    expect(calls).toHaveLength(1)
    expect(calls[0].data).toEqual({
      target: { ids: [1, 2] },
      action: 'rebindOutbounds',
      params: {
        dryRun: true,
        pairs: [
          { clientId: 1, expectedOutboundId: 5, outboundId: 8 },
          { clientId: 2, expectedOutboundId: null, outboundId: 9 },
        ],
      },
    })
    const precheckKey = calls[0].headers['idempotency-key']
    expect(precheckKey).toBeTruthy()
    expect(vm.done).toBe(false)
    expect(vm.applyState).toBe('')
    expect(vm.rebindPrecheck).toEqual({ matched: 2, changed: 2, dryRun: true })
    expect(wrapper.text()).toContain('Precheck result')
    expect(wrapper.text()).toContain('2 matched, 2 binding(s) will change.')
    expect(wrapper.text()).toContain('active connections')
    expect(primaryButton(wrapper).text()).toContain('Confirm rebind')
    expect(transport.requests.some(r => r.url === 'api/clients/page')).toBe(false)
    expect(transport.requests.some(r => r.url === 'api/clients/options' && r.params.kind === 'outbound')).toBe(false)

    await primaryButton(wrapper).trigger('click')
    await settle()
    calls = transport.find('POST', 'api/clients/batch')
    expect(calls).toHaveLength(2)
    expect(calls[1].data).toEqual({
      target: { ids: [1, 2] },
      action: 'rebindOutbounds',
      params: {
        dryRun: false,
        pairs: [
          { clientId: 1, expectedOutboundId: 5, outboundId: 8 },
          { clientId: 2, expectedOutboundId: null, outboundId: 9 },
        ],
      },
    })
    expect(calls[1].headers['idempotency-key']).toBeTruthy()
    expect(calls[1].headers['idempotency-key']).not.toBe(precheckKey)
    expect(vm.done).toBe(true)
    expect(vm.rebindApplyState).toBe('Applied')
    expect(wrapper.emitted('done')).toHaveLength(1)
    expect(vi.mocked(push.success)).toHaveBeenCalled()
  })

  it('rejects invalid mapping and target mismatches before any request', async () => {
    wrapper = await mountEdit({ selectedIds: [1, 2] })
    const vm = await enterRebind(wrapper, '1 5')
    expect(wrapper.text()).toContain('Line 1: expected exactly 3 columns')
    expect(primaryButton(wrapper).attributes('disabled')).toBeDefined()
    await vm.precheckRebind()
    await settle()
    expect(transport.find('POST', 'api/clients/batch')).toHaveLength(0)

    vm.onRebindTextInput('1 5 8\n3 null 9')
    await nextTick()
    await settle()
    expect(wrapper.text()).toContain('must match the selected client IDs exactly')
    expect(primaryButton(wrapper).attributes('disabled')).toBeDefined()
    await vm.precheckRebind()
    await settle()
    expect(transport.find('POST', 'api/clients/batch')).toHaveLength(0)

    vm.onRebindTextInput('1 5 8\n2 5 8')
    await nextTick()
    await settle()
    expect(wrapper.text()).toContain('target outbound ID 8 is assigned to more than one client')
    await vm.precheckRebind()
    await settle()
    expect(transport.find('POST', 'api/clients/batch')).toHaveLength(0)
  })

  it('invalidates precheck on text or target edits and uses fresh keys', async () => {
    wrapper = await mountEdit({ selectedIds: [1, 2] })
    const vm = await enterRebind(wrapper, '1 5 8\n2 null 9')
    await vm.precheckRebind()
    await settle()
    expect(vm.rebindPrecheck).not.toBeNull()
    const firstPrecheckKey = transport.find('POST', 'api/clients/batch')[0].headers['idempotency-key']

    vm.onRebindTextInput('1 5 10\n2 null 9')
    await nextTick()
    await settle()
    expect(vm.rebindPrecheck).toBeNull()
    expect(vm.rebindApplyState).toBe('')
    expect(primaryButton(wrapper).text()).toContain('Precheck rebind')
    await vm.precheckRebind()
    await settle()
    const secondPrecheck = transport.find('POST', 'api/clients/batch')[1]
    expect(secondPrecheck.headers['idempotency-key']).not.toBe(firstPrecheckKey)
    expect(secondPrecheck.data).toMatchObject({ params: { dryRun: true, pairs: [{ outboundId: 10 }, { outboundId: 9 }] } })
    expect(vm.rebindPrecheck).not.toBeNull()

    // Target switch/change clears precheck as well.
    vm.targetMode = 'ids'
    vm.onTargetIdsChange([1, 2, 3])
    await nextTick()
    await settle()
    expect(vm.rebindPrecheck).toBeNull()
    expect(vm.rebindTargetMessage).toContain('must match the selected client IDs exactly')
    expect(transport.find('POST', 'api/clients/batch')).toHaveLength(2)
  })

  it('supports frozen snapshot with excludes and invalidates when excludes change', async () => {
    wrapper = await mountEdit({
      selectedIds: [],
      snapshot: { selectionId: 'snap-1', count: 3, expiresAt: Math.floor(Date.now() / 1000) + 300 },
      excludeIds: [9],
    })
    const vm = await enterRebind(wrapper, '10 1 8\n11 null 9')
    await vm.precheckRebind()
    await settle()
    let calls = transport.find('POST', 'api/clients/batch')
    expect(calls).toHaveLength(1)
    expect(calls[0].data).toEqual({
      target: { selectionId: 'snap-1', excludeIds: [9] },
      action: 'rebindOutbounds',
      params: {
        dryRun: true,
        pairs: [
          { clientId: 10, expectedOutboundId: 1, outboundId: 8 },
          { clientId: 11, expectedOutboundId: null, outboundId: 9 },
        ],
      },
    })
    await vm.confirmRebind()
    await settle()
    calls = transport.find('POST', 'api/clients/batch')
    expect(calls).toHaveLength(2)
    expect(calls[1].data).toMatchObject({
      target: { selectionId: 'snap-1', excludeIds: [9] },
      action: 'rebindOutbounds',
      params: { dryRun: false },
    })
    expect(calls[1].headers['idempotency-key']).not.toBe(calls[0].headers['idempotency-key'])

    // Fresh modal for exclude edit invalidation.
    wrapper.unmount()
    wrapper = await mountEdit({
      selectedIds: [],
      snapshot: { selectionId: 'snap-1', count: 3, expiresAt: Math.floor(Date.now() / 1000) + 300 },
      excludeIds: [9],
    })
    const vm2 = await enterRebind(wrapper, '10 1 8\n11 null 9')
    await vm2.precheckRebind()
    await settle()
    expect(vm2.rebindPrecheck).not.toBeNull()
    vm2.onExcludeChange([9, 12])
    await nextTick()
    await settle()
    expect(vm2.rebindPrecheck).toBeNull()
    expect(vm2.rebindTargetMessage).toContain('Mapping has 2 row(s), but the target has 1 client(s).')
  })

  it('shows server precheck failure without confirming and retries the same request with the same key', async () => {
    let attempts = 0
    transport.setHandler((req) => {
      if (req.url === 'api/clients/batch') {
        attempts++
        if (attempts === 1) return fail('stale binding conflict', { code: 'REBIND_CONFLICT' }, 409)
        return ok({ matched: 1, changed: 1, dryRun: true })
      }
      return ok({})
    })
    wrapper = await mountEdit({ selectedIds: [1] })
    const vm = await enterRebind(wrapper, '1 null 8')
    await vm.precheckRebind()
    await settle()
    expect(vm.rebindPrecheck).toBeNull()
    expect(vm.rebindError).toContain('stale binding conflict')
    expect(vm.done).toBe(false)
    expect(wrapper.text()).toContain('stale binding conflict')
    await vm.precheckRebind()
    await settle()
    const calls = transport.find('POST', 'api/clients/batch')
    expect(calls).toHaveLength(2)
    expect(calls[0].headers['idempotency-key']).toBe(calls[1].headers['idempotency-key'])
    expect(vm.rebindPrecheck).toEqual({ matched: 1, changed: 1, dryRun: true })
  })

  it('retries an uncertain precheck with the same key, but edits create a new key', async () => {
    let attempts = 0
    transport.setHandler((req) => {
      if (req.url === 'api/clients/batch') {
        attempts++
        if (attempts === 1) return fail('gateway timeout', { code: 'NETWORK' }, 503)
        return ok({ matched: 1, changed: 1, dryRun: true })
      }
      return ok({})
    })
    wrapper = await mountEdit({ selectedIds: [1] })
    const vm = await enterRebind(wrapper, '1 null 8')
    await vm.precheckRebind()
    await settle()
    expect(vm.rebindError).toContain('gateway timeout')
    expect(vm.rebindError).toContain('Outcome unknown')
    expect(vm.done).toBe(false)
    await vm.precheckRebind()
    await settle()
    let calls = transport.find('POST', 'api/clients/batch')
    expect(calls).toHaveLength(2)
    expect(calls[0].headers['idempotency-key']).toBe(calls[1].headers['idempotency-key'])

    // Editing after unknown invalidates and the next precheck gets a fresh key.
    wrapper.unmount()
    transport.reset()
    let attempts2 = 0
    transport.setHandler((req) => {
      if (req.url === 'api/clients/batch') {
        attempts2++
        if (attempts2 === 1) return fail('gateway timeout', { code: 'NETWORK' }, 503)
        return ok({ matched: 1, changed: 1, dryRun: true })
      }
      return ok({})
    })
    wrapper = await mountEdit({ selectedIds: [1] })
    const vm2 = await enterRebind(wrapper, '1 null 8')
    await vm2.precheckRebind()
    await settle()
    vm2.onRebindTextInput('1 null 9')
    await nextTick()
    await vm2.precheckRebind()
    await settle()
    calls = transport.find('POST', 'api/clients/batch')
    expect(calls).toHaveLength(2)
    expect(calls[1].headers['idempotency-key']).not.toBe(calls[0].headers['idempotency-key'])
    expect(calls[1].data).toMatchObject({ params: { pairs: [{ outboundId: 9 }] } })
  })

  it('replays only the original confirm request/key after an uncertain outcome and blocks double submit', async () => {
    let confirmCalls = 0
    transport.setHandler((req) => {
      if (req.url === 'api/clients/batch') {
        const data = req.data as { params: { dryRun: boolean } }
        if (data.params.dryRun) return ok({ matched: 2, changed: 2, dryRun: true })
        confirmCalls++
        if (confirmCalls === 1) return fail('gateway timeout', { code: 'NETWORK' }, 503)
        return ok({ matched: 2, changed: 2, apply: { state: 'applied', version: 'v2' } })
      }
      return ok({})
    })
    wrapper = await mountEdit({ selectedIds: [1, 2] })
    const vm = await enterRebind(wrapper, '1 5 8\n2 null 9')
    await vm.precheckRebind()
    await settle()
    const precheckKey = transport.find('POST', 'api/clients/batch')[0].headers['idempotency-key']

    await vm.onRebindPrimary()
    await settle()
    let calls = transport.find('POST', 'api/clients/batch')
    expect(calls).toHaveLength(2)
    expect(vm.rebindPendingConfirm).not.toBeNull()
    expect(vm.done).toBe(false)
    expect(vm.rebindError).toContain('Outcome unknown')
    expect(wrapper!.text()).toContain('Retry confirm')
    const firstConfirmKey = calls[1].headers['idempotency-key']
    expect(firstConfirmKey).not.toBe(precheckKey)
    expect(wrapper.emitted('done')).toBeUndefined()

    // Block double submit while the retry is in flight.
    let release: ((reply: TransportReply) => void) | null = null
    transport.setHandler((req) => {
      if (req.url === 'api/clients/batch') {
        return new Promise<TransportReply>(resolve => { release = resolve })
      }
      return ok({})
    })
    const p1 = vm.onRebindPrimary()
    const p2 = vm.onRebindPrimary()
    await settle()
    expect(transport.find('POST', 'api/clients/batch')).toHaveLength(3)
    expect(release).not.toBeNull()
    release!(ok({ matched: 2, changed: 2, apply: { state: 'applied', version: 'v2' } }))
    await Promise.all([p1, p2])
    await settle()
    calls = transport.find('POST', 'api/clients/batch')
    expect(calls[2].headers['idempotency-key']).toBe(firstConfirmKey)
    expect(calls[2].data).toEqual(calls[1].data)
    expect(vm.rebindApplyState).toBe('Applied')
    expect(vm.done).toBe(true)
    expect(wrapper.emitted('done')).toHaveLength(1)
  })

  it('invalidates uncertain confirm replay on edit and ignores a late applied response', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/batch') {
        const data = req.data as { params: { dryRun: boolean } }
        if (data.params.dryRun) return ok({ matched: 1, changed: 1, dryRun: true })
        return fail('network down', { code: 'NETWORK' }, 503)
      }
      return ok({})
    })
    wrapper = await mountEdit({ selectedIds: [1] })
    const vm = await enterRebind(wrapper, '1 null 8')
    await vm.precheckRebind()
    await settle()
    await vm.confirmRebind()
    await settle()
    expect(vm.rebindPendingConfirm).not.toBeNull()
    vm.onRebindTextInput('1 null 9')
    await nextTick()
    await settle()
    expect(vm.rebindPrecheck).toBeNull()
    expect(vm.rebindPendingConfirm).toBeNull()
    expect(vm.done).toBe(false)
    expect(vm.rebindApplyState).toBe('')
    expect(wrapper.emitted('done')).toBeUndefined()
  })

  it('ignores late precheck and confirm responses after editing', async () => {
    const pending: Array<{ params: Record<string, unknown>; resolve: (r: TransportReply) => void }> = []
    transport.setHandler((req) => {
      if (req.url === 'api/clients/batch') {
        return new Promise<TransportReply>(resolve => {
          pending.push({ params: { ...(req.data as { params: Record<string, unknown> }).params }, resolve })
        })
      }
      return ok({})
    })
    wrapper = await mountEdit({ selectedIds: [1, 2] })
    const vm = await enterRebind(wrapper, '1 5 8\n2 null 9')
    const first = vm.precheckRebind()
    await settle()
    expect(pending).toHaveLength(1)
    // Edit while the first precheck is still in flight.
    vm.onRebindTextInput('1 5 10\n2 null 9')
    await nextTick()
    await settle()
    const second = vm.precheckRebind()
    await settle()
    expect(pending).toHaveLength(2)
    pending[1].resolve(ok({ matched: 2, changed: 1, dryRun: true }))
    await second
    await settle()
    expect(vm.rebindPrecheck).toEqual({ matched: 2, changed: 1, dryRun: true })
    pending[0].resolve(ok({ matched: 2, changed: 2, dryRun: true }))
    await first
    await settle()
    expect(vm.rebindPrecheck).toEqual({ matched: 2, changed: 1, dryRun: true })

    // A late confirm applied response after an edit must not report success.
    transport.setHandler((req) => {
      if (req.url === 'api/clients/batch') {
        return new Promise<TransportReply>(resolve => {
          pending.push({ params: { ...(req.data as { params: Record<string, unknown> }).params }, resolve })
        })
      }
      return ok({})
    })
    pending.length = 0
    const confirm = vm.confirmRebind()
    await settle()
    expect(pending).toHaveLength(1)
    vm.onRebindTextInput('1 5 11\n2 null 9')
    await nextTick()
    await settle()
    pending[0].resolve(ok({ matched: 2, changed: 2, apply: { state: 'applied' } }))
    await confirm
    await settle()
    expect(vm.done).toBe(false)
    expect(vm.rebindApplyState).toBe('')
    expect(wrapper.emitted('done')).toBeUndefined()
  })

  it('does not report applied success for failed, pending or malformed confirm results', async () => {
    const runConfirm = async (reply: TransportReply) => {
      transport.setHandler((req) => {
        if (req.url === 'api/clients/batch') {
          const data = req.data as { params: { dryRun: boolean } }
          return data.params.dryRun ? ok({ matched: 1, changed: 1, dryRun: true }) : reply
        }
        return ok({})
      })
      wrapper = await mountEdit({ selectedIds: [1] })
      const vm = await enterRebind(wrapper, '1 null 8')
      await vm.precheckRebind()
      await settle()
      await vm.confirmRebind()
      await settle()
      return { vm, w: wrapper as ReturnType<typeof mount> }
    }

    vi.mocked(push.success).mockClear()
    let result = await runConfirm(ok({ matched: 1, changed: 1, apply: { state: 'failed', error: 'apply boom' } }))
    expect(result.vm.rebindApplyState).toBe('Apply failed')
    expect(result.vm.rebindError).toBe('apply boom')
    expect(result.vm.done).toBe(true)
    expect(vi.mocked(push.success)).not.toHaveBeenCalled()
    expect(result.w.emitted('done')).toHaveLength(1)
    result.w.unmount()
    wrapper = null

    vi.mocked(push.success).mockClear()
    result = await runConfirm(ok({ matched: 1, changed: 1, apply: { state: 'pending' } }))
    expect(result.vm.rebindApplyState).toBe('Pending apply')
    expect(result.vm.done).toBe(true)
    expect(vi.mocked(push.success)).toHaveBeenCalledWith(expect.objectContaining({ message: 'Saved; waiting to apply' }))
    result.w.unmount()
    wrapper = null

    vi.mocked(push.success).mockClear()
    result = await runConfirm(ok({ matched: 1, changed: 1 }))
    expect(result.vm.rebindApplyState).toBe('')
    expect(result.vm.done).toBe(false)
    expect(result.vm.rebindPendingConfirm).not.toBeNull()
    expect(result.vm.rebindError).toContain('invalid confirmation result')
    expect(vi.mocked(push.success)).not.toHaveBeenCalled()
    expect(result.w.emitted('done')).toBeUndefined()
  })

  it('preserves existing patch bulk writes when not in rebind mode', async () => {
    wrapper = await mountEdit({ selectedIds: [1, 2] })
    // eslint-disable-next-line @typescript-eslint/no-explicit-any
    const vm = wrapper.vm as unknown as Record<string, any>
    vm.editData.enableMode = 'enable'
    await vm.saveChanges()
    await settle()
    const calls = transport.find('POST', 'api/clients/batch')
    expect(calls).toHaveLength(1)
    expect(calls[0].data).toEqual({ target: { ids: [1, 2] }, action: 'patch', params: { enable: true } })
  })
})
