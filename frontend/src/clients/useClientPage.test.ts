import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { installTransport, ok, fail, type TestTransport, type TransportReply } from './testTransport'
import { useClientPage } from './useClientPage'
import api from '@/plugins/api'
import type { AxiosAdapter, AxiosResponse, InternalAxiosRequestConfig } from 'axios'
import { buildClientFilter, IdempotencyGuard, clientError } from './api'
import Data from '@/store/modules/data'
import type { ClientPageRow, ClientPageResponse, ClientSelection } from '@/types/clients'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))
vi.mock('@/router', () => ({ default: { push: vi.fn() } }))

const restoreVisibilityDescriptor = (descriptor: PropertyDescriptor | undefined): void => {
  if (descriptor) Object.defineProperty(document, 'visibilityState', descriptor)
  else Reflect.deleteProperty(document, 'visibilityState')
}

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
      if (req.url === 'api/clients/page') {
        const runtime = req.params.state === 'online' || ['online', 'connections', 'ips', 'speed'].includes(String(req.params.sort))
        const runtimeSnapshot = typeof req.params.runtimeSnapshot === 'string' ? req.params.runtimeSnapshot : (runtime ? 'snap-test' : '')
        return ok(pageResponse([row(1)], {
          total: 120,
          sampledAt: 99,
          ...(runtimeSnapshot ? { runtimeSnapshot } : {}),
        }))
      }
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
    expect(last.params.runtimeSnapshot).toBe('snap-test')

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


describe('runtime snapshot ownership and failure semantics', () => {
  const live = (online = true, connections = 2, ips = 1, upBps: number | null = 100, downBps: number | null = 200) => ({
    online, connections, ips, upBps, downBps,
  })
  const rowWithOldRuntime = (id: number, name = `same-${id}`): ClientPageRow => row(id, {
    name,
    up: 10,
    down: 20,
    totalUp: 100,
    totalDown: 200,
    onlineAt: 55,
    runtime: live(true, 4, 3, 400, 800),
  })

  it('omits missing IDs by stable ID (same name rows are not mapped together) and sets them unavailable', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') {
        return ok(pageResponse([
          rowWithOldRuntime(1, 'same-name'),
          rowWithOldRuntime(2, 'same-name'),
        ], { sampledAt: 1111 }))
      }
      if (req.url === 'api/clients/runtime') {
        return ok({
          sampledAt: 2222,
          items: [
            { id: 1, runtime: live(true, 5, 2, 500, 900), up: 11, down: 21, totalUp: 101, totalDown: 201, onlineAt: 56 },
            // Unknown id with the same name must not substitute for missing id 2.
            { id: 99, runtime: live(true, 9, 9, 999, 999), up: 99, down: 99, totalUp: 999, totalDown: 999, onlineAt: 99 },
          ],
        })
      }
      return ok({})
    })
    const page = useClientPage()
    await page.loadPage()
    expect(page.runtimeSampledAt.value).toBe(1111)
    expect(page.items.value.map(r => r.runtime?.connections)).toEqual([4, 4])
    const result = await page.refreshRuntime()
    expect(result.ok).toBe(true)
    expect(page.items.value.map(r => r.id)).toEqual([1, 2])
    expect(page.items.value[0].runtime?.connections).toBe(5)
    expect(page.items.value[1].runtime).toBeNull()
    // Usage and stable identity remain; missing runtime is not guessed by name.
    expect(page.items.value[1].up).toBe(10)
    expect(page.items.value[1].totalUp).toBe(100)
    expect(page.items.value[1].onlineAt).toBe(55)
    expect(page.runtimeSampledAt.value).toBe(2222)
    page.stop()
  })

  it('a failed or exceptional poll marks all rows unavailable, clears snapshot time, and preserves unrelated state', async () => {
    const sensitive = 'POST /api/clients/runtime Authorization: Bearer secret-token response=http://internal'
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') {
        return ok(pageResponse([rowWithOldRuntime(1), rowWithOldRuntime(2)], {
          total: 7,
          sampledAt: 1234,
          counts: { expired: 3, expiring: 2, quota: 1 },
        }))
      }
      if (req.url === 'api/clients/runtime') {
        return fail(sensitive, {
          code: 'UPSTREAM',
          request: { url: '/api/clients/runtime?token=secret-token', headers: { authorization: 'Bearer secret-token' } },
          response: { body: sensitive },
          message: sensitive,
        }, 503)
      }
      return ok({})
    })
    const page = useClientPage()
    await page.loadPage()
    expect(page.runtimeSampledAt.value).toBe(1234)
    const before = page.items.value.map(r => ({
      id: r.id, name: r.name, up: r.up, down: r.down, totalUp: r.totalUp, totalDown: r.totalDown, onlineAt: r.onlineAt,
    }))
    page.error.value = 'previous write conflict'
    page.errorCode.value = 'CONFLICT'
    page.setSelectedIds([1])
    page.filter.q = 'keep'
    page.filter.group = 'g1'
    const result = await page.refreshRuntime()
    expect(result.ok).toBe(false)
    expect(result.detail?.message).toBe('Runtime unavailable')
    expect(result.detail?.raw).toBeNull()
    expect(JSON.stringify(result)).not.toContain('secret-token')
    expect(JSON.stringify(result)).not.toContain('Authorization')
    expect(JSON.stringify(result)).not.toContain('http://internal')
    expect(page.items.value.map(r => r.runtime)).toEqual([null, null])
    expect(page.items.value.map(r => ({
      id: r.id, name: r.name, up: r.up, down: r.down, totalUp: r.totalUp, totalDown: r.totalDown, onlineAt: r.onlineAt,
    }))).toEqual(before)
    expect(page.runtimeSampledAt.value).toBe(0)
    expect(page.error.value).toBe('previous write conflict')
    expect(page.errorCode.value).toBe('CONFLICT')
    expect(page.selectedIds.value).toEqual([1])
    expect(page.filter.q).toBe('keep')
    expect(page.filter.group).toBe('g1')
    expect(page.total.value).toBe(7)
    expect(page.counts.expired).toBe(3)

    // Exception/network error follows the same contract and then a success restores.
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') return ok(pageResponse([rowWithOldRuntime(1)], { sampledAt: 4444 }))
      if (req.url === 'api/clients/runtime') return { data: { success: false, msg: sensitive, obj: null }, networkError: true, message: sensitive }
      return ok({})
    })
    await page.loadPage()
    expect(page.runtimeSampledAt.value).toBe(4444)
    expect(page.items.value[0].runtime?.connections).toBe(4)
    page.error.value = 'keep this write error'
    page.errorCode.value = 'VALIDATION'
    const thrown = await page.refreshRuntime()
    expect(thrown.ok).toBe(false)
    expect(page.items.value[0].runtime).toBeNull()
    expect(page.runtimeSampledAt.value).toBe(0)
    expect(page.error.value).toBe('keep this write error')
    expect(page.errorCode.value).toBe('VALIDATION')

    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') return ok(pageResponse([rowWithOldRuntime(1)], { sampledAt: 4444 }))
      if (req.url === 'api/clients/runtime') {
        return ok({ sampledAt: 5555, items: [{ id: 1, runtime: live(true, 6, 2, 600, 700), up: 1, down: 2, totalUp: 3, totalDown: 4, onlineAt: 7 }] })
      }
      return ok({})
    })
    await page.refreshRuntime()
    expect(page.items.value[0].runtime?.connections).toBe(6)
    expect(page.runtimeSampledAt.value).toBe(5555)
    expect(page.error.value).toBe('keep this write error')
    page.stop()
  })

  it('late success/failure from an old page cannot overwrite the current page rows or sampled time', async () => {
    const deferred: Array<(value: TransportReply) => void> = []
    let pageCalls = 0
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') {
        pageCalls++
        if (pageCalls === 1) return ok(pageResponse([rowWithOldRuntime(1)], { sampledAt: 100 }))
        return ok(pageResponse([row(2, { runtime: live(false, 0, 0, 0, 0), up: 8, down: 9 })], { sampledAt: 200 }))
      }
      if (req.url === 'api/clients/runtime') {
        return new Promise(resolve => { deferred.push(resolve) })
      }
      return ok({})
    })
    const page = useClientPage()
    await page.loadPage()
    const oldSuccess = page.refreshRuntime()
    await vi.waitFor(() => expect(deferred).toHaveLength(1))
    await page.loadPage()
    expect(page.items.value.map(r => r.id)).toEqual([2])
    expect(page.runtimeSampledAt.value).toBe(200)
    deferred[0](ok({ sampledAt: 999, items: [{ id: 1, runtime: live(true, 9, 9, 9, 9), up: 9, down: 9, totalUp: 9, totalDown: 9, onlineAt: 9 }] }))
    await oldSuccess
    expect(page.items.value.map(r => r.id)).toEqual([2])
    expect(page.items.value[0].runtime?.connections).toBe(0)
    expect(page.items.value[0].up).toBe(8)
    expect(page.runtimeSampledAt.value).toBe(200)

    // Old page failure after the new page loaded also must not null new page runtime/time.
    const oldFailure = page.refreshRuntime()
    await vi.waitFor(() => expect(deferred).toHaveLength(2))
    await page.loadPage()
    expect(page.runtimeSampledAt.value).toBe(200)
    const pageRow = page.items.value[0]
    expect(pageRow.runtime?.connections).toBe(0)
    deferred[1](fail('old page failed', { code: 'UPSTREAM' }, 503))
    await oldFailure
    expect(page.items.value[0].runtime?.connections).toBe(0)
    expect(page.runtimeSampledAt.value).toBe(200)
    page.stop()
  })

  it('hidden polling and unmount ignore pending runtime responses; visible polling recovers', async () => {
    const deferred: Array<(value: TransportReply) => void> = []
    let runtimeCalls = 0
    let visibility: 'visible' | 'hidden' = 'visible'
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState')
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => visibility })
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') return ok(pageResponse([rowWithOldRuntime(1)], { sampledAt: 100 }))
      if (req.url === 'api/clients/runtime') {
        runtimeCalls++
        if (runtimeCalls === 1) return new Promise(resolve => { deferred.push(resolve) })
        return ok({ sampledAt: 300, items: [{ id: 1, runtime: live(true, 7, 2, 700, 800), up: 2, down: 3, totalUp: 4, totalDown: 5, onlineAt: 6 }] })
      }
      return ok({})
    })
    const page = useClientPage()
    try {
      await page.start()
      await vi.waitFor(() => expect(deferred).toHaveLength(1))
      visibility = 'hidden'
      document.dispatchEvent(new Event('visibilitychange'))
      deferred[0](ok({ sampledAt: 250, items: [{ id: 1, runtime: live(false, 0, 0, 0, 0), up: 0, down: 0, totalUp: 0, totalDown: 0, onlineAt: 0 }] }))
      await vi.waitFor(() => expect(page.items.value[0].runtime?.connections).toBe(4))
      expect(page.runtimeSampledAt.value).toBe(100)
      // Let the stale request's finally release the single-flight slot before
      // re-showing; visible polling then starts one fresh request immediately.
      await new Promise(resolve => setTimeout(resolve, 0))
      await Promise.resolve()
      visibility = 'visible'
      document.dispatchEvent(new Event('visibilitychange'))
      await vi.waitFor(() => expect(page.items.value[0].runtime?.connections).toBe(7))
      expect(page.runtimeSampledAt.value).toBe(300)
      expect(runtimeCalls).toBe(2)
    } finally {
      page.stop()
      restoreVisibilityDescriptor(descriptor)
    }

    // Unmount/stop while pending: late answer must not write state.
    let lateResolve: ((value: TransportReply) => void) | null = null
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') return ok(pageResponse([rowWithOldRuntime(1)], { sampledAt: 100 }))
      if (req.url === 'api/clients/runtime') return new Promise(resolve => { lateResolve = resolve })
      return ok({})
    })
    const page2 = useClientPage()
    await page2.loadPage()
    const pending = page2.refreshRuntime()
    await vi.waitFor(() => expect(lateResolve).not.toBeNull())
    page2.stop()
    lateResolve!(ok({ sampledAt: 600, items: [{ id: 1, runtime: live(true, 8, 3, 800, 900), up: 1, down: 1, totalUp: 1, totalDown: 1, onlineAt: 1 }] }))
    await pending
    expect(page2.items.value[0].runtime?.connections).toBe(4)
    expect(page2.runtimeSampledAt.value).toBe(100)
  })

  it('bounds runtime requests to one POST for up to 100 current page IDs without stacking', async () => {
    const many = Array.from({ length: 100 }, (_, i) => row(i + 1, { runtime: live(true, 1, 1, 1, 1) }))
    const deferred: Array<(value: TransportReply) => void> = []
    let runtimeCalls = 0
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') return ok(pageResponse(many, { sampledAt: 100 }))
      if (req.url === 'api/clients/runtime') {
        runtimeCalls++
        if (runtimeCalls === 1) return new Promise(resolve => { deferred.push(resolve) })
        return ok({ sampledAt: 400, items: [] })
      }
      return ok({})
    })
    const page = useClientPage()
    await page.loadPage()
    const first = page.refreshRuntime()
    await vi.waitFor(() => expect(deferred).toHaveLength(1))
    const overlapping = await page.refreshRuntime()
    expect(overlapping.stale).toBe(true)
    expect(transport.find('POST', 'api/clients/runtime')).toHaveLength(1)
    expect(transport.find('POST', 'api/clients/runtime')[0].data).toEqual({ ids: Array.from({ length: 100 }, (_, i) => i + 1) })
    deferred[0](ok({ sampledAt: 200, items: [] }))
    await first
    await page.refreshRuntime()
    expect(transport.find('POST', 'api/clients/runtime')).toHaveLength(2)
    page.stop()
  })
})


describe('runtime strict identity, duplicate handling and safe failure codes', () => {
  const live = (connections = 2) => ({ online: true, connections, ips: 1, upBps: 100, downBps: 200 })
  const usageRow = (id: number, extra: Partial<ClientPageRow> = {}): ClientPageRow => row(id, {
    up: 10,
    down: 20,
    totalUp: 100,
    totalDown: 200,
    onlineAt: 55,
    runtime: live(4),
    ...extra,
  })

  it('accepts only JSON number safe positive IDs, ignores duplicates with ambiguity, and preserves missing vs zero usage fields', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') {
        return ok(pageResponse([
          usageRow(1),
          usageRow(2),
          usageRow(3),
          usageRow(4),
        ], { sampledAt: 100 }))
      }
      if (req.url === 'api/clients/runtime') {
        return ok({
          sampledAt: 200,
          items: [
            // Invalid non-number IDs must not coerce to client 1.
            { id: true, runtime: live(9), up: 900, down: 900, totalUp: 900, totalDown: 900, onlineAt: 900 },
            { id: [1], runtime: live(9), up: 900, down: 900, totalUp: 900, totalDown: 900, onlineAt: 900 },
            { id: '1', runtime: live(9), up: 900, down: 900, totalUp: 900, totalDown: 900, onlineAt: 900 },
            { id: 1.5, runtime: live(9), up: 900, down: 900, totalUp: 900, totalDown: 900, onlineAt: 900 },
            // Normal item with explicit 0 usage values and missing optional fields.
            { id: 2, runtime: live(6), up: 0, down: 0 },
            // Duplicate ID 3: ambiguous, must not use the last item or write usage.
            { id: 3, runtime: live(7), up: 70, down: 70, totalUp: 700, totalDown: 700, onlineAt: 70 },
            { id: 3, runtime: live(8), up: 80, down: 80, totalUp: 800, totalDown: 800, onlineAt: 80 },
            // Explicit zero fields are written when present.
            { id: 4, runtime: live(0), up: 0, down: 0, totalUp: 0, totalDown: 0, onlineAt: 0 },
          ],
        })
      }
      return ok({})
    })
    const page = useClientPage()
    await page.loadPage()
    const result = await page.refreshRuntime()
    expect(result.ok).toBe(true)
    expect(page.items.value.map(r => r.id)).toEqual([1, 2, 3, 4])
    // Row 1: only invalid lookalikes were returned -> missing ID becomes unavailable.
    expect(page.items.value[0].runtime).toBeNull()
    // Row 2: present with 0 fields, missing total/onlineAt remain previous values.
    expect(page.items.value[1].runtime?.connections).toBe(6)
    expect(page.items.value[1].up).toBe(0)
    expect(page.items.value[1].down).toBe(0)
    expect(page.items.value[1].totalUp).toBe(100)
    expect(page.items.value[1].totalDown).toBe(200)
    expect(page.items.value[1].onlineAt).toBe(55)
    // Row 3: duplicate ambiguous -> runtime null and usage untouched.
    expect(page.items.value[2].runtime).toBeNull()
    expect(page.items.value[2].up).toBe(10)
    expect(page.items.value[2].down).toBe(20)
    expect(page.items.value[2].totalUp).toBe(100)
    expect(page.items.value[2].totalDown).toBe(200)
    expect(page.items.value[2].onlineAt).toBe(55)
    // Row 4: explicit zero usage and runtime 0 connections are reliable zeros.
    expect(page.items.value[3].runtime).toEqual({ online: true, connections: 0, ips: 1, upBps: 100, downBps: 200 })
    expect(page.items.value[3].up).toBe(0)
    expect(page.items.value[3].totalUp).toBe(0)
    expect(page.items.value[3].onlineAt).toBe(0)
    page.stop()
  })

  it('uses a fixed local safe code and sanitized message even when server returns sensitive code/message; auth failure path still logs out', async () => {
    const sensitive = 'SECRET_CODE_Bearer token=secret /api/clients/runtime?authorization=x'
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') return ok(pageResponse([usageRow(1)], { sampledAt: 100 }))
      if (req.url === 'api/clients/runtime') {
        return fail(sensitive, { code: sensitive, message: sensitive, raw: { response: sensitive } }, 503)
      }
      return ok({})
    })
    const page = useClientPage()
    await page.loadPage()
    const failed = await page.refreshRuntime()
    expect(failed.ok).toBe(false)
    expect(failed.detail?.code).toBe('RUNTIME_UNAVAILABLE')
    expect(failed.detail?.message).toBe('Runtime unavailable')
    expect(failed.detail?.raw).toBeNull()
    expect(JSON.stringify(failed)).not.toContain('SECRET_CODE')
    expect(JSON.stringify(failed)).not.toContain('token=secret')
    expect(page.items.value[0].runtime).toBeNull()
    page.stop()

    // 401 keeps the existing HttpUtils logout flow and never leaks the raw body/code.
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') return ok(pageResponse([usageRow(1)], { sampledAt: 100 }))
      if (req.url === 'api/clients/runtime') {
        return fail(sensitive, { code: sensitive, message: sensitive }, 401)
      }
      return ok({})
    })
    const page2 = useClientPage()
    await page2.loadPage()
    const authFailed = await page2.refreshRuntime()
    expect(authFailed.ok).toBe(false)
    expect(authFailed.detail?.code).toBe('RUNTIME_UNAVAILABLE')
    expect(JSON.stringify(authFailed)).not.toContain('SECRET_CODE')
    await vi.waitFor(() => expect(transport.requests.some(r => r.url === 'api/logout')).toBe(true), { timeout: 1000 })
    page2.stop()
  })
})

describe('runtime single in-flight, timeout, hidden/visible and unmount start races', () => {
  const live = (connections = 1) => ({ online: true, connections, ips: 1, upBps: 100, downBps: 200 })

  it('keeps exactly one real runtime POST while page changes/hide-show/timers fire, then resumes on the next regular tick', async () => {
    vi.useFakeTimers()
    let visibility: 'visible' | 'hidden' = 'visible'
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState')
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => visibility })
    let active = 0
    let maxActive = 0
    let runtimeRequestCount = 0
    interface RuntimeDeferred {
      ids: number[]
      settled: boolean
      resolve: (reply: TransportReply) => void
    }
    const runtimeDeferred: RuntimeDeferred[] = []
    const runtimeWaiters: Array<{ count: number, resolve: () => void }> = []
    const waitForRuntimeRequests = (count: number): Promise<void> => {
      if (runtimeRequestCount >= count) return Promise.resolve()
      return new Promise(resolve => { runtimeWaiters.push({ count, resolve }) })
    }
    const notifyRuntimeWaiters = (): void => {
      for (let i = runtimeWaiters.length - 1; i >= 0; i--) {
        if (runtimeRequestCount >= runtimeWaiters[i].count) {
          const waiter = runtimeWaiters.splice(i, 1)[0]
          waiter.resolve()
        }
      }
    }
    const bounded = async <T,>(promise: Promise<T>, ms = 50): Promise<{ type: 'value', value: T } | { type: 'timeout' }> => {
      let timer: ReturnType<typeof setTimeout> | null = null
      const timeout = new Promise<{ type: 'timeout' }>(resolve => {
        timer = setTimeout(() => resolve({ type: 'timeout' }), ms)
      })
      const raced = Promise.race([
        promise.then(value => ({ type: 'value' as const, value })),
        timeout,
      ])
      await vi.advanceTimersByTimeAsync(ms)
      if (timer) clearTimeout(timer)
      return raced
    }
    let pageCalls = 0
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') {
        pageCalls++
        return ok(pageResponse([row(pageCalls, { runtime: live(pageCalls + 10) })], { sampledAt: 1000 + pageCalls }))
      }
      if (req.url === 'api/clients/runtime') {
        runtimeRequestCount++
        active++
        maxActive = Math.max(maxActive, active)
        const ids = [...((req.data as { ids?: number[] }).ids ?? [])]
        let settle: (reply: TransportReply) => void = () => {}
        const replyPromise = new Promise<TransportReply>(resolve => { settle = resolve })
        const entry: RuntimeDeferred = {
          ids,
          settled: false,
          resolve: (reply: TransportReply) => {
            if (entry.settled) return
            entry.settled = true
            active--
            settle(reply)
          },
        }
        runtimeDeferred.push(entry)
        notifyRuntimeWaiters()
        return replyPromise
      }
      return ok({})
    })
    const page = useClientPage()
    try {
      const started = page.start()
      await started
      const firstRequest = await bounded(waitForRuntimeRequests(1))
      expect(firstRequest.type).toBe('value')
      expect(runtimeRequestCount).toBe(1)
      expect(runtimeDeferred).toHaveLength(1)
      expect(runtimeDeferred[0].ids).toEqual([1])
      expect(page.items.value[0].runtime?.connections).toBe(11)

      // Repeated page changes while the first POST is still pending: bounded
      // race between real adapter entry and the stale refresh outcome.
      await page.loadPage()
      expect(page.items.value[0].id).toBe(2)
      const stalePromise = page.refreshRuntime()
      const page2Race = await bounded(Promise.race([
        stalePromise.then(result => ({ kind: 'settled' as const, result })),
        waitForRuntimeRequests(2).then(() => ({ kind: 'new-request' as const })),
      ]))
      expect(page2Race.type).toBe('value')
      expect(maxActive).toBe(1)
      expect(active).toBe(1)
      expect(runtimeRequestCount).toBe(1)
      if (page2Race.type === 'value') {
        expect(page2Race.value.kind).toBe('settled')
        if (page2Race.value.kind === 'settled') expect(page2Race.value.result.stale).toBe(true)
      }

      // Hide then show while still pending, plus a regular timer tick while
      // the old POST has not finished: still no second runtime POST.
      visibility = 'hidden'
      document.dispatchEvent(new Event('visibilitychange'))
      visibility = 'visible'
      document.dispatchEvent(new Event('visibilitychange'))
      await vi.advanceTimersByTimeAsync(2001)
      expect(runtimeRequestCount).toBe(1)
      expect(runtimeDeferred).toHaveLength(1)
      expect(active).toBe(1)
      expect(maxActive).toBe(1)

      // Another page change while pending still must not create a second POST.
      await page.loadPage()
      const staleOnPage3 = page.refreshRuntime()
      const page3Race = await bounded(Promise.race([
        staleOnPage3.then(result => ({ kind: 'settled' as const, result })),
        waitForRuntimeRequests(2).then(() => ({ kind: 'new-request' as const })),
      ]))
      expect(page3Race.type).toBe('value')
      if (page3Race.type === 'value') {
        expect(page3Race.value.kind).toBe('settled')
        if (page3Race.value.kind === 'settled') expect(page3Race.value.result.stale).toBe(true)
      }
      expect(runtimeRequestCount).toBe(1)
      expect(maxActive).toBe(1)
      expect(page.items.value[0].id).toBe(3)
      expect(page.items.value[0].runtime?.connections).toBe(13)
      expect(page.runtimeSampledAt.value).toBe(1003)

      // Old request completes after invalidation: no write, no time change;
      // only its finally releases the single-flight slot.
      runtimeDeferred[0].resolve(ok({
        sampledAt: 9999,
        items: [{ id: 1, runtime: live(99), up: 99, down: 99, totalUp: 99, totalDown: 99, onlineAt: 99 }],
      }))
      await vi.advanceTimersByTimeAsync(0)
      expect(active).toBe(0)
      expect(page.items.value[0].id).toBe(3)
      expect(page.items.value[0].runtime?.connections).toBe(13)
      expect(page.runtimeSampledAt.value).toBe(1003)

      // Next regular 2-second tick resumes with current page IDs only.
      await vi.advanceTimersByTimeAsync(2001)
      const secondRequest = await bounded(waitForRuntimeRequests(2))
      expect(secondRequest.type).toBe('value')
      expect(runtimeRequestCount).toBe(2)
      expect(runtimeDeferred).toHaveLength(2)
      expect(runtimeDeferred[1].ids).toEqual([3])
      expect(maxActive).toBe(1)
      runtimeDeferred[1].resolve(ok({
        sampledAt: 5555,
        items: [{ id: 3, runtime: live(33), up: 3, down: 4, totalUp: 5, totalDown: 6, onlineAt: 7 }],
      }))
      await vi.advanceTimersByTimeAsync(0)
      expect(page.items.value[0].runtime?.connections).toBe(33)
      expect(page.items.value[0].up).toBe(3)
      expect(page.runtimeSampledAt.value).toBe(5555)
      expect(active).toBe(0)
      expect(maxActive).toBe(1)
    } finally {
      page.stop()
      // Release every still-pending deferred exactly once (never re-resolve
      // the last item or decrement active more than once).
      const pending = runtimeDeferred.filter(entry => !entry.settled)
      for (const entry of pending) entry.resolve(ok({ sampledAt: 1, items: [] }))
      if (pending.length) await vi.advanceTimersByTimeAsync(0)
      restoreVisibilityDescriptor(descriptor)
      vi.useRealTimers()
    }
  })

  it('does not rebuild an interval/request when stop happens before start awaits loadPage', async () => {
    vi.useFakeTimers()
    const pageGate: { resolve: ((reply: TransportReply) => void) | null } = { resolve: null }
    let pageRequestStarted: (() => void) | null = null
    const pageRequestPromise = new Promise<void>(resolve => { pageRequestStarted = resolve })
    let pageSettled = false
    let runtimeCalls = 0
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') {
        return new Promise(resolve => {
          pageGate.resolve = resolve
          pageRequestStarted?.()
        })
      }
      if (req.url === 'api/clients/runtime') { runtimeCalls++; return ok({ sampledAt: 1, items: [] }) }
      return ok({})
    })
    const page = useClientPage()
    try {
      const starting = page.start()
      await pageRequestPromise
      expect(pageGate.resolve).not.toBeNull()
      page.stop()
      const timersAfterStop = vi.getTimerCount()
      pageSettled = true
      pageGate.resolve!(ok(pageResponse([row(1)], { sampledAt: 100 })))
      await starting
      expect(vi.getTimerCount()).toBe(timersAfterStop)
      expect(runtimeCalls).toBe(0)
      await vi.advanceTimersByTimeAsync(10000)
      expect(runtimeCalls).toBe(0)
      expect(vi.getTimerCount()).toBe(timersAfterStop)
    } finally {
      if (!pageSettled && pageGate.resolve) {
        pageGate.resolve(ok(pageResponse([], { sampledAt: 0 })))
      }
      page.stop()
      vi.useRealTimers()
    }
  })

  it('sets a finite timeout only on the clients/runtime POST', async () => {
    let runtimeTimeout: number | undefined
    const requestTimeouts: Record<string, number | undefined> = {}
    const originalAdapter = api.defaults.adapter
    const baseAdapter: AxiosAdapter | null = typeof originalAdapter === 'function'
      ? originalAdapter
      : null
    const adapter: AxiosAdapter = async (config: InternalAxiosRequestConfig): Promise<AxiosResponse> => {
      const url = String(config.url)
      requestTimeouts[url] = config.timeout
      if (url.includes('api/clients/runtime')) runtimeTimeout = config.timeout
      if (!baseAdapter) throw new Error('test transport adapter unavailable')
      return baseAdapter(config)
    }
    api.defaults.adapter = adapter
    try {
      transport.setHandler((req) => {
        if (req.url === 'api/clients/page') return ok(pageResponse([row(1, { runtime: live(1) })], { sampledAt: 100 }))
        if (req.url === 'api/clients/runtime') {
          return ok({ sampledAt: 200, items: [{ id: 1, runtime: live(2), up: 1, down: 1, totalUp: 1, totalDown: 1, onlineAt: 1 }] })
        }
        return ok({})
      })
      const page = useClientPage()
      await page.loadPage()
      await page.refreshRuntime()
      expect(runtimeTimeout).toBe(10000)
      expect(requestTimeouts['api/clients/page'] ?? 0).toBe(0)
      page.stop()
    } finally {
      api.defaults.adapter = originalAdapter
    }
  })

  it('late stale network exception after page change cannot clear the new page runtime or time; next refresh recovers', async () => {
    const deferred: Array<(reply: TransportReply) => void> = []
    let runtimeCalls = 0
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') {
        const pageNo = transport.requests.filter(r => r.url === 'api/clients/page').length
        return ok(pageResponse([row(pageNo, { runtime: live(pageNo) })], { sampledAt: 1000 + pageNo }))
      }
      if (req.url === 'api/clients/runtime') {
        runtimeCalls++
        if (runtimeCalls === 1) return new Promise(resolve => { deferred.push(resolve) })
        return ok({ sampledAt: 6000, items: [{ id: 2, runtime: live(22), up: 1, down: 2, totalUp: 3, totalDown: 4, onlineAt: 5 }] })
      }
      return ok({})
    })
    const page = useClientPage()
    await page.loadPage() // page 1
    const oldRequest = page.refreshRuntime()
    await vi.waitFor(() => expect(deferred).toHaveLength(1))
    await page.loadPage() // page 2
    expect(page.items.value[0].id).toBe(2)
    expect(page.runtimeSampledAt.value).toBe(1002)
    deferred[0]({ data: { success: false, msg: 'secret exception text', obj: { code: 'SECRET' } }, networkError: true, message: 'secret exception text' })
    await oldRequest
    expect(page.items.value[0].runtime?.connections).toBe(2)
    expect(page.runtimeSampledAt.value).toBe(1002)
    expect(page.error.value).toBe('')
    await page.refreshRuntime()
    expect(page.items.value[0].runtime?.connections).toBe(22)
    expect(page.runtimeSampledAt.value).toBe(6000)
    page.stop()
  })
})
