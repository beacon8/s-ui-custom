import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import Data from '@/store/modules/data'
import { installTransport, ok, fail, type TestTransport, type TransportReply } from '@/clients/testTransport'
import OutboundBulk from '@/layouts/modals/OutboundBulk.vue'
import Outbound from '@/layouts/modals/Outbound.vue'

const { pushSuccess, pushError } = vi.hoisted(() => ({
  pushSuccess: vi.fn(),
  pushError: vi.fn(),
}))
vi.mock('notivue', () => ({ push: { error: pushError, success: pushSuccess } }))

let transport: TestTransport
let bulkWrapper: ReturnType<typeof mount> | null = null
let modalWrapper: ReturnType<typeof mount> | null = null

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  document.body.innerHTML = ''
  pushSuccess.mockClear()
  pushError.mockClear()
  transport = installTransport((req) => {
    if (req.url === 'api/subConvert') {
      return ok([
        { type: 'socks', tag: 'dup', server: '203.0.113.1', server_port: 1080 },
        { type: 'socks', tag: 'fresh', server: '203.0.113.2', server_port: 1080 },
      ])
    }
    if (req.method === 'POST' && req.url === 'api/outbounds/batch') {
      return ok({ batchId: 'batch-1', saved: true, count: 2, status: 'saved_pending_apply', applied: false, core: { status: 'skipped', applyVersion: 1 } })
    }
    if (req.url === 'api/save') return ok({ saved: true })
    return ok({})
  })
})

afterEach(() => {
  bulkWrapper?.unmount()
  bulkWrapper = null
  modalWrapper?.unmount()
  modalWrapper = null
  transport.restore()
})

const settle = async () => {
  await flushPromises()
  await new Promise(resolve => setTimeout(resolve, 0))
  await flushPromises()
}

const deferred = <T,>() => {
  let resolve!: (value: T) => void
  const promise = new Promise<T>((r) => { resolve = r })
  return { promise, resolve }
}

const mountBulk = () => {
  bulkWrapper = mount(OutboundBulk, {
    props: { visible: true },
    attachTo: document.body,
    global: { plugins: [antd, i18n] },
  })
  return bulkWrapper
}

const reopenBulk = async (wrapper: ReturnType<typeof mountBulk>) => {
  const vm = wrapper.vm as unknown as { closeModal: () => void }
  vm.closeModal()
  await wrapper.setProps({ visible: false })
  await wrapper.setProps({ visible: true })
}

describe('outbound bulk import and modal validation use the server', () => {
  it('preserves imported tags and URLTest references without a capped precheck or rename', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/subConvert') {
        return ok([
          { type: 'socks', tag: 'dup', server: '203.0.113.1', server_port: 1080 },
          { type: 'socks', tag: 'fresh', server: '203.0.113.2', server_port: 1080 },
        ])
      }
      if (req.method === 'POST' && req.url === 'api/outbounds/batch') {
        return ok({ batchId: 'batch-url', saved: true, count: 3, status: 'saved_pending_apply', applied: false, core: { status: 'skipped', applyVersion: 1 } })
      }
      return ok({})
    })
    bulkWrapper = mount(OutboundBulk, {
      props: { visible: true },
      attachTo: document.body,
      global: { plugins: [antd, i18n] },
    })
    const vm = bulkWrapper.vm as unknown as {
      link: string
      addUrlTest: boolean
      outbounds: Array<{ type: string, tag: string, outbounds?: string[] }>
      outChecks: number[]
      errorMessage: string
      linkCheck: () => Promise<void>
      saveChanges: () => Promise<void>
    }
    vm.link = 'https://example.test/sub'
    vm.addUrlTest = true
    await vm.linkCheck()
    expect(transport.find('POST', 'api/subConvert')).toHaveLength(1)
    expect(transport.find('POST', 'api/outbounds/options')).toHaveLength(0)
    expect(transport.requests.some(r => r.url === 'api/clients/options' || r.url === 'api/load' || r.url === 'api/save')).toBe(false)
    expect(vm.outbounds.slice(0, 2).map(o => o.tag)).toEqual(['dup', 'fresh'])
    expect(vm.outbounds[2].type).toBe('urltest')
    expect(vm.outbounds[2].outbounds).toEqual(['dup', 'fresh'])
    expect(vm.outbounds).toHaveLength(3)

    await vm.saveChanges()
    await settle()
    const calls = transport.find('POST', 'api/outbounds/batch')
    expect(calls).toHaveLength(1)
    expect(calls[0].headers['idempotency-key']).toBeTruthy()
    expect(calls[0].data).toMatchObject({
      outbounds: [
        { type: 'socks', tag: 'dup', server: '203.0.113.1', server_port: 1080 },
        { type: 'socks', tag: 'fresh', server: '203.0.113.2', server_port: 1080 },
        { type: 'urltest', tag: expect.any(String), outbounds: ['dup', 'fresh'] },
      ],
    })
    expect(vm.outChecks).toEqual([1, 1, 1])
    expect(vm.errorMessage).toBe('')
    expect(pushSuccess).toHaveBeenCalledTimes(1)
    expect(pushSuccess.mock.calls[0][0].message).toContain('waiting to apply')
    expect(transport.find('POST', 'api/save')).toHaveLength(0)
  })

  it.each([1, 100, 101, 1000])('sends %i outbounds in one batch request without per-row saves', async (count) => {
    transport.setHandler((req) => {
      if (req.method === 'POST' && req.url === 'api/outbounds/batch') {
        const body = req.data as { outbounds?: unknown[] }
        const n = Array.isArray(body?.outbounds) ? body.outbounds.length : 0
        return ok({ batchId: `batch-${n}`, saved: true, count: n, status: 'applied', applied: true, core: { status: 'applied', applyVersion: 1 } })
      }
      return ok({})
    })
    bulkWrapper = mount(OutboundBulk, {
      props: { visible: true },
      attachTo: document.body,
      global: { plugins: [antd, i18n] },
    })
    const vm = bulkWrapper.vm as unknown as {
      outbounds: Array<Record<string, unknown>>
      outChecks: number[]
      saveChanges: () => Promise<void>
    }
    vm.outbounds = Array.from({ length: count }, (_, i) => ({
      id: 0, type: 'socks', tag: `batch-${count}-${i}`, server: '203.0.113.1', server_port: 1080,
    }))
    vm.outChecks = vm.outbounds.map(() => 0)
    await vm.saveChanges()
    await settle()
    const calls = transport.find('POST', 'api/outbounds/batch')
    expect(calls).toHaveLength(1)
    expect((calls[0].data as { outbounds: unknown[] }).outbounds).toHaveLength(count)
    expect(vm.outChecks).toEqual(Array.from({ length: count }, () => 1))
    expect(transport.find('POST', 'api/save')).toHaveLength(0)
    expect(pushSuccess).toHaveBeenCalledTimes(1)
    bulkWrapper.unmount()
    bulkWrapper = null
  })

  it('marks only reported conflict rows failed from one batch request and reuses the key on retry', async () => {
    let attempts = 0
    transport.setHandler((req) => {
      if (req.method === 'POST' && req.url === 'api/outbounds/batch') {
        attempts++
        if (attempts === 1) {
          return fail('the batch was not created', {
            code: 'VALIDATION_FAILED',
            message: 'the batch was not created; every listed issue must be fixed first',
            issues: [{ index: 1, code: 'OUTBOUND_TAG_CONFLICT', message: 'outbound tag is already in use' }],
            issueCount: 1,
            issuesTruncated: false,
          }, 422)
        }
        return ok({ batchId: 'batch-2', saved: true, count: 2, status: 'applied', applied: true, core: { status: 'applied', applyVersion: 2 } })
      }
      return ok({})
    })
    Data().outbounds = []
    bulkWrapper = mount(OutboundBulk, {
      props: { visible: true },
      attachTo: document.body,
      global: { plugins: [antd, i18n] },
    })
    const vm = bulkWrapper.vm as unknown as {
      outbounds: Array<Record<string, unknown>>
      outChecks: number[]
      errorMessage: string
      saveChanges: () => Promise<void>
    }
    vm.outbounds = [
      { id: 0, type: 'socks', tag: 'dup' },
      { id: 0, type: 'socks', tag: 'fresh' },
    ]
    vm.outChecks = [0, 0]
    await vm.saveChanges()
    await settle()
    expect(transport.find('POST', 'api/outbounds/batch')).toHaveLength(1)
    expect(vm.outChecks).toEqual([0, 2])
    expect(vm.errorMessage).toContain('Item 2: outbound tag is already in use')
    expect(pushError).toHaveBeenCalledTimes(1)

    await vm.saveChanges()
    await settle()
    const calls = transport.find('POST', 'api/outbounds/batch')
    expect(calls).toHaveLength(2)
    expect(calls[0].headers['idempotency-key']).toBe(calls[1].headers['idempotency-key'])
    expect(vm.outChecks).toEqual([1, 1])
    expect(Data().outbounds).toEqual([])
  })

  it('blocks batches above 1000 before write without truncating and shows a limit message', async () => {
    bulkWrapper = mount(OutboundBulk, {
      props: { visible: true },
      attachTo: document.body,
      global: { plugins: [antd, i18n] },
    })
    const vm = bulkWrapper.vm as unknown as {
      outbounds: Array<Record<string, unknown>>
      errorMessage: string
      saveChanges: () => Promise<void>
    }
    vm.outbounds = Array.from({ length: 1001 }, (_, i) => ({ id: 0, type: 'socks', tag: `too-${i}` }))
    await vm.saveChanges()
    await settle()
    expect(vm.outbounds).toHaveLength(1001)
    expect(transport.find('POST', 'api/outbounds/batch')).toHaveLength(0)
    expect(vm.errorMessage).toContain('1000')
    expect(pushError).toHaveBeenCalledTimes(1)
  })

  it('shows a saved-pending/failed state distinctly and does not auto retry', async () => {
    transport.setHandler((req) => {
      if (req.method === 'POST' && req.url === 'api/outbounds/batch') {
        return fail('the batch was saved but the core rejected it', {
          code: 'CORE_APPLY_FAILED',
          message: 'the batch was saved but the core rejected it; inspect the core state before retrying',
          saved: true,
          batchId: 'batch-saved-failed',
          core: { status: 'failed', applyVersion: 3 },
        }, 500)
      }
      return ok({})
    })
    bulkWrapper = mount(OutboundBulk, {
      props: { visible: true },
      attachTo: document.body,
      global: { plugins: [antd, i18n] },
    })
    const vm = bulkWrapper.vm as unknown as {
      outbounds: Array<Record<string, unknown>>
      outChecks: number[]
      applyState: string
      errorMessage: string
      saveChanges: () => Promise<void>
    }
    vm.outbounds = [{ id: 0, type: 'socks', tag: 'saved-row' }]
    await vm.saveChanges()
    await settle()
    expect(transport.find('POST', 'api/outbounds/batch')).toHaveLength(1)
    expect(vm.outChecks).toEqual([1])
    expect(vm.applyState).toContain('apply failed')
    expect(vm.errorMessage).toContain('apply failed')
    expect(pushError).toHaveBeenCalledTimes(1)
  })

  it('keeps the edit modal open when the server rejects a duplicate tag', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/save') return fail('outbound tag "dup" is already in use')
      return ok({})
    })
    modalWrapper = mount(Outbound, {
      props: { visible: true, id: 0, data: '', tags: [] },
      attachTo: document.body,
      global: { plugins: [antd, i18n] },
    })
    const vm = modalWrapper.vm as unknown as {
      outbound: { tag: string, type: string }
      loading: boolean
      saveChanges: () => Promise<void>
    }
    vm.outbound.tag = 'dup'
    vm.outbound.type = 'socks'
    const before = JSON.stringify(vm.outbound)
    await vm.saveChanges()
    expect(vm.loading).toBe(false)
    expect(JSON.stringify(vm.outbound)).toBe(before)
    const saves = transport.find('POST', 'api/save')
    expect(saves).toHaveLength(1)
    const form = new URLSearchParams(typeof saves[0].data === 'string' ? saves[0].data : '')
    expect(form.get('response')).toBe('saved')
    expect(bulkWrapper).toBeNull()
  })

  it('closes the edit modal only after the small saved acknowledgement', async () => {
    Data().outbounds = [{ id: 77, type: 'direct', tag: 'untouched' } as never]
    const before = Data().outbounds
    modalWrapper = mount(Outbound, {
      props: { visible: true, id: 0, data: '', tags: [] },
      attachTo: document.body,
      global: { plugins: [antd, i18n] },
    })
    const vm = modalWrapper.vm as unknown as {
      outbound: { tag: string, type: string }
      saveChanges: () => Promise<void>
    }
    vm.outbound.tag = 'saved-out'
    vm.outbound.type = 'socks'
    await vm.saveChanges()
    expect(transport.find('POST', 'api/save')).toHaveLength(1)
    expect(modalWrapper.emitted('close')).toHaveLength(1)
    expect(Data().outbounds).toBe(before)
  })

  it('discards a stale linkCheck response and its finally after close/reopen', async () => {
    const first = deferred<TransportReply>()
    const second = deferred<TransportReply>()
    let subCalls = 0
    transport.setHandler((req) => {
      if (req.url === 'api/subConvert') {
        subCalls++
        return subCalls === 1 ? first.promise : second.promise
      }
      return ok({})
    })
    const wrapper = mountBulk()
    const vm = wrapper.vm as unknown as {
      link: string
      loading: boolean
      outbounds: Array<{ tag: string }>
      outChecks: number[]
      errorMessage: string
      linkCheck: () => Promise<void>
    }
    vm.link = 'https://example.test/old'
    const oldRun = vm.linkCheck()
    await settle()
    expect(vm.loading).toBe(true)
    await reopenBulk(wrapper)
    expect(vm.loading).toBe(false)
    expect(vm.outbounds).toEqual([])
    vm.link = 'https://example.test/new'
    const newRun = vm.linkCheck()
    await settle()
    expect(vm.loading).toBe(true)

    first.resolve(ok([{ type: 'socks', tag: 'old-row', server: '203.0.113.9', server_port: 1080 }]))
    await oldRun
    await settle()
    expect(vm.loading).toBe(true)
    expect(vm.outbounds).toEqual([])
    expect(vm.errorMessage).toBe('')

    second.resolve(ok([{ type: 'socks', tag: 'new-row', server: '203.0.113.10', server_port: 1080 }]))
    await newRun
    await settle()
    expect(vm.loading).toBe(false)
    expect(vm.outbounds.map(o => o.tag)).toEqual(['new-row'])
    expect(vm.outChecks).toEqual([0])
    expect(pushSuccess).not.toHaveBeenCalled()
    expect(pushError).not.toHaveBeenCalled()
  })

  it('discards a stale saveChanges success after close/reopen', async () => {
    const oldSave = deferred<TransportReply>()
    transport.setHandler((req) => {
      if (req.method === 'POST' && req.url === 'api/outbounds/batch') return oldSave.promise
      if (req.url === 'api/subConvert') {
        return ok([{ type: 'socks', tag: 'new-a', server: '203.0.113.20', server_port: 1080 }])
      }
      return ok({})
    })
    const wrapper = mountBulk()
    const vm = wrapper.vm as unknown as {
      link: string
      loading: boolean
      outbounds: Array<Record<string, unknown>>
      outChecks: number[]
      applyState: string
      errorMessage: string
      linkCheck: () => Promise<void>
      saveChanges: () => Promise<void>
    }
    vm.outbounds = [{ id: 0, type: 'socks', tag: 'old-a' }]
    vm.outChecks = [0]
    const oldRun = vm.saveChanges()
    await settle()
    expect(vm.loading).toBe(true)
    expect(vm.outChecks).toEqual([3])

    await reopenBulk(wrapper)
    vm.link = 'https://example.test/new'
    await vm.linkCheck()
    await settle()
    expect(vm.outbounds.map(o => o.tag)).toEqual(['new-a'])
    expect(vm.outChecks).toEqual([0])

    oldSave.resolve(ok({
      batchId: 'old-batch', saved: true, count: 1, status: 'applied', applied: true,
      core: { status: 'applied', applyVersion: 1 },
    }))
    await oldRun
    await settle()
    expect(vm.outChecks).toEqual([0])
    expect(vm.applyState).toBe('')
    expect(vm.errorMessage).toBe('')
    expect(vm.loading).toBe(false)
    expect(pushSuccess).not.toHaveBeenCalled()
    expect(pushError).not.toHaveBeenCalled()
  })

  it('discards a stale saveChanges conflict and finally without disturbing the new in-flight save', async () => {
    const oldSave = deferred<TransportReply>()
    const newSave = deferred<TransportReply>()
    let batchCalls = 0
    transport.setHandler((req) => {
      if (req.method === 'POST' && req.url === 'api/outbounds/batch') {
        batchCalls++
        return batchCalls === 1 ? oldSave.promise : newSave.promise
      }
      if (req.url === 'api/subConvert') {
        return ok([
          { type: 'socks', tag: 'new-a', server: '203.0.113.21', server_port: 1080 },
          { type: 'socks', tag: 'new-b', server: '203.0.113.22', server_port: 1080 },
        ])
      }
      return ok({})
    })
    const wrapper = mountBulk()
    const vm = wrapper.vm as unknown as {
      link: string
      loading: boolean
      outbounds: Array<Record<string, unknown>>
      outChecks: number[]
      errorMessage: string
      linkCheck: () => Promise<void>
      saveChanges: () => Promise<void>
    }
    vm.outbounds = [{ id: 0, type: 'socks', tag: 'old-a' }]
    const oldRun = vm.saveChanges()
    await settle()
    expect(vm.loading).toBe(true)

    await reopenBulk(wrapper)
    vm.link = 'https://example.test/new'
    await vm.linkCheck()
    await settle()
    const newRun = vm.saveChanges()
    await settle()
    expect(vm.loading).toBe(true)
    expect(vm.outChecks).toEqual([3, 3])
    expect(transport.find('POST', 'api/outbounds/batch')).toHaveLength(2)

    oldSave.resolve(fail('the batch was not created', {
      code: 'VALIDATION_FAILED',
      message: 'the batch was not created; every listed issue must be fixed first',
      issues: [{ index: 0, code: 'OUTBOUND_TAG_CONFLICT', message: 'outbound tag is already in use' }],
      issueCount: 1,
      issuesTruncated: false,
    }, 422))
    await oldRun
    await settle()
    expect(vm.loading).toBe(true)
    expect(vm.outChecks).toEqual([3, 3])
    expect(vm.errorMessage).toBe('')
    expect(pushError).not.toHaveBeenCalled()

    newSave.resolve(ok({
      batchId: 'new-batch', saved: true, count: 2, status: 'applied', applied: true,
      core: { status: 'applied', applyVersion: 2 },
    }))
    await newRun
    await settle()
    expect(vm.loading).toBe(false)
    expect(vm.outChecks).toEqual([1, 1])
    expect(vm.errorMessage).toBe('')
    expect(pushSuccess).toHaveBeenCalledTimes(1)
    expect(pushError).not.toHaveBeenCalled()
  })

  it('discards a stale saveChanges saved-apply failure after close/reopen', async () => {
    const oldSave = deferred<TransportReply>()
    transport.setHandler((req) => {
      if (req.method === 'POST' && req.url === 'api/outbounds/batch') return oldSave.promise
      if (req.url === 'api/subConvert') {
        return ok([{ type: 'socks', tag: 'new-a', server: '203.0.113.23', server_port: 1080 }])
      }
      return ok({})
    })
    const wrapper = mountBulk()
    const vm = wrapper.vm as unknown as {
      link: string
      loading: boolean
      outbounds: Array<Record<string, unknown>>
      outChecks: number[]
      applyState: string
      errorMessage: string
      linkCheck: () => Promise<void>
      saveChanges: () => Promise<void>
    }
    vm.outbounds = [{ id: 0, type: 'socks', tag: 'old-a' }]
    const oldRun = vm.saveChanges()
    await settle()
    await reopenBulk(wrapper)
    vm.link = 'https://example.test/new'
    await vm.linkCheck()
    await settle()

    oldSave.resolve(fail('the batch was saved but the core rejected it', {
      code: 'CORE_APPLY_FAILED',
      message: 'the batch was saved but the core rejected it; inspect the core state before retrying',
      saved: true,
      batchId: 'old-batch',
      core: { status: 'failed', applyVersion: 3 },
    }, 500))
    await oldRun
    await settle()
    expect(vm.outChecks).toEqual([0])
    expect(vm.applyState).toBe('')
    expect(vm.errorMessage).toBe('')
    expect(vm.loading).toBe(false)
    expect(pushSuccess).not.toHaveBeenCalled()
    expect(pushError).not.toHaveBeenCalled()
  })

  it('reuses the same idempotency key for the same request after close/reopen', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/subConvert') {
        return ok([{ type: 'socks', tag: 'same-a', server: '203.0.113.30', server_port: 1080 }])
      }
      if (req.method === 'POST' && req.url === 'api/outbounds/batch') {
        return ok({
          batchId: 'same-batch', saved: true, count: 1, status: 'applied', applied: true,
          core: { status: 'applied', applyVersion: 1 },
        })
      }
      return ok({})
    })
    const wrapper = mountBulk()
    const vm = wrapper.vm as unknown as {
      link: string
      outbounds: Array<Record<string, unknown>>
      outChecks: number[]
      linkCheck: () => Promise<void>
      saveChanges: () => Promise<void>
    }
    vm.link = 'https://example.test/same'
    await vm.linkCheck()
    await settle()
    await vm.saveChanges()
    await settle()
    const first = transport.find('POST', 'api/outbounds/batch')
    expect(first).toHaveLength(1)
    const firstKey = first[0].headers['idempotency-key']
    expect(firstKey).toBeTruthy()

    await reopenBulk(wrapper)
    vm.link = 'https://example.test/same'
    await vm.linkCheck()
    await settle()
    expect(vm.outbounds.map(o => o.tag)).toEqual(['same-a'])
    await vm.saveChanges()
    await settle()
    const calls = transport.find('POST', 'api/outbounds/batch')
    expect(calls).toHaveLength(2)
    expect(calls[1].headers['idempotency-key']).toBe(firstKey)

    vm.outbounds = [
      { id: 0, type: 'socks', tag: 'same-a' },
      { id: 0, type: 'socks', tag: 'other-b' },
    ]
    await vm.saveChanges()
    await settle()
    const all = transport.find('POST', 'api/outbounds/batch')
    expect(all).toHaveLength(3)
    expect(all[2].headers['idempotency-key']).not.toBe(firstKey)
  })
})
