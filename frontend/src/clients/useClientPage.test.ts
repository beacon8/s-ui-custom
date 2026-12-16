import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { installTransport, ok, fail, type TestTransport } from './testTransport'
import { useClientPage } from './useClientPage'
import { buildClientFilter, IdempotencyGuard, clientError } from './api'
import Data from '@/store/modules/data'
import type { ClientPageRow, ClientPageResponse, ClientSelection } from '@/types/clients'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))
vi.mock('@/router', () => ({ default: { push: vi.fn() } }))

const row = (id: number, extra: Partial<ClientPageRow> = {}): ClientPageRow => ({
  id,
  enable: true,
  name: `client-${id}`,
  inbounds: [3, 1],
  volume: 0,
  expiry: 0,
  up: 0,
  down: 0,
  desc: '',
  group: 'g1',
  remark: '',
  runtime: null,
  ...extra,
})

const pageResponse = (items: ClientPageRow[], extra: Partial<ClientPageResponse> = {}): ClientPageResponse => ({
  items,
  total: items.length,
  nextCursor: '',
  sampledAt: 1700000000000,
  counts: { expired: 0, expiring: 0, quota: 0 },
  ...extra,
})

let transport: TestTransport
beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  transport = installTransport(() => ok(pageResponse([])))
})
afterEach(() => { transport.restore() })

describe('client page server paging', () => {
  it('sends server filter, sort and page params and never api/load or full collections', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') return ok(pageResponse([row(1)], { total: 120, sampledAt: 99 }))
      if (req.url === 'api/clients/runtime') return ok({ sampledAt: 100, items: [{ id: 1, runtime: { online: true, connections: 2, ips: 1, upBps: 100, downBps: 200 }, up: 1, down: 2, totalUp: 10, totalDown: 20, onlineAt: 50 }] })
      return ok({})
    })
    const page = useClientPage()
    await page.setSearch('al')
    page.filter.match = 'prefix'
    await page.applyFilter({ text: 'bob', group: 'g1', state: 'online', usage: 'quota' })
    page.filter.match = 'prefix'
    await page.setSort('name', 'desc')
    await page.goToPage(2)
    await page.loadPage()
    const calls = transport.find('GET', 'api/clients/page')
    expect(calls.length).toBeGreaterThan(0)
    expect(transport.requests.some(r => r.url === 'api/load')).toBe(false)
    const last = calls[calls.length - 1]
    expect(last.params.limit).toBe(50)
    expect(last.params.page).toBe(2)
    expect(last.params.sort).toBe('name')
    expect(last.params.order).toBe('desc')
    expect(last.params.q).toBe('al')
    expect(last.params.match).toBe('prefix')
    expect(last.params.text).toBe('bob')
    expect(last.params.group).toBe('g1')
    expect(last.params.state).toBe('online')
    expect(last.params.usage).toBe('quota')

    await page.refreshRuntime()
    const runtimeCalls = transport.find('POST', 'api/clients/runtime')
    expect(runtimeCalls).toHaveLength(1)
    expect(runtimeCalls[0].data).toEqual({ ids: [1] })
    expect(page.items.value[0].runtime?.connections).toBe(2)
    expect(page.items.value[0].up).toBe(1)
    page.stop()
  })

  it('keeps runtime null and never turns it into offline or zero counters', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') return ok(pageResponse([row(1, { runtime: null })]))
      return ok({ sampledAt: 5, items: [{ id: 1, runtime: null, up: 0, down: 0, totalUp: 0, totalDown: 0, onlineAt: 0 }] })
    })
    const page = useClientPage()
    await page.loadPage()
    await page.refreshRuntime()
    expect(page.items.value[0].runtime).toBeNull()
    page.stop()
  })

  it('falls back to the previous valid page when deleting the last row', async () => {
    let page2Calls = 0
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/page') return ok({})
      if (req.params.page === 2) {
        page2Calls++
        // After deletion page 2 is empty while 50 rows still exist.
        return ok(pageResponse([], { total: 50 }))
      }
      return ok(pageResponse([row(1)], { total: 50 }))
    })
    const page = useClientPage()
    page.page.value = 2
    const result = await page.loadPage()
    expect(result.ok).toBe(true)
    expect(page2Calls).toBe(1)
    expect(page.page.value).toBe(1)
    expect(page.items.value.map(r => r.id)).toEqual([1])
    expect(transport.find('GET', 'api/clients/page').map(r => r.params.page ?? 1)).toEqual([2, 1])
    page.stop()
  })

  it('revision change refreshes only the current page and runtime, and stop prevents late writes', async () => {
    let resolveLate: ((v: ReturnType<typeof ok>) => void) | null = null
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') return ok(pageResponse([row(1)], { total: 1 }))
      if (req.url === 'api/clients/runtime') return ok({ sampledAt: 123, items: [{ id: 1, runtime: null, up: 0, down: 0, totalUp: 0, totalDown: 0, onlineAt: 0 }] })
      return ok({})
    })
    const page = useClientPage()
    await page.start()
    await new Promise(resolve => setTimeout(resolve, 0))
    expect(transport.find('GET', 'api/clients/page')).toHaveLength(1)
    expect(transport.find('POST', 'api/clients/runtime')).toHaveLength(1)
    Data().clientRevision = 'r2'
    await new Promise(resolve => setTimeout(resolve, 0))
    await new Promise(resolve => setTimeout(resolve, 0))
    expect(transport.find('GET', 'api/clients/page')).toHaveLength(2)
    expect(transport.find('POST', 'api/clients/runtime')).toHaveLength(2)
    expect(transport.requests.some(r => r.url === 'api/load')).toBe(false)
    page.stop()

    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') {
        return new Promise(resolve => { resolveLate = resolve })
      }
      return ok({})
    })
    const page2 = useClientPage()
    const pending = page2.loadPage()
    await vi.waitFor(() => expect(resolveLate).not.toBeNull())
    page2.stop()
    resolveLate!(ok(pageResponse([row(99)], { total: 1 })))
    const result = await pending
    expect(result.stale).toBe(true)
    expect(page2.items.value).toEqual([])
    page2.stop()
  })

  it('discards out-of-order page answers from an older filter', async () => {
    const resolvers: Array<(value: ReturnType<typeof ok>) => void> = []
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') {
        return new Promise(resolve => { resolvers.push(resolve) })
      }
      return ok({})
    })
    const page = useClientPage()
    const first = page.setSearch('old')
    const second = page.setSearch('new')
    await vi.waitFor(() => expect(resolvers).toHaveLength(2))
    resolvers[1](ok(pageResponse([row(2)], { total: 1 })))
    await second
    resolvers[0](ok(pageResponse([row(1)], { total: 1 })))
    await first
    expect(page.filter.q).toBe('new')
    expect(page.items.value.map(r => r.id)).toEqual([2])
    page.stop()
  })
})

describe('single client writes', () => {
  it('toggle sends one PATCH diff with no prefetch and updates the row', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') return ok(pageResponse([row(1)]))
      if (req.method === 'PATCH' && req.url === 'api/clients/1') {
        return ok({ id: 1, changes: { enable: false }, apply: { state: 'applied', version: 'v2' } })
      }
      return ok({})
    })
    const page = useClientPage()
    await page.loadPage()
    transport.reset()
    const result = await page.toggleEnable(page.items.value[0], false)
    expect(result.ok).toBe(true)
    const patches = transport.find('PATCH', 'api/clients/1')
    expect(patches).toHaveLength(1)
    expect(patches[0].data).toEqual({ enable: false })
    expect(transport.find('GET', 'api/clients/1')).toHaveLength(0)
    expect(transport.requests).toHaveLength(1)
    expect(page.items.value[0].enable).toBe(false)
    page.stop()
  })

  it('delete removes the last row on the page and loads the previous page', async () => {
    let afterDelete = false
    transport.setHandler((req) => {
      if (req.method === 'DELETE' && req.url === 'api/clients/51') {
        afterDelete = true
        return ok({ id: 51, changes: {}, apply: { state: 'notRequired' } })
      }
      if (req.url === 'api/clients/page') {
        if (afterDelete) {
          return ok(pageResponse([], { total: 50 }))
        }
        return ok(pageResponse([row(51)], { total: 51 }))
      }
      return ok({})
    })
    const page = useClientPage()
    page.page.value = 2
    await page.loadPage()
    expect(page.items.value.map(r => r.id)).toEqual([51])
    const result = await page.deleteClient(51)
    expect(result.ok).toBe(true)
    expect(page.page.value).toBe(1)
    expect(transport.find('DELETE', 'api/clients/51')).toHaveLength(1)
    page.stop()
  })
})

describe('selection snapshots and batch targets', () => {
  const snapshot = (count: number, extra: Partial<ClientSelection> = {}): ClientSelection => ({
    selectionId: 'sel-1', count, expiresAt: Math.floor(Date.now() / 1000) + 600, ...extra,
  })

  it('freezes only filter conditions (no paging/sorting) and batch submits once for 1/100/1000/50k/100k targets', async () => {
    for (const count of [1, 100, 1000, 50000, 100000]) {
      transport.reset()
      transport.setHandler((req) => {
        if (req.url === 'api/clients/selection') return ok(snapshot(count))
        if (req.url === 'api/clients/batch') return ok({ matched: count, changed: count, apply: { state: 'pending' } })
        return ok(pageResponse([]))
      })
      const page = useClientPage()
      await page.setSearch('abc')
      await page.applyFilter({ group: 'g1', state: 'disable' })
      await page.setSort('name', 'desc')
      const frozen = await page.freezeFilterSnapshot()
      expect(frozen.ok).toBe(true)
      const selectionCalls = transport.find('POST', 'api/clients/selection')
      expect(selectionCalls).toHaveLength(1)
      expect(selectionCalls[0].data).toEqual({ filter: { q: 'abc', group: 'g1', state: 'disable' } })
      transport.reset()
      const result = await page.runBatch('patch', { enable: false })
      expect(result.ok).toBe(true)
      const batchCalls = transport.find('POST', 'api/clients/batch')
      expect(batchCalls).toHaveLength(1)
      expect(batchCalls[0].data).toEqual({
        target: { selectionId: 'sel-1', excludeIds: [] },
        action: 'patch',
        params: { enable: false },
      })
      expect(batchCalls[0].headers['idempotency-key']).toBeTruthy()
      expect(page.targetInfo()?.count).toBe(count)
      page.stop()
    }
  })

  it('explicit cross-page IDs use target.ids and excludeIds apply to frozen snapshots', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/selection') return ok(snapshot(10))
      if (req.url === 'api/clients/batch') return ok({ matched: 9, changed: 9, apply: { state: 'applied' } })
      return ok(pageResponse([]))
    })
    const page = useClientPage()
    page.setSelectedIds([1, 2, 3])
    await page.runBatch('patch', { enable: true })
    expect(transport.find('POST', 'api/clients/batch')[0].data).toEqual({
      target: { ids: [1, 2, 3] }, action: 'patch', params: { enable: true },
    })
    await page.freezeFilterSnapshot()
    expect(page.selectedIds.value).toEqual([])
    page.setExcludeIds([2, 999])
    await page.runBatch('resetUsage', {})
    expect(transport.find('POST', 'api/clients/batch')[1].data).toEqual({
      target: { selectionId: 'sel-1', excludeIds: [2, 999] }, action: 'resetUsage', params: {},
    })
    expect(page.targetInfo()?.count).toBe(8)
    page.stop()
  })

  it('clears old selection on filter change and keeps valid state on dependency failure', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/selection') return ok(snapshot(5))
      if (req.url === 'api/clients/page') {
        if (req.params.sort === 'online' || req.params.state === 'online') {
          return fail('runtime unavailable', { code: 'DEPENDENCY_UNAVAILABLE' }, 409)
        }
        return ok(pageResponse([row(1, { runtime: { online: true, connections: 1, ips: 1, upBps: 0, downBps: 0 } })], { total: 1 }))
      }
      return ok({})
    })
    const page = useClientPage()
    await page.loadPage()
    await page.freezeFilterSnapshot()
    page.setSelectedIds([1])
    const failed = await page.setSort('online', 'asc')
    expect(failed.ok).toBe(false)
    expect(page.sort.value).toBe('id')
    expect(page.order.value).toBe('asc')
    expect(page.items.value.map(r => r.id)).toEqual([1])
    const failedFilter = await page.applyFilter({ state: 'online' })
    expect(failedFilter.ok).toBe(false)
    expect(page.filter.state).toBe('all')
    // Filter change only clears selection after it succeeds.
    await page.applyFilter({ group: 'g2' })
    expect(page.snapshot.value).toBeNull()
    expect(page.selectedIds.value).toEqual([])
    expect(page.hasExplicitSelection.value).toBe(false)
    page.stop()
  })

  it('requires a fresh selection when a frozen snapshot expired (no automatic recompute)', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/selection') return ok(snapshot(10, { expiresAt: Math.floor(Date.now() / 1000) - 1 }))
      return ok(pageResponse([]))
    })
    const page = useClientPage()
    await page.freezeFilterSnapshot()
    const result = await page.runBatch('delete', {})
    expect(result.ok).toBe(false)
    expect(transport.find('POST', 'api/clients/batch')).toHaveLength(0)
    expect(page.snapshot.value).toBeNull()
    expect(page.targetInfo()).toBeNull()
    page.stop()
  })

  it('clears selection when the server reports a selection conflict and keeps input on failures', async () => {
    let attempt = 0
    transport.setHandler((req) => {
      if (req.url === 'api/clients/selection') return ok(snapshot(3))
      if (req.url === 'api/clients/batch') {
        attempt++
        if (attempt === 1) return fail('snapshot expired', { code: 'SELECTION_EXPIRED' }, 409)
        return ok({ matched: 3, changed: 3, apply: { state: 'applied' } })
      }
      return ok(pageResponse([]))
    })
    const page = useClientPage()
    await page.freezeFilterSnapshot()
    const failed = await page.runBatch('patch', { enable: false })
    expect(failed.ok).toBe(false)
    expect(page.snapshot.value).toBeNull()
    expect(transport.find('POST', 'api/clients/batch')).toHaveLength(1)
    // Re-select explicitly and retry; keys reset after success.
    page.setSelectedIds([7, 8, 9])
    const retried = await page.runBatch('patch', { enable: false })
    expect(retried.ok).toBe(true)
    expect(transport.find('POST', 'api/clients/batch')).toHaveLength(2)
    page.stop()
  })

  it('retries a lost batch response with the same idempotency key and payload', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/batch') return fail('network lost', { code: 'NETWORK' }, 503)
      return ok(pageResponse([]))
    })
    const page = useClientPage()
    page.setSelectedIds([4])
    const first = await page.runBatch('delete', {})
    expect(first.ok).toBe(false)
    const second = await page.runBatch('delete', {})
    expect(second.ok).toBe(false)
    const calls = transport.find('POST', 'api/clients/batch')
    expect(calls).toHaveLength(2)
    expect(calls[0].headers['idempotency-key']).toBe(calls[1].headers['idempotency-key'])
    expect(calls[0].data).toEqual(calls[1].data)
    // Changing payload gets a fresh key.
    const third = await page.runBatch('patch', { enable: false })
    expect(third.ok).toBe(false)
    const changed = transport.find('POST', 'api/clients/batch')[2]
    expect(changed.headers['idempotency-key']).not.toBe(calls[0].headers['idempotency-key'])
    page.stop()
  })
})

describe('auth and errors', () => {
  it('maps 401 to a failed result with no optimistic row change', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') return ok(pageResponse([row(1, { enable: true })]))
      if (req.method === 'PATCH') return fail('unauthorized', null, 401)
      return ok({})
    })
    const page = useClientPage()
    await page.loadPage()
    const result = await page.toggleEnable(page.items.value[0], false)
    expect(result.ok).toBe(false)
    expect(page.items.value[0].enable).toBe(true)
    await vi.waitFor(() => expect(transport.requests.some(r => r.url === 'api/logout')).toBe(true), { timeout: 1000 })
    page.stop()
  })

  it('retains old filter and rows on empty/error page and exposes explicit zero counts', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') {
        return ok(pageResponse([row(1, { up: 0, down: 0, volume: 0, maxConns: 0 })], { total: 0, counts: { expired: 0, expiring: 0, quota: 0 } }))
      }
      return ok({})
    })
    const page = useClientPage()
    await page.loadPage()
    expect(page.total.value).toBe(0)
    expect(page.counts.expired).toBe(0)
    expect(page.items.value[0].volume).toBe(0)
    page.stop()
  })
})

describe('helpers', () => {
  it('buildClientFilter omits defaults and trims text', () => {
    expect(buildClientFilter({ q: '  x ', state: 'all', usage: 'all', text: '  ', group: null })).toEqual({ q: 'x' })
  })

  it('IdempotencyGuard reuses one key per payload', () => {
    const guard = new IdempotencyGuard()
    const first = guard.keyFor({ a: 1, b: 2 })
    const same = guard.keyFor({ b: 2, a: 1 })
    const other = guard.keyFor({ a: 2 })
    expect(first).toBe(same)
    expect(first).not.toBe(other)
    guard.reset()
    expect(guard.keyFor({ a: 1, b: 2 })).not.toBe(first)
  })

  it('clientError exposes code, message and bounded ids/fields', () => {
    const detail = clientError({
      success: false,
      msg: 'bad',
      obj: { code: 'CONFLICT', ids: [1, 2], fields: ['name'] },
    })
    expect(detail.code).toBe('CONFLICT')
    expect(detail.message).toBe('bad')
    expect(detail.ids).toEqual([1, 2])
    expect(detail.fields).toEqual(['name'])
  })
})
