import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import Data from '@/store/modules/data'
import { installTransport, ok, fail, type TestTransport } from '@/clients/testTransport'
import OutboundBulk from '@/layouts/modals/OutboundBulk.vue'
import Outbound from '@/layouts/modals/Outbound.vue'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

let transport: TestTransport
let bulkWrapper: ReturnType<typeof mount> | null = null
let modalWrapper: ReturnType<typeof mount> | null = null

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  document.body.innerHTML = ''
  transport = installTransport((req) => {
    if (req.url === 'api/subConvert') {
      return ok([
        { type: 'socks', tag: 'dup', server: '203.0.113.1', server_port: 1080 },
        { type: 'socks', tag: 'fresh', server: '203.0.113.2', server_port: 1080 },
      ])
    }
    if (req.url === 'api/outbounds/options') {
      return ok({ items: [{ id: 99, kind: 'outbound', type: 'socks', tag: 'dup' }], nextCursor: '' })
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

describe('outbound bulk import and modal validation use the server', () => {
  it('renames duplicate imported tags only after the server confirms existing tags', async () => {
    bulkWrapper = mount(OutboundBulk, {
      props: { visible: true },
      attachTo: document.body,
      global: { plugins: [antd, i18n] },
    })
    const vm = bulkWrapper.vm as unknown as {
      link: string
      outbounds: Array<{ tag: string }>
      outChecks: number[]
      linkCheck: () => Promise<void>
    }
    vm.link = 'https://example.test/sub'
    await vm.linkCheck()
    const converts = transport.find('POST', 'api/subConvert')
    expect(converts).toHaveLength(1)
    const checks = transport.find('POST', 'api/outbounds/options')
    expect(checks).toHaveLength(1)
    expect(checks[0].data).toMatchObject({ kind: 'all', tags: ['dup', 'fresh'] })
    expect(vm.outbounds.map(o => o.tag)).toEqual(['dup-1', 'fresh'])
    expect(transport.requests.some(r => r.url === 'api/clients/options' || r.url === 'api/load')).toBe(false)
  })

  it('lets the server reject duplicates during bulk save instead of skipping via the partial store', async () => {
    Data().outbounds = []
    transport.setHandler((req) => {
      if (req.url === 'api/save') {
        const params = new URLSearchParams(typeof req.data === 'string' ? req.data : '')
        const parsed = params.get('data') ? JSON.parse(params.get('data')!) as { tag?: string } : {}
        if (parsed.tag === 'dup') return fail('outbound tag "dup" is already in use')
        return ok({ saved: true })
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
    vm.outbounds = [
      { id: 0, type: 'socks', tag: 'dup' },
      { id: 0, type: 'socks', tag: 'fresh' },
    ]
    vm.outChecks = [0, 0]
    await vm.saveChanges()
    const saves = transport.find('POST', 'api/save')
    expect(saves).toHaveLength(2)
    for (const call of saves) {
      const form = new URLSearchParams(typeof call.data === 'string' ? call.data : '')
      expect(form.get('response')).toBe('saved')
    }
    expect(vm.outChecks).toEqual([2, 1])
    expect(Data().outbounds).toEqual([])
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
})
