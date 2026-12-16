import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { installTransport, ok, fail, type TestTransport } from '@/clients/testTransport'
import Data from '@/store/modules/data'
import { useOutboundPage } from './useOutboundPage'
import type { OutboundListRow, OutboundPageCounts, OutboundPageResponse } from './api'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))
vi.mock('@/router', () => ({ default: { push: vi.fn() } }))

const row = (id: number, extra: Partial<OutboundListRow> = {}): OutboundListRow => ({
  id,
  type: 'socks',
  tag: `out-${id}`,
  server: '203.0.113.1',
  server_port: 1080,
  ...extra,
})

const counts = (extra: Partial<OutboundPageCounts> = {}): OutboundPageCounts => ({
  total: 2,
  testable: 2,
  selectable: 2,
  filteredTestable: 2,
  filteredSelectable: 2,
  ...extra,
})

const pageResponse = (items: OutboundListRow[], extra: Partial<OutboundPageResponse> = {}): OutboundPageResponse => ({
  items,
  total: items.length,
  nextCursor: '',
  counts: counts(),
  revision: 'o:1:2:2:id:asc::10:1:',
  ...extra,
})

let transport: TestTransport
beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  transport = installTransport(() => ok(pageResponse([])))
})
afterEach(() => { transport.restore() })

describe('outbound page server paging', () => {
  it('loads one bounded page and sends server filter/sort/paging params, never api/load', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/page') return ok(pageResponse([row(1)], { total: 120 }))
      return ok({})
    })
    const page = useOutboundPage()
    const result = await page.loadPage()
    expect(result.ok).toBe(true)
    expect(page.items.value.map(r => r.id)).toEqual([1])
    expect(page.total.value).toBe(120)
    expect(page.counts.total).toBe(2)
    const calls = transport.find('GET', 'api/outbounds/page')
    expect(calls).toHaveLength(1)
    expect(calls[0].params).toEqual({ limit: 10, sort: 'id', order: 'asc' })

    await page.goToPage(2)
    expect(transport.find('GET', 'api/outbounds/page')[1].params).toMatchObject({ limit: 10, page: 2, sort: 'id', order: 'asc' })
    await page.setPageSize(25)
    expect(localStorage.getItem('items-per-page')).toBe('25')
    expect(transport.find('GET', 'api/outbounds/page')[2].params).toMatchObject({ limit: 25, sort: 'id', order: 'asc' })
    expect(transport.find('GET', 'api/outbounds/page')[2].params.page).toBeUndefined()

    await page.setFilter({ q: 'HK' })
    const last = transport.find('GET', 'api/outbounds/page').at(-1)!
    expect(last.params.q).toBe('HK')
    expect(last.params.page).toBeUndefined()
    expect(last.params.limit).toBe(25)
    expect(transport.requests.some(r => r.url === 'api/load')).toBe(false)
    page.stop()
  })

  it('discards late/out-of-order responses and keeps the newest page/filter', async () => {
    const resolvers: Array<(value: ReturnType<typeof ok>) => void> = []
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/page') return new Promise(resolve => { resolvers.push(resolve) })
      return ok({})
    })
    const page = useOutboundPage()
    const first = page.setFilter({ q: 'old' })
    const second = page.goToPage(2)
    await vi.waitFor(() => expect(resolvers).toHaveLength(2))
    resolvers[1](ok(pageResponse([row(2)], { total: 2 })))
    await second
    expect(page.items.value.map(r => r.id)).toEqual([2])
    expect(page.page.value).toBe(2)
    resolvers[0](ok(pageResponse([row(1)], { total: 2 })))
    await first
    expect(page.items.value.map(r => r.id)).toEqual([2])
    expect(page.query.q).toBe('old')
    expect(page.page.value).toBe(2)
    page.stop()
  })

  it('empty poll with unchanged revision does not replace rows or refetch full data', async () => {
    let calls = 0
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/page') {
        calls++
        if (calls === 1) return ok(pageResponse([row(1)], { total: 1 }))
        if (req.params.rev) return ok({ items: [], revision: `o:2:1:1:id:asc::10:1:`, unchanged: true })
        return ok(pageResponse([row(9)], { total: 1 }))
      }
      return ok({})
    })
    const page = useOutboundPage()
    await page.start()
    expect(page.items.value.map(r => r.id)).toEqual([1])
    const poll = await page.poll()
    expect(poll.unchanged).toBe(true)
    expect(page.items.value.map(r => r.id)).toEqual([1])
    const callsNow = transport.find('GET', 'api/outbounds/page')
    expect(callsNow).toHaveLength(2)
    expect(callsNow[1].params.rev).toBeTruthy()
    expect(transport.requests.some(r => r.url === 'api/load')).toBe(false)
    page.stop()
  })

  it('falls back to the previous valid page when deleting the last row', async () => {
    let page2Calls = 0
    transport.setHandler((req) => {
      if (req.url !== 'api/outbounds/page') return ok({})
      if (req.params.page === 2) {
        page2Calls++
        return ok(pageResponse([], { total: 50 }))
      }
      return ok(pageResponse([row(1)], { total: 50 }))
    })
    const page = useOutboundPage()
    page.page.value = 2
    const result = await page.loadPage()
    expect(result.ok).toBe(true)
    expect(page2Calls).toBe(1)
    expect(page.page.value).toBe(1)
    expect(page.items.value.map(r => r.id)).toEqual([1])
    expect(transport.find('GET', 'api/outbounds/page').map(r => r.params.page ?? 1)).toEqual([2, 1])
    page.stop()
  })

  it('selection posts only applied filter and freezes returned rows, ignoring later inserts', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/selection') {
        return ok({ scope: 'selectable', items: [row(1), row(2)], total: 2, revision: 'r1' })
      }
      if (req.url === 'api/outbounds/page') return ok(pageResponse([row(1)], { total: 3 }))
      return ok({})
    })
    const page = useOutboundPage()
    await page.setFilter({ batch: 'HK 443\nSG' })
    const first = await page.selection('selectable')
    expect(first.ok).toBe(true)
    expect(first.items?.map(r => r.tag)).toEqual(['out-1', 'out-2'])
    const calls = transport.find('POST', 'api/outbounds/selection')
    expect(calls).toHaveLength(1)
    expect(calls[0].data).toEqual({ scope: 'selectable', batch: 'HK 443\nSG' })

    // All-test scope sends no batch filter and returns a wider bounded snapshot.
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/selection') {
        return ok({ scope: 'testable', items: [row(1), row(2), row(3, { type: 'vmess' })], total: 3, revision: 'r2' })
      }
      return ok({})
    })
    const all = await page.selection('testable', { q: '', batch: '' })
    expect(all.items?.map(r => r.id)).toEqual([1, 2, 3])
    const allBody = transport.find('POST', 'api/outbounds/selection')[1].data
    expect(allBody).toEqual({ scope: 'testable' })
    page.stop()
  })


  it('does not reload a page when legacy Data().outbounds is mutated', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/page') return ok(pageResponse([row(1)], { total: 1 }))
      return ok({})
    })
    const page = useOutboundPage()
    await page.start()
    expect(transport.find('GET', 'api/outbounds/page')).toHaveLength(1)
    Data().outbounds = [row(99) as never]
    await new Promise(resolve => setTimeout(resolve, 0))
    expect(transport.find('GET', 'api/outbounds/page')).toHaveLength(1)
    expect(transport.requests.some(r => r.url === 'api/load')).toBe(false)
    page.stop()
  })

  it('keeps the previous page when a poll fails transiently', async () => {
    let calls = 0
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/page') {
        calls++
        if (calls === 1) return ok(pageResponse([row(1)], { total: 1 }))
        return fail('temporarily unavailable', { code: 'INTERNAL' })
      }
      return ok({})
    })
    const page = useOutboundPage()
    await page.loadPage()
    const result = await page.poll()
    expect(result.ok).toBe(false)
    expect(page.items.value.map(r => r.id)).toEqual([1])
    expect(page.error.value).toBeTruthy()
    page.stop()
  })
})

describe('outbound page bounded online polling', () => {
  it('asks online state only for current page ids and still refreshes when the page is unchanged', async () => {
    let pageCalls = 0
    let onlineCalls = 0
    const onlineBodies: unknown[] = []
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/page') {
        pageCalls++
        if (pageCalls === 1) return ok(pageResponse([row(1), row(2)], { total: 100000, nextCursor: 'cursor-2' }))
        return ok({ items: [], revision: 'o:1:100000:100000:id:asc::10:1:', unchanged: true })
      }
      if (req.url === 'api/outbounds/onlines') {
        onlineCalls++
        onlineBodies.push(req.data)
        return ok({ online: onlineCalls === 1 ? [1] : [2] })
      }
      return ok({})
    })
    const page = useOutboundPage()
    await page.start()
    expect(page.items.value.map(r => r.id)).toEqual([1, 2])
    expect(page.onlineIds.value).toEqual([1])
    expect(onlineBodies[0]).toEqual({ ids: [1, 2] })
    expect(transport.requests.some(r => r.url === 'api/onlines' || r.url === 'api/load')).toBe(false)

    const polled = await page.poll()
    expect(polled.unchanged).toBe(true)
    expect(onlineCalls).toBe(2)
    expect(onlineBodies[1]).toEqual({ ids: [1, 2] })
    expect(page.onlineIds.value).toEqual([2])
    const pageRequests = transport.find('GET', 'api/outbounds/page')
    expect(pageRequests).toHaveLength(2)
    expect(pageRequests[1].params.rev).toBeTruthy()
    page.stop()
  })

  it('discards a late online response after changing pages', async () => {
    const onlineResolvers: Array<(value: ReturnType<typeof ok>) => void> = []
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/page') {
        if (req.params.page === 2) return ok(pageResponse([row(11)], { total: 11 }))
        return ok(pageResponse([row(1)], { total: 11 }))
      }
      if (req.url === 'api/outbounds/onlines') {
        return new Promise(resolve => { onlineResolvers.push(resolve) })
      }
      return ok({})
    })
    const page = useOutboundPage()
    const first = page.loadPage()
    await vi.waitFor(() => expect(onlineResolvers).toHaveLength(1))
    const second = page.goToPage(2)
    await vi.waitFor(() => expect(onlineResolvers).toHaveLength(2))
    onlineResolvers[1](ok({ online: [11] }))
    await second
    expect(page.onlineIds.value).toEqual([11])
    onlineResolvers[0](ok({ online: [1] }))
    await first
    expect(page.items.value.map(r => r.id)).toEqual([11])
    expect(page.onlineIds.value).toEqual([11])
    page.stop()
  })

  it('simulates 100k continuation pages with bounded request counts', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/page') {
        if (req.params.rev) return ok({ items: [], revision: 'rev-unchanged', unchanged: true })
        return ok(pageResponse([row(1), row(2)], {
          total: 100000,
          nextCursor: 'cursor-2',
          revision: 'rev-1',
          counts: { total: 100000, testable: 100000, selectable: 100000, filteredTestable: 100000, filteredSelectable: 100000 },
        }))
      }
      if (req.url === 'api/outbounds/onlines') return ok({ online: [1] })
      return ok({})
    })
    const page = useOutboundPage()
    await page.start()
    expect(transport.requests).toHaveLength(2)
    expect(transport.find('GET', 'api/outbounds/page')[0].params).toMatchObject({ limit: 10, sort: 'id', order: 'asc' })
    expect(transport.find('POST', 'api/outbounds/onlines')[0].data).toEqual({ ids: [1, 2] })

    const polled = await page.poll()
    expect(polled.unchanged).toBe(true)
    expect(transport.requests).toHaveLength(4)
    expect(transport.find('GET', 'api/outbounds/page')[1].params.rev).toBe('rev-1')
    expect(transport.find('POST', 'api/outbounds/onlines')[1].data).toEqual({ ids: [1, 2] })
    page.stop()
  })
})
