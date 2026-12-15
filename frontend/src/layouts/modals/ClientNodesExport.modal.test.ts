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

    // Actual export validation rejects the incomplete 100000-client fixture
    // instead of reporting a partial scope as complete.
    await expect(async () => {
      for await (const row of vm.iterateScopeRows()) { void row }
    }).rejects.toThrow(/terminal|total/i)
    expect(transport.requests.some(r => r.url === 'api/clients' || r.url === 'api/load')).toBe(false)
  })

  it('explicit selected IDs are split into requests of at most 100 without a selection snapshot', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        const ids = ((req.data as { target: { ids?: number[] } }).target.ids ?? [])
        return ok({ items: [...ids].sort((a, b) => a - b).map(exportItem), total: ids.length, nextCursor: '' })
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
    expect(rows).toHaveLength(250)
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
    expect(vm.loadError).toContain('does not match target total')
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


describe('ClientNodesExport cumulative validation and count semantics', () => {
  const link = (id: number, n = 0) => ({
    type: 'local' as const,
    remark: `in-${n}`,
    uri: `vless://11111111-1111-4111-8111-${String(id).padStart(12, '0')}@h${id}.example:443?security=tls#c${id}-${n}`,
  })
  const itemWithLinks = (id: number, linkCount: number): ClientExportItem => ({
    id,
    name: `c-${id}`,
    links: Array.from({ length: linkCount }, (_, n) => link(id, n)),
    outboundAddress: { status: 'ok', outbound: `o-${id}`, address: '203.0.113.5', port: 443 },
  })

  it('counts zero-link and multi-link clients as clients while yielding node rows; accepts arbitrary input order', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        const target = (req.data as { target: { ids?: number[] } }).target
        // Explicit input is [3,1,2]; server always returns ascending stable IDs.
        expect(target.ids).toEqual([3, 1, 2])
        return ok({
          items: [itemWithLinks(1, 0), itemWithLinks(2, 2), itemWithLinks(3, 0)],
          total: 3,
          nextCursor: '',
        })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [3, 1, 2] })
    const vm = wrapper.vm as unknown as Record<string, any>
    const rows: any[] = []
    for await (const row of vm.iterateScopeRows()) rows.push(row)
    expect(rows.map(r => [r.clientId, r.protocol])).toEqual([[2, 'vless'], [2, 'vless']])
    expect(vm.scopeCount).toBe(3)
    expect(vm.buildSheetRows(rows)).toHaveLength(2)
    expect(rows.every(r => r.server === 'h2.example' || r.server === 'relay.example')).toBe(true)
  })

  it('rejects all-zero-link explicit target with no-nodes rather than a count mismatch after full validation', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        return ok({ items: [itemWithLinks(1, 0), itemWithLinks(2, 0)], total: 2, nextCursor: '' })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [1, 2] })
    const vm = wrapper.vm as unknown as Record<string, any>
    await expect(async () => {
      for await (const row of vm.iterateScopeRows()) { void row }
    }).rejects.toThrow(/no local nodes/i)
  })

  it('counts explicit multi-batch target across chunks while filtered node rows may be fewer', async () => {
    const ids = Array.from({ length: 120 }, (_, i) => 120 - i) // arbitrary order
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        const chunk = ((req.data as { target: { ids?: number[] } }).target.ids ?? [])
        return ok({
          items: [...chunk].sort((a, b) => a - b).map(id => itemWithLinks(id, id % 3 === 0 ? 0 : id % 3 === 1 ? 1 : 3)),
          total: chunk.length,
          nextCursor: '',
        })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: ids })
    const vm = wrapper.vm as unknown as Record<string, any>
    const rows: any[] = []
    for await (const row of vm.iterateScopeRows()) rows.push(row)
    // 120 clients counted; node rows only from links (0/1/2 per client), not 120.
    expect(vm.scopeCount).toBe(120)
    expect(rows.length).not.toBe(120)
    expect(rows.length).toBe(ids.reduce((sum, id) => sum + (id % 3 === 0 ? 0 : id % 3 === 1 ? 1 : 3), 0))
  })

  it('validates before rendering and rejects excluded/missing/out-of-order/wrong-ID pages', async () => {
    const selected = { selectionId: 's-ex', count: 3, excludeIds: [2], expiresAt: Math.floor(Date.now() / 1000) + 300 }
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        return ok({ items: [itemWithLinks(1, 1), itemWithLinks(2, 1)], total: 2, nextCursor: '' })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [], selection: selected })
    let vm = wrapper.vm as unknown as Record<string, any>
    expect(vm.loadError).toMatch(/excluded/i)
    await expect(async () => {
      for await (const row of vm.iterateScopeRows()) { void row }
    }).rejects.toThrow(/excluded/i)
    wrapper.unmount(); wrapper = null

    // Second page out-of-order must not yield page 2 rows.
    let cursorCalls = 0
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        const cursor = (req.data as { cursor?: string }).cursor
        cursorCalls++
        if (!cursor) return ok({ items: [itemWithLinks(1, 1)], total: 3, nextCursor: 'c2' })
        return ok({ items: [itemWithLinks(1, 1)], total: 3, nextCursor: '' })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [1, 2, 3] })
    vm = wrapper.vm as unknown as Record<string, any>
    const yielded: number[] = []
    await expect(async () => {
      for await (const row of vm.iterateScopeRows()) yielded.push(row.clientId)
    }).rejects.toThrow(/ascending|order|duplicate/i)
    expect(yielded).toEqual([1])
    expect(cursorCalls).toBeGreaterThanOrEqual(2)
  })

  it('rejects empty non-terminal pages and incomplete terminal pages before reporting success', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        const cursor = (req.data as { cursor?: string }).cursor
        if (!cursor) return ok({ items: [itemWithLinks(1, 1)], total: 2, nextCursor: 'c2' })
        return ok({ items: [], total: 2, nextCursor: 'c3' })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [1, 2] })
    const vm = wrapper.vm as unknown as Record<string, any>
    await expect(async () => {
      for await (const row of vm.iterateScopeRows()) { void row }
    }).rejects.toThrow(/empty/i)
    wrapper.unmount(); wrapper = null

    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        const cursor = (req.data as { cursor?: string }).cursor
        if (!cursor) return ok({ items: [itemWithLinks(1, 1)], total: 2, nextCursor: 'c2' })
        return ok({ items: [], total: 2, nextCursor: '' })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [1, 2] })
    const vm2 = wrapper.vm as unknown as Record<string, any>
    await expect(async () => {
      for await (const row of vm2.iterateScopeRows()) { void row }
    }).rejects.toThrow(/terminal|total/i)
  })

  it('keeps cancellation signal when a whole page is filtered out by protocol selection', async () => {
    let cancelled = false
    let resolveLate: ((value: any) => void) | null = null
    const socksLink = { type: 'local' as const, remark: 'socks', uri: 'socks5://u:p@socks.example:1080#s' }
    transport.setHandler((req) => {
      if (req.url === 'api/settings') return ok({ serviceCode: '', relayAddresses: '[]', webDomain: 'panel.example' })
      if (req.url === 'api/clients/export') {
        const cursor = (req.data as { cursor?: string }).cursor
        if (!cursor) return ok({ items: [{ ...itemWithLinks(1, 0), links: [socksLink] }], total: 2, nextCursor: 'c2' })
        return new Promise(resolve => { resolveLate = resolve })
      }
      return ok({})
    })
    wrapper = await mountExport({ selectedIds: [1, 2] })
    const vm = wrapper.vm as unknown as Record<string, any>
    vm.selectedProtocols = ['vless']
    const iterator = vm.exportRowsForScope(() => cancelled)
    const first = iterator.next()
    await vi.waitFor(() => expect(resolveLate).not.toBeNull())
    cancelled = true
    resolveLate!(ok({ items: [itemWithLinks(2, 1)], total: 2, nextCursor: '' }))
    await expect(first).rejects.toMatchObject({ name: 'ExportCancelledError' })
  })

  it('uses explicit initiated-download wording instead of saved/export complete', () => {
    const zip = i18n.global.t('client.exportZipDownloadStarted', { volumes: 2, rows: 5, images: 5 })
    const html = i18n.global.t('client.exportHtmlDownloadStarted', { volumes: 2, rows: 5 })
    const cancelled = i18n.global.t('client.exportCancelledVolumes', { volumes: 3 })
    const partial = i18n.global.t('client.exportPartialVolumes', { volumes: 3 })
    expect(zip).toContain('2')
    expect(zip).toContain('multiple file downloads')
    expect(html).toContain('multiple file downloads')
    expect(cancelled).toContain('3')
    expect(cancelled).toContain('issued')
    expect(partial).toContain('3')
    expect(partial).toContain('issued')
  })
})
