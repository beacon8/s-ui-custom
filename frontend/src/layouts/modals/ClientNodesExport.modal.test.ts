import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { ref } from 'vue'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import ClientNodesExport from './ClientNodesExport.vue'
import { installTransport, ok, type TestTransport } from '@/clients/testTransport'
import type { ClientExportItem } from '@/types/clients'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

const exportItem = (id: number): ClientExportItem => ({
  id,
  name: `user-${id}`,
  links: [{
    type: 'local',
    remark: 'in-1',
    uri: `vless://11111111-1111-4111-8111-${String(id).padStart(12, '0')}@198.51.100.1:443?security=tls#user-${id}`,
  }],
  outboundAddress: { status: 'ok', outbound: `out-${id}`, address: '203.0.113.1', port: 443 },
})

let transport: TestTransport
let wrapper: ReturnType<typeof mount> | null = null

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  transport = installTransport((req) => {
    if (req.url === 'api/settings') {
      return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
    }
    return ok({ items: [], total: 0, nextCursor: '' })
  })
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
  transport.restore()
})

const mountExport = async (props: Record<string, unknown>) => {
  const w = mount(ClientNodesExport, {
    props: { visible: false, selectedIds: [], selection: null, filter: {}, ...props },
    global: { plugins: [antd, i18n] },
    attachTo: document.body,
  })
  await w.setProps({ visible: true })
  await flushPromises()
  await new Promise(resolve => setTimeout(resolve, 0))
  await flushPromises()
  return w
}

describe('ClientNodesExport frozen scope and pagination', () => {
  it('filtered scope freezes selection then pages through clients/export and never reads full clients', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/selection') {
        return ok({ selectionId: 'sel-100k', count: 100000, expiresAt: Math.floor(Date.now() / 1000) + 300 })
      }
      if (req.url === 'api/clients/export') {
        const cursor = req.data && (req.data as Record<string, unknown>).cursor
        if (!cursor) return ok({ items: [exportItem(1)], total: 100000, nextCursor: 'c2' })
        return ok({ items: [exportItem(2)], total: 100000, nextCursor: '' })
      }
      return ok({})
    })
    wrapper = await mountExport({
      selectedIds: [],
      filter: { q: 'x', text: 't', group: 'g1', state: 'disable', usage: 'quota' },
    })
    const vm = wrapper.vm as unknown as Record<string, any>
    const selectionCalls = transport.find('POST', 'api/clients/selection')
    expect(selectionCalls).toHaveLength(1)
    expect(selectionCalls[0].data).toEqual({
      filter: { q: 'x', text: 't', group: 'g1', state: 'disable', usage: 'quota' },
    })
    const firstExports = transport.find('POST', 'api/clients/export')
    expect(firstExports).toHaveLength(1)
    expect(firstExports[0].data).toEqual({ target: { selectionId: 'sel-100k' }, limit: 100 })

    // Preview next page uses the opaque cursor bound to the frozen scope.
    await vm.previewNext()
    await flushPromises()
    const afterNext = transport.find('POST', 'api/clients/export')
    expect(afterNext).toHaveLength(2)
    expect(afterNext[1].data).toEqual({ target: { selectionId: 'sel-100k' }, cursor: 'c2', limit: 100 })

    await vm.previewPrev()
    await flushPromises()
    expect(transport.find('POST', 'api/clients/export')).toHaveLength(3)
    expect(transport.find('POST', 'api/clients/export')[2].data).toEqual({ target: { selectionId: 'sel-100k' }, limit: 100 })

    // Actual export collection reads every page and releases raw items per page.
    const rows: Array<{ clientId: number }> = []
    for await (const row of vm.iterateScopeRows()) rows.push(row)
    expect(rows.map((r) => r.clientId)).toEqual([1, 2])
    expect(transport.find('POST', 'api/clients/export')).toHaveLength(5)
    expect(transport.requests.some(r => r.url === 'api/clients' || r.url === 'api/load')).toBe(false)
  })

  it('explicit selected IDs are split into requests of at most 100 without a selection snapshot', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        const ids = ((req.data as { target: { ids?: number[] } }).target.ids ?? [])
        return ok({ items: ids.slice(0, 1).map(exportItem), total: ids.length, nextCursor: '' })
      }
      return ok({})
    })
    const ids = Array.from({ length: 250 }, (_, i) => i + 1)
    wrapper = await mountExport({ selectedIds: ids })
    const vm = wrapper.vm as unknown as Record<string, any>
    expect(transport.find('POST', 'api/clients/selection')).toHaveLength(0)
    expect(transport.find('POST', 'api/clients/export')[0].data).toEqual({ target: { ids: ids.slice(0, 100) }, limit: 100 })
    await vm.previewNext()
    await flushPromises()
    expect(transport.find('POST', 'api/clients/export')[1].data).toEqual({ target: { ids: ids.slice(100, 200) }, limit: 100 })
    transport.reset()
    const rows: unknown[] = []
    for await (const row of vm.iterateScopeRows()) rows.push(row)
    expect(rows).toHaveLength(3)
    const targets = transport.find('POST', 'api/clients/export').map(r => (r.data as { target: { ids: number[] } }).target.ids)
    expect(targets).toHaveLength(3)
    expect(targets[0]).toHaveLength(100)
    expect(targets[1]).toHaveLength(100)
    expect(targets[2]).toHaveLength(50)
    expect(targets.flat()).toEqual(ids)
  })

  it('reuses a frozen selection with its excludeIds and aborts expired snapshots without recomputing', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') return ok({ items: [exportItem(1)], total: 49998, nextCursor: '' })
      return ok({})
    })
    wrapper = await mountExport({
      selectedIds: [],
      selection: { selectionId: 'sel-1', count: 50000, excludeIds: [2, 3], expiresAt: Math.floor(Date.now() / 1000) + 300 },
    })
    expect(transport.find('POST', 'api/clients/export')[0].data).toEqual({
      target: { selectionId: 'sel-1', excludeIds: [2, 3] }, limit: 100,
    })
    expect(transport.find('POST', 'api/clients/selection')).toHaveLength(0)
    wrapper.unmount()
    transport.reset()

    wrapper = await mountExport({
      selectedIds: [],
      selection: { selectionId: 'old', count: 10, excludeIds: [], expiresAt: Math.floor(Date.now() / 1000) - 5 },
    })
    const vm = wrapper.vm as unknown as Record<string, any>
    expect(vm.loadError).toContain('expired')
    expect(transport.find('POST', 'api/clients/export')).toHaveLength(0)
    expect(transport.find('POST', 'api/clients/selection')).toHaveLength(0)
  })

  it('aborts when the server total does not match the frozen target count', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') return ok({ items: [exportItem(1)], total: 999, nextCursor: '' })
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [1, 2, 3] })
    const vm = wrapper.vm as unknown as Record<string, any>
    expect(vm.loadError).toContain('expired')
  })

  it('maps export selection conflicts to a visible error and never silently skips clients', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        return { status: 409, data: { success: false, msg: 'selection expired', obj: { code: 'SELECTION_EXPIRED' } } }
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [1] })
    const vm = wrapper.vm as unknown as Record<string, any>
    expect(vm.loadError).toContain('selection expired')
    expect(vm.rows).toEqual([])
  })
})


describe('ClientNodesExport preview edits, socks choices and failures', () => {
  const socksItem = (): ClientExportItem => ({
    id: 10,
    name: 'user-10',
    links: [
      { type: 'local', remark: 'socks-a', uri: 'socks5://u1:p1@s1.example:1080#socks-a' },
      { type: 'local', remark: 'socks-b', uri: 'socks5://u2:p2@s2.example:1081#socks-b' },
      { type: 'local', remark: 'edge', uri: 'vless://11111111-1111-4111-8111-000000000010@origin.example:443?security=tls#user-10' },
    ],
    outboundAddress: { status: 'ok', outbound: 'out-10', address: '203.0.113.10', port: 443 },
  })

  it('keeps preview relay/port edits and SOCKS choice across next/prev pages and applies them to export rows', async () => {
    const version = ref(1)
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        const cursor = (req.data as { cursor?: string }).cursor
        if (!cursor) {
          const item = socksItem()
          if (version.value === 2) {
            item.links = [
              { type: 'local', remark: 'socks-a', uri: 'socks5://u9:p9@s9.example:1090#new-socks' },
              { type: 'local', remark: 'edge', uri: 'vless://11111111-1111-4111-8111-000000000010@new.example:444?security=tls#user-10' },
            ]
          }
          return ok({ items: [item], total: 2, nextCursor: 'c2' })
        }
        return ok({ items: [{
          id: 11, name: 'user-11',
          links: [{ type: 'local', remark: 'edge', uri: 'vless://11111111-1111-4111-8111-000000000011@other.example:443?security=tls#user-11' }],
          outboundAddress: { status: 'ok', outbound: 'out-11', address: '203.0.113.11', port: 443 },
        }], total: 2, nextCursor: '' })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [10, 11] })
    const vm = wrapper.vm as unknown as Record<string, any>
    const vless = vm.rows.find((r: any) => r.protocol === 'vless')
    vm.updateRowEdit(vless.key, { server: 'relay.edited', serverPort: 9443 })
    vm.onSocksChoiceChange(10, 1)
    expect(vm.socksChoice[10]).toBe(1)

    await vm.previewNext()
    await flushPromises()
    expect(vm.rows.map((r: any) => r.clientId)).toEqual([11])
    await vm.previewPrev()
    await flushPromises()
    const edited = vm.rows.find((r: any) => r.protocol === 'vless')
    expect(edited.server).toBe('relay.edited')
    expect(edited.serverPort).toBe(9443)
    expect(vm.socksChoice[10]).toBe(1)
    expect(vm.rowSocksCell(edited)).toContain('panel.example:1081:u2:p2')

    // Export stream rows carry the same override and socks choice.
    transport.reset()
    const streamed: any[] = []
    for await (const row of vm.iterateScopeRows()) streamed.push(row)
    const exportedVless = streamed.find(r => r.clientId === 10 && r.protocol === 'vless')
    expect(exportedVless.server).toBe('relay.edited')
    expect(exportedVless.serverPort).toBe(9443)
    expect(vm.rowSocksCell(exportedVless)).toContain('panel.example:1081:u2:p2')
    const sheet = vm.buildSheetRows([exportedVless])
    expect(sheet[0].link).toContain('relay.edited:9443')
    expect(sheet[0].socks).toContain('panel.example:1081:u2:p2')
    const html = vm.buildHtmlDocument([exportedVless], { [exportedVless.key]: 'data:image/png;base64,AAA' })
    expect(html).toContain('relay.edited:9443')
    expect(html).toContain('panel.example:1081:u2:p2')

    // Changing the source link invalidates both edits and the old socks choice.
    version.value = 2
    await vm.reloadScope()
    await flushPromises()
    const changed = vm.rows.find((r: any) => r.protocol === 'vless')
    expect(changed.key).not.toBe(vless.key)
    expect(changed.server).toBe('new.example')
    expect(changed.serverPort).toBe(444)
    expect(vm.socksChoice[10] ?? 0).toBe(0)
    expect(vm.rowSocksCell(changed)).toContain('panel.example:1090:u9:p9')
  })

  it('propagates a later-page export failure without reporting success', async () => {
    const { push } = await import('notivue')
    const successSpy = vi.mocked(push.success)
    successSpy.mockClear()
    let failCursor = false
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        const cursor = (req.data as { cursor?: string }).cursor
        if (!cursor) return ok({ items: [exportItem(1)], total: 2, nextCursor: 'c2' })
        if (failCursor) return { status: 503, data: { success: false, msg: 'page2 lost', obj: { code: 'UPSTREAM' } } }
        return ok({ items: [exportItem(2)], total: 2, nextCursor: '' })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [1, 2] })
    const vm = wrapper.vm as unknown as Record<string, any>
    failCursor = true
    const iterator = vm.iterateScopeRows()
    await expect(iterator.next()).resolves.toMatchObject({ done: false })
    await expect(iterator.next()).rejects.toThrow()
    expect(successSpy).not.toHaveBeenCalled()
  })
})
