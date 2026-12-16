import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import { push } from 'notivue'
import ClientNodesExport from './ClientNodesExport.vue'
import { installTransport, ok, type TestTransport, type TransportReply } from '@/clients/testTransport'
import type { ClientExportItem } from '@/types/clients'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))
vi.mock('@/clients/exportVolumes', async (importOriginal) => {
  const actual = await importOriginal<typeof import('@/clients/exportVolumes')>()
  return {
    ...actual,
    DEFAULT_EXPORT_VOLUME_LIMITS: {
      ...actual.DEFAULT_EXPORT_VOLUME_LIMITS,
      maxRows: 2,
      // Keep the module/modal byte budget ample for synthetic rows.
      maxBytes: 1024 * 1024,
    },
  }
})

const item = (id: number, host = `h${id}.example`): ClientExportItem => ({
  id,
  name: `client-${id}`,
  links: [
    { type: 'local', remark: 'socks', uri: `socks5://u:p@s${id}.example:1080#socks-${id}` },
    { type: 'local', remark: 'edge', uri: `vless://11111111-1111-4111-8111-${String(id).padStart(12, '0')}@${host}:443?security=tls#c${id}` },
  ],
  outboundAddress: { status: 'ok', outbound: `o-${id}`, address: '203.0.113.5', port: 443 },
})

let transport: TestTransport
let wrapper: ReturnType<typeof mount> | null = null

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  transport = installTransport((req) => {
    if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
    return ok({ items: [], total: 0, nextCursor: '' })
  })
})
afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
  transport.restore()
})

const mountExport = async (props: Record<string, unknown> = {}) => {
  const w = mount(ClientNodesExport, {
    props: { visible: false, selectedIds: [], selection: null, filter: {}, ...props },
    global: { plugins: [antd, i18n] },
    attachTo: document.body,
  })
  await w.setProps({ visible: true })
  await flushPromises()
  return w
}

const settle = async () => {
  await flushPromises()
  await new Promise(resolve => setTimeout(resolve, 0))
  await flushPromises()
}

describe('ClientNodesExport modal scope isolation', () => {
  it('slow selected A preview and late A failure cannot overwrite fast filtered B', async () => {
    const deferred: Array<(value: TransportReply) => void> = []
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/selection') {
        return ok({ selectionId: 'sel-B', count: 1, expiresAt: Math.floor(Date.now() / 1000) + 300 })
      }
      if (req.url === 'api/clients/export') {
        const body = req.data as { target: { ids?: number[]; selectionId?: string } }
        if (body.target.selectionId) return ok({ items: [item(2)], total: 1, nextCursor: '' })
        return new Promise(resolve => { deferred.push(resolve) })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [1], filter: { group: 'B' } })
    const vm = wrapper.vm as unknown as Record<string, any>
    await vi.waitFor(() => expect(deferred).toHaveLength(1))

    vm.scope = 'filtered'
    await vi.waitFor(() => expect(vm.rows.map((r: any) => r.clientId)).toEqual([2, 2]))
    expect(vm.currentSpecs[0].target.selectionId).toBe('sel-B')
    expect(vm.loadError).toBe('')

    // Late selected A success and failure both arrive after B is current.
    deferred[0](ok({ items: [item(1)], total: 1, nextCursor: '' }))
    await settle()
    expect(vm.rows.map((r: any) => r.clientId)).toEqual([2, 2])
    expect(vm.loadError).toBe('')
    expect(vm.currentSpecs[0].target.selectionId).toBe('sel-B')
  })

  it('late failure from an older preview cannot overwrite the new scope success state', async () => {
    const deferred: Array<(value: TransportReply) => void> = []
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/selection') return ok({ selectionId: 'sel-B', count: 1, expiresAt: Math.floor(Date.now() / 1000) + 300 })
      if (req.url === 'api/clients/export') {
        const body = req.data as { target: { ids?: number[]; selectionId?: string } }
        if (body.target.selectionId) return ok({ items: [item(2)], total: 1, nextCursor: '' })
        return new Promise(resolve => { deferred.push(resolve) })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [1], filter: { group: 'B' } })
    const vm = wrapper.vm as unknown as Record<string, any>
    await vi.waitFor(() => expect(deferred).toHaveLength(1))
    vm.scope = 'filtered'
    await vi.waitFor(() => expect(vm.rows.map((r: any) => r.clientId)).toEqual([2, 2]))
    deferred[0]({ status: 503, data: { success: false, msg: 'old failed', obj: { code: 'UPSTREAM' } } })
    await settle()
    expect(vm.rows.map((r: any) => r.clientId)).toEqual([2, 2])
    expect(vm.loadError).toBe('')
    expect(vm.currentSpecs[0].target.selectionId).toBe('sel-B')
  })

  it('slow filtered selection response cannot attach after switching back to selected scope', async () => {
    const selectionDeferred: Array<(value: TransportReply) => void> = []
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/selection') {
        return new Promise(resolve => { selectionDeferred.push(resolve) })
      }
      if (req.url === 'api/clients/export') {
        const body = req.data as { target: { ids?: number[] } }
        if (body.target.ids) return ok({ items: [item(body.target.ids[0])], total: body.target.ids.length, nextCursor: '' })
        return ok({ items: [item(9)], total: 1, nextCursor: '' })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [1], filter: { group: 'B' } })
    const vm = wrapper.vm as unknown as Record<string, any>
    await vi.waitFor(() => expect(vm.rows.map((r: any) => r.clientId)).toEqual([1, 1]))
    vm.scope = 'filtered'
    await vi.waitFor(() => expect(selectionDeferred).toHaveLength(1))
    vm.scope = 'selected'
    await vi.waitFor(() => expect(vm.currentSpecs[0]?.target?.ids).toEqual([1]))
    selectionDeferred[0](ok({ selectionId: 'late-sel', count: 9, expiresAt: Math.floor(Date.now() / 1000) + 300 }))
    await settle()
    expect(vm.scope).toBe('selected')
    expect(vm.frozenFiltered).toBeNull()
    expect(vm.currentSpecs[0].target.ids).toEqual([1])
    expect(vm.rows.map((r: any) => r.clientId)).toEqual([1, 1])
  })

  it('close/reopen and unmount discard late preview responses from the old session', async () => {
    const deferred: Array<(value: TransportReply) => void> = []
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        const body = req.data as { target: { ids?: number[] } }
        if (body.target.ids?.[0] === 1) return new Promise(resolve => { deferred.push(resolve) })
        return ok({ items: [item(2)], total: 1, nextCursor: '' })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [1] })
    await vi.waitFor(() => expect(deferred).toHaveLength(1))
    await wrapper.setProps({ visible: false })
    await wrapper.setProps({ visible: true, selectedIds: [2] })
    await vi.waitFor(() => expect((wrapper!.vm as any).rows.map((r: any) => r.clientId)).toEqual([2, 2]))
    deferred[0](ok({ items: [item(1)], total: 1, nextCursor: '' }))
    await settle()
    expect((wrapper.vm as any).rows.map((r: any) => r.clientId)).toEqual([2, 2])
    expect((wrapper.vm as any).loadError).toBe('')

    // Unmount while a preview request is pending: late response must not write rows/error.
    wrapper.unmount()
    wrapper = null
    let lateResolve: ((value: TransportReply) => void) | null = null
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') return new Promise(resolve => { lateResolve = resolve })
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [3] })
    const vm = wrapper.vm as unknown as Record<string, any>
    await vi.waitFor(() => expect(lateResolve).not.toBeNull())
    wrapper.unmount()
    wrapper = null
    lateResolve!(ok({ items: [item(3)], total: 1, nextCursor: '' }))
    await settle()
    expect(vm.rows).toEqual([])
    expect(vm.loadError).toBe('')
  })

  it('does not auto-refreeze an invalidated filtered selection; only explicit reloadScope refreezes', async () => {
    let selectionCalls = 0
    let failFirst = true
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/selection') {
        selectionCalls++
        return ok({ selectionId: `sel-${selectionCalls}`, count: 1, expiresAt: Math.floor(Date.now() / 1000) + 300 })
      }
      if (req.url === 'api/clients/export') {
        if (failFirst) return { status: 409, data: { success: false, msg: 'selection expired', obj: { code: 'SELECTION_EXPIRED' } } }
        return ok({ items: [item(5)], total: 1, nextCursor: '' })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [], filter: { group: 'g' } })
    const vm = wrapper.vm as unknown as Record<string, any>
    await vi.waitFor(() => expect(vm.loadError).toContain('selection expired'))
    expect(selectionCalls).toBe(1)
    await settle()
    expect(selectionCalls).toBe(1)
    failFirst = false
    await vm.reloadScope()
    await settle()
    expect(selectionCalls).toBe(2)
    expect(vm.loadError).toBe('')
    expect(vm.rows.map((r: any) => r.clientId)).toEqual([5, 5])
  })

  it('freezes specs, protocols, edits, socks host and service code for an export run', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: 'OLD-CODE', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        const body = req.data as { target: { ids?: number[] } }
        return ok({ items: [item(1)], total: body.target.ids?.length ?? 1, nextCursor: '' })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [1] })
    const vm = wrapper.vm as unknown as Record<string, any>
    await vi.waitFor(() => expect(vm.rows.length).toBeGreaterThan(0))
    const run = vm.createExportRunContext()
    const vless = vm.rows.find((r: any) => r.protocol === 'vless')
    vm.updateRowEdit(vless.key, { server: 'relay.locked', serverPort: 9443 })
    vm.selectedProtocols = ['vless']
    const runAfterEdit = vm.createExportRunContext()
    vm.selectedProtocols = ['socks5']
    vm.socksHost = 'changed.example'
    vm.serviceCode = 'NEW-CODE'
    vm.updateRowEdit(vless.key, { server: 'relay.changed', serverPort: 5555 })
    const rows: any[] = []
    for await (const row of vm.exportRowsForScope(() => false, runAfterEdit.protocols, runAfterEdit.specs, runAfterEdit)) rows.push(row)
    expect(rows.every((r: any) => r.protocol === 'vless')).toBe(true)
    const exported = rows.find((r: any) => r.protocol === 'vless')
    expect(exported.server).toBe('relay.locked')
    expect(exported.serverPort).toBe(9443)
    expect(runAfterEdit.socksHost).toBe('panel.example')
    expect(runAfterEdit.serviceCode).toBe('OLD-CODE')
    // Earlier snapshot before the edit must still parse defaults from live run? It captured edit map before edit.
    expect(run.specs[0].target.ids).toEqual([1])
  })
})


describe('ClientNodesExport async cancel, partial downloads and stale run guards', () => {
  const installDownloadStubs = (onDownload?: (name: string, count: number) => void) => {
    const downloads: string[] = []
    const originalCreate = URL.createObjectURL
    const originalRevoke = URL.revokeObjectURL
    const originalQuery = document.querySelector.bind(document)
    const originalClick = HTMLAnchorElement.prototype.click
    const fakeCanvas = document.createElement('canvas')
    Object.defineProperty(fakeCanvas, 'width', { value: 100, writable: true })
    Object.defineProperty(fakeCanvas, 'height', { value: 100, writable: true })
    Object.defineProperty(fakeCanvas, 'toDataURL', { value: () => 'data:image/png;base64,AAAA' })
    Object.defineProperty(HTMLCanvasElement.prototype, 'toDataURL', {
      configurable: true,
      value: () => 'data:image/png;base64,AAAA',
    })
    Object.defineProperty(HTMLCanvasElement.prototype, 'toBlob', {
      configurable: true,
      value: (cb: (blob: Blob) => void) => cb(new Blob([new Uint8Array([1, 2, 3])], { type: 'image/png' })),
    })
    Object.defineProperty(HTMLCanvasElement.prototype, 'getContext', {
      configurable: true,
      value: () => new Proxy({}, { get: (_t, prop) => prop === 'measureText' ? () => ({ width: 10 }) : () => {}, set: () => true }),
    })
    URL.createObjectURL = vi.fn(() => 'blob:test')
    URL.revokeObjectURL = vi.fn()
    document.querySelector = ((selector: string) => {
      if (selector === '.export-offscreen canvas') return fakeCanvas
      return originalQuery(selector)
    }) as typeof document.querySelector
    HTMLAnchorElement.prototype.click = function click(this: HTMLAnchorElement) {
      downloads.push(this.download)
      onDownload?.(this.download, downloads.length)
    }
    const originalRaf = globalThis.requestAnimationFrame
    globalThis.requestAnimationFrame = ((cb: FrameRequestCallback) => { cb(0); return 1 }) as typeof requestAnimationFrame
    return {
      downloads,
      restore: () => {
        URL.createObjectURL = originalCreate
        URL.revokeObjectURL = originalRevoke
        document.querySelector = originalQuery
        HTMLAnchorElement.prototype.click = originalClick
        globalThis.requestAnimationFrame = originalRaf
      },
    }
  }

  const rowsPage = (from: number, to: number): ClientExportItem[] =>
    Array.from({ length: Math.max(0, to - from + 1) }, (_, i) => item(from + i))

  it('cancels while a page request is pending without reporting success or downloading', async () => {
    vi.mocked(push.success).mockClear(); vi.mocked(push.error).mockClear()
    const stubs = installDownloadStubs()
    const deferred: Array<(value: TransportReply) => void> = []
    let exportCalls = 0
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        exportCalls++
        if (exportCalls === 1) return ok({ items: [item(1)], total: 1, nextCursor: '' })
        return new Promise(resolve => { deferred.push(resolve) })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [1] })
    const vm = wrapper.vm as unknown as Record<string, any>
    await vi.waitFor(() => expect(vm.rows.length).toBeGreaterThan(0))
    const run = vm.downloadHtml()
    await vi.waitFor(() => expect(deferred).toHaveLength(1))
    vm.cancelExport()
    deferred[0](ok({ items: [item(1)], total: 1, nextCursor: '' }))
    await run
    await settle()
    expect(stubs.downloads).toEqual([])
    expect(push.success).not.toHaveBeenCalled()
    expect((vi.mocked(push.error).mock.calls.at(-1)?.[0] as any)?.message).toBe(i18n.global.t('client.exportCancelled'))
    expect(vm.exporting).toBe(false)
    stubs.restore()
  })

  it('reports the number of issued downloads when cancelled after the first volume', async () => {
    vi.mocked(push.success).mockClear(); vi.mocked(push.error).mockClear()
    let vmRef: Record<string, any> | null = null
    const stubs = installDownloadStubs((_name, count) => {
      if (count === 1) vmRef?.cancelExport()
    })
    const total = 6
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        const cursor = (req.data as { cursor?: string }).cursor
        if (!cursor) return ok({ items: rowsPage(1, 4), total, nextCursor: 'c2' })
        return ok({ items: rowsPage(5, 6), total, nextCursor: '' })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [1, 2, 3, 4, 5, 6] })
    const vm = wrapper.vm as unknown as Record<string, any>
    vmRef = vm
    await vi.waitFor(() => expect(vm.rows.length).toBeGreaterThan(0))
    await vm.downloadHtml()
    await settle()
    expect(stubs.downloads).toHaveLength(1)
    expect(stubs.downloads[0]).toContain('-part01.html')
    expect(push.success).not.toHaveBeenCalled()
    const msg = (vi.mocked(push.error).mock.calls.at(-1)?.[0] as any)?.message
    expect(msg).toContain('1')
    expect(msg).toContain('cancelled')
    expect(vm.exporting).toBe(false)
    stubs.restore()
  })

  it('keeps issued volume count and never reports full success when a later page fails', async () => {
    vi.mocked(push.success).mockClear(); vi.mocked(push.error).mockClear()
    const stubs = installDownloadStubs()
    const total = 6
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        const cursor = (req.data as { cursor?: string }).cursor
        if (!cursor) return ok({ items: rowsPage(1, 4), total, nextCursor: 'c2' })
        return { status: 503, data: { success: false, msg: 'page2 lost', obj: { code: 'UPSTREAM' } } }
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [1, 2, 3, 4, 5, 6] })
    const vm = wrapper.vm as unknown as Record<string, any>
    await vi.waitFor(() => expect(vm.rows.length).toBeGreaterThan(0))
    await vm.downloadHtml()
    await settle()
    // 4 clients × 2 links = 8 rows are validated/streamed before page 2 fails;
    // with maxRows=2 the first three 2-row volumes are already issued.
    expect(stubs.downloads).toHaveLength(3)
    expect(push.success).not.toHaveBeenCalled()
    const msg = (vi.mocked(push.error).mock.calls.at(-1)?.[0] as any)?.message
    expect(msg).toContain('page2 lost')
    expect(msg).toContain('3')
    expect(vm.exporting).toBe(false)
    stubs.restore()
  })

  it('ZIP download cancel after the first volume also reports issued count and never success', async () => {
    vi.mocked(push.success).mockClear(); vi.mocked(push.error).mockClear()
    let vmRef: Record<string, any> | null = null
    const stubs = installDownloadStubs((_name, count) => {
      if (count === 1) vmRef?.cancelExport()
    })
    const total = 6
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        const cursor = (req.data as { cursor?: string }).cursor
        if (!cursor) return ok({ items: rowsPage(1, 4), total, nextCursor: 'c2' })
        return ok({ items: rowsPage(5, 6), total, nextCursor: '' })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [1, 2, 3, 4, 5, 6] })
    const vm = wrapper.vm as unknown as Record<string, any>
    vmRef = vm
    await vi.waitFor(() => expect(vm.rows.length).toBeGreaterThan(0))
    await vm.downloadZip()
    await settle()
    expect(stubs.downloads).toHaveLength(1)
    expect(stubs.downloads[0]).toContain('-part01.zip')
    expect(push.success).not.toHaveBeenCalled()
    const msg = (vi.mocked(push.error).mock.calls.at(-1)?.[0] as any)?.message
    expect(msg).toContain('1')
    expect(msg).toContain('cancelled')
    expect(vm.exporting).toBe(false)
    stubs.restore()
  })

  it('old superseded run error/finally cannot clear a new export run', async () => {
    vi.mocked(push.success).mockClear(); vi.mocked(push.error).mockClear()
    const stubs = installDownloadStubs()
    const deferred: Record<string, Array<(value: TransportReply) => void>> = { old: [], next: [] }
    let oldCalls = 0
    let nextCalls = 0
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        const ids = (req.data as { target: { ids?: number[] } }).target.ids ?? []
        if (ids[0] === 1) {
          oldCalls++
          if (oldCalls === 1) return ok({ items: [item(1)], total: 1, nextCursor: '' })
          return new Promise(resolve => { deferred.old.push(resolve) })
        }
        if (ids[0] === 2) {
          nextCalls++
          if (nextCalls === 1) return ok({ items: [item(2)], total: 1, nextCursor: '' })
          return new Promise(resolve => { deferred.next.push(resolve) })
        }
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [1] })
    const vm = wrapper.vm as unknown as Record<string, any>
    await vi.waitFor(() => expect(vm.rows.length).toBeGreaterThan(0))
    const oldRun = vm.downloadHtml()
    await vi.waitFor(() => expect(deferred.old).toHaveLength(1))

    await wrapper.setProps({ visible: false })
    await wrapper.setProps({ visible: true, selectedIds: [2] })
    await vi.waitFor(() => expect(vm.rows.map((r: any) => r.clientId)).toEqual([2, 2]))
    const newRun = vm.downloadHtml()
    await vi.waitFor(() => expect(deferred.next).toHaveLength(1))

    // Old run settles (failure) while the new run is still exporting.
    deferred.old[0]({ status: 503, data: { success: false, msg: 'old failed', obj: { code: 'UPSTREAM' } } })
    await oldRun
    await settle()
    expect(vm.exporting).toBe(true)
    expect(stubs.downloads).toEqual([])
    expect(push.success).not.toHaveBeenCalled()
    expect(push.error).not.toHaveBeenCalled()

    deferred.next[0](ok({ items: [item(2)], total: 1, nextCursor: '' }))
    await newRun
    await settle()
    expect(vm.exporting).toBe(false)
    expect(stubs.downloads).toHaveLength(1)
    expect(stubs.downloads[0]).toContain('s-ui-nodes-')
    expect(push.success).toHaveBeenCalledTimes(1)
    expect(push.error).not.toHaveBeenCalled()
    stubs.restore()
  })
})
