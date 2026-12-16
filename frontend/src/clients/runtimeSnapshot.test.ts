import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { installTransport, ok, fail, type TestTransport, type TransportReply } from './testTransport'
import { useClientPage } from './useClientPage'
import { i18n } from '@/locales'
import { push } from 'notivue'
import type { ClientPageRow, ClientPageResponse, ClientSelection } from '@/types/clients'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))
vi.mock('@/router', () => ({ default: { push: vi.fn() } }))

const row = (id: number, extra: Partial<ClientPageRow> = {}): ClientPageRow => ({
  id,
  enable: true,
  name: `client-${id}`,
  inbounds: [],
  volume: 0,
  expiry: 0,
  up: 0,
  down: 0,
  desc: '',
  group: '',
  remark: '',
  runtime: null,
  ...extra,
})

const pageResponse = (items: ClientPageRow[], extra: Record<string, unknown> = {}): ClientPageResponse => ({
  items,
  total: items.length,
  nextCursor: '',
  sampledAt: 1700000000000,
  counts: { expired: 0, expiring: 0, quota: 0 },
  ...extra,
} as ClientPageResponse)

const snapshot = (selectionId: string, count: number, extra: Partial<ClientSelection> = {}): ClientSelection => ({
  selectionId,
  count,
  expiresAt: Math.floor(Date.now() / 1000) + 600,
  ...extra,
})

let transport: TestTransport
beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  vi.mocked(push.error).mockClear()
  vi.mocked(push.success).mockClear()
  transport = installTransport(() => ok(pageResponse([])))
})
afterEach(() => { transport.restore() })

describe('runtime snapshot query paging', () => {
  it('omits runtimeSnapshot on the first runtime query and reuses it for same-query paging', async () => {
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/page') return ok({})
      if (req.params.sort === 'online' && req.params.page === 2) {
        return ok(pageResponse([row(3)], { total: 60, sampledAt: 2222, runtimeSnapshot: 'snap-online-1' }))
      }
      if (req.params.sort === 'online') {
        return ok(pageResponse([row(2)], { total: 60, sampledAt: 1111, runtimeSnapshot: 'snap-online-1' }))
      }
      return ok(pageResponse([row(1)], { sampledAt: 999 }))
    })
    const page = useClientPage()
    await page.setSort('online', 'desc')
    const calls = transport.find('GET', 'api/clients/page')
    expect(calls).toHaveLength(1)
    expect(calls[0].params).toMatchObject({ limit: 50, sort: 'online', order: 'desc' })
    expect('runtimeSnapshot' in calls[0].params).toBe(false)
    expect(page.runtimeSnapshot.value).toBe('snap-online-1')
    expect(page.sampledAt.value).toBe(1111)

    await page.goToPage(2)
    const after = transport.find('GET', 'api/clients/page')
    expect(after).toHaveLength(2)
    expect(after[1].params).toMatchObject({ limit: 50, page: 2, sort: 'online', order: 'desc', runtimeSnapshot: 'snap-online-1' })
    expect(page.items.value.map(r => r.id)).toEqual([3])
    expect(page.sampledAt.value).toBe(2222)
    page.stop()
  })

  it('treats state=online and all four runtime sorts as runtime queries while static queries remain unchanged', async () => {
    const assertRuntimeFirst = async (run: (page: ReturnType<typeof useClientPage>) => Promise<unknown>) => {
      transport.reset()
      let n = 0
      let issued = ''
      transport.setHandler((req) => {
        if (req.url !== 'api/clients/page') return ok({})
        const requested = typeof req.params.runtimeSnapshot === 'string' ? req.params.runtimeSnapshot : ''
        if (requested) return ok(pageResponse([row(2)], { total: 60, runtimeSnapshot: requested, sampledAt: 1002 }))
        n++
        issued = `snap-${n}`
        return ok(pageResponse([row(1)], { total: 60, runtimeSnapshot: issued, sampledAt: 1001 }))
      })
      const page = useClientPage()
      await run(page)
      const calls = transport.find('GET', 'api/clients/page')
      expect(calls).toHaveLength(1)
      expect('runtimeSnapshot' in calls[0].params).toBe(false)
      expect(page.runtimeSnapshot.value).toBe(issued)
      await page.goToPage(2)
      const paged = transport.find('GET', 'api/clients/page')
      expect(paged[1].params.runtimeSnapshot).toBe(issued)
      page.stop()
    }
    await assertRuntimeFirst(page => page.applyFilter({ state: 'online' }))
    for (const key of ['online', 'connections', 'ips', 'speed'] as const) {
      await assertRuntimeFirst(page => page.setSort(key, 'asc'))
    }

    transport.reset()
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/page') return ok({})
      if (req.params.page === 2) return ok(pageResponse([row(2)], { sampledAt: 20 }))
      return ok(pageResponse([row(1)], { sampledAt: 10 }))
    })
    const page = useClientPage()
    await page.setSort('name', 'desc')
    await page.goToPage(2)
    const staticCalls = transport.find('GET', 'api/clients/page')
    expect(staticCalls).toHaveLength(2)
    expect('runtimeSnapshot' in staticCalls[0].params).toBe(false)
    expect('runtimeSnapshot' in staticCalls[1].params).toBe(false)
    expect(staticCalls[1].params).toMatchObject({ page: 2, sort: 'name', order: 'desc' })
    expect(page.errorCode.value).toBe('')
    expect(page.runtimeSnapshot.value).toBe('')
    page.stop()
  })

  it('starts a new first-page snapshot on filter, sort, page-size changes and active refresh', async () => {
    let generated = 0
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/page') return ok({})
      const runtime = req.params.state === 'online' || ['online', 'connections', 'ips', 'speed'].includes(String(req.params.sort))
      if (runtime) {
        const requested = typeof req.params.runtimeSnapshot === 'string' ? req.params.runtimeSnapshot : ''
        if (requested) return ok(pageResponse([row(generated)], { total: 80, runtimeSnapshot: requested, sampledAt: 1000 + generated }))
        generated++
        return ok(pageResponse([row(generated)], { total: 80, runtimeSnapshot: `snap-${generated}`, sampledAt: 1000 + generated }))
      }
      return ok(pageResponse([row(generated)], { total: 80, sampledAt: 999 }))
    })
    const page = useClientPage()
    await page.setSort('ips', 'asc')
    expect(page.runtimeSnapshot.value).toBe('snap-1')
    await page.goToPage(2)
    expect(transport.find('GET', 'api/clients/page').at(-1)?.params).toMatchObject({ page: 2, runtimeSnapshot: 'snap-1' })

    await page.setPageSize(25)
    let last = transport.find('GET', 'api/clients/page').at(-1)!
    expect(last.params).toMatchObject({ limit: 25, sort: 'ips', order: 'asc' })
    expect(last.params.page ?? 1).toBe(1)
    expect('runtimeSnapshot' in last.params).toBe(false)
    expect(page.runtimeSnapshot.value).toBe('snap-2')

    await page.setSort('speed', 'desc')
    last = transport.find('GET', 'api/clients/page').at(-1)!
    expect(last.params).toMatchObject({ sort: 'speed', order: 'desc' })
    expect(last.params.page ?? 1).toBe(1)
    expect('runtimeSnapshot' in last.params).toBe(false)
    expect(page.runtimeSnapshot.value).toBe('snap-3')

    await page.applyFilter({ state: 'online' })
    last = transport.find('GET', 'api/clients/page').at(-1)!
    expect(last.params.state).toBe('online')
    expect(last.params.page ?? 1).toBe(1)
    expect('runtimeSnapshot' in last.params).toBe(false)
    expect(page.runtimeSnapshot.value).toBe('snap-4')

    await page.goToPage(2)
    expect(transport.find('GET', 'api/clients/page').at(-1)?.params.runtimeSnapshot).toBe('snap-4')
    await page.refreshPage()
    last = transport.find('GET', 'api/clients/page').at(-1)!
    expect(last.params.page ?? 1).toBe(1)
    expect('runtimeSnapshot' in last.params).toBe(false)
    expect(page.runtimeSnapshot.value).toBe('snap-5')

    await page.applyFilter({ state: 'all' })
    await page.setSort('name', 'asc')
    last = transport.find('GET', 'api/clients/page').at(-1)!
    expect(last.params).toMatchObject({ sort: 'name', order: 'asc' })
    expect(last.params.page ?? 1).toBe(1)
    expect('runtimeSnapshot' in last.params).toBe(false)
    expect(page.runtimeSnapshot.value).toBe('')
    expect(page.errorCode.value).toBe('')
    page.stop()
  })

  it('prompts refresh on RUNTIME_SNAPSHOT_STALE without raw detail, implicit reselect or retry', async () => {
    let stale = true
    let firstRuntime = true
    const secret = 'runtime snapshot Bearer secret-token /api/clients/page'
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/page') return ok({})
      if (req.params.page === 2 && stale) {
        return fail(secret, { code: 'RUNTIME_SNAPSHOT_STALE', message: secret, raw: { secret } }, 200)
      }
      if (req.params.page === 2) {
        return ok(pageResponse([row(2)], { total: 60, runtimeSnapshot: 'snap-new', sampledAt: 2222 }))
      }
      if (req.params.runtimeSnapshot === 'snap-1') {
        return ok(pageResponse([row(1)], { total: 60, runtimeSnapshot: 'snap-1', sampledAt: 1111 }))
      }
      if (firstRuntime) {
        firstRuntime = false
        return ok(pageResponse([row(1)], { total: 60, runtimeSnapshot: 'snap-1', sampledAt: 1111 }))
      }
      return ok(pageResponse([row(1)], { total: 60, runtimeSnapshot: 'snap-new', sampledAt: 3333 }))
    })
    const page = useClientPage()
    await page.setSort('online', 'asc')
    expect(page.runtimeSnapshot.value).toBe('snap-1')
    const failed = await page.goToPage(2)
    expect(failed.ok).toBe(false)
    expect(failed.detail?.code).toBe('RUNTIME_SNAPSHOT_STALE')
    expect(failed.detail?.raw).toBeNull()
    expect(failed.detail?.message).toBe(i18n.global.t('client.runtimeSnapshotStale'))
    expect(JSON.stringify(failed)).not.toContain('secret-token')
    expect(page.page.value).toBe(1)
    expect(page.items.value.map(r => r.id)).toEqual([1])
    expect(page.runtimeSnapshot.value).toBe('')
    expect(page.errorCode.value).toBe('RUNTIME_SNAPSHOT_STALE')
    expect(page.error.value).toBe(i18n.global.t('client.runtimeSnapshotStale'))
    expect(vi.mocked(push.error).mock.calls.some(call => JSON.stringify(call).includes(i18n.global.t('client.runtimeSnapshotStale')))).toBe(true)
    await Promise.resolve()
    expect(transport.find('GET', 'api/clients/page')).toHaveLength(2)
    expect(transport.find('POST', 'api/clients/selection')).toHaveLength(0)

    stale = false
    const refreshed = await page.refreshPage()
    expect(refreshed.ok).toBe(true)
    const last = transport.find('GET', 'api/clients/page').at(-1)!
    expect(last.params.page ?? 1).toBe(1)
    expect('runtimeSnapshot' in last.params).toBe(false)
    expect(page.runtimeSnapshot.value).toBe('snap-new')
    expect(page.errorCode.value).toBe('')
    expect(page.error.value).toBe('')
    expect(page.items.value.map(r => r.id)).toEqual([1])
    page.stop()
  })

  it('blocks cross-page actions on an old service without runtimeSnapshot and keeps static queries compatible', async () => {
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/page') return ok({})
      if (req.params.sort === 'online') {
        return ok(pageResponse([row(1)], { total: 60, sampledAt: 1111 }))
      }
      if (req.params.page === 2) return ok(pageResponse([row(2)], { sampledAt: 2222 }))
      return ok(pageResponse([row(1)], { sampledAt: 1000 }))
    })
    const page = useClientPage()
    const loaded = await page.setSort('online', 'asc')
    expect(loaded.ok).toBe(true)
    expect(page.items.value.map(r => r.id)).toEqual([1])
    expect(page.runtimeSnapshot.value).toBe('')
    expect(page.errorCode.value).toBe('RUNTIME_SNAPSHOT_STALE')
    expect(page.error.value).toBe(i18n.global.t('client.runtimeSnapshotStale'))

    const paging = await page.goToPage(2)
    expect(paging.ok).toBe(false)
    expect(paging.detail?.code).toBe('RUNTIME_SNAPSHOT_STALE')
    expect(transport.find('GET', 'api/clients/page')).toHaveLength(1)
    expect(page.page.value).toBe(1)

    const frozen = await page.freezeFilterSnapshot()
    expect(frozen.ok).toBe(false)
    expect(frozen.detail?.code).toBe('RUNTIME_SNAPSHOT_STALE')
    expect(transport.find('POST', 'api/clients/selection')).toHaveLength(0)
    expect(transport.requests.some(r => r.method === 'POST' && r.url === 'api/clients/batch')).toBe(false)

    // Static queries still work and static selection still sends only filter.
    transport.setHandler((req) => {
      if (req.url === 'api/clients/selection') return ok(snapshot('sel-static', 2))
      if (req.url !== 'api/clients/page') return ok({})
      if (req.params.page === 2) return ok(pageResponse([row(2)], { sampledAt: 2222 }))
      return ok(pageResponse([row(1)], { sampledAt: 1000 }))
    })
    const staticResult = await page.setSort('name', 'asc')
    expect(staticResult.ok).toBe(true)
    expect(page.errorCode.value).toBe('')
    const staticPaging = await page.goToPage(2)
    expect(staticPaging.ok).toBe(true)
    expect(transport.find('GET', 'api/clients/page').at(-1)?.params.page).toBe(2)
    expect('runtimeSnapshot' in transport.find('GET', 'api/clients/page').at(-1)!.params).toBe(false)
    const staticFrozen = await page.freezeFilterSnapshot()
    expect(staticFrozen.ok).toBe(true)
    expect(transport.find('POST', 'api/clients/selection').at(-1)?.data).toEqual({ filter: {} })
    page.stop()
  })

  it('freezes runtime selections with top-level runtimeSnapshot, keeps excludes, and isolates frozen selections from new queries and stale errors', async () => {
    let stalePage2 = false
    transport.setHandler((req) => {
      if (req.url === 'api/clients/selection') return ok(snapshot('sel-runtime', 10))
      if (req.url === 'api/clients/batch') return ok({ matched: 8, changed: 8, apply: { state: 'applied' } })
      if (req.url !== 'api/clients/page') return ok({})
      if (req.params.page === 2 && stalePage2) {
        return fail('stale secret', { code: 'RUNTIME_SNAPSHOT_STALE', message: 'stale secret' }, 200)
      }
      if (req.params.sort === 'online') {
        return ok(pageResponse([row(1)], { total: 10, runtimeSnapshot: 'snap-a', sampledAt: 100 }))
      }
      if (req.params.page === 2) return ok(pageResponse([row(2)], { total: 60, runtimeSnapshot: 'snap-a', sampledAt: 100 }))
      return ok(pageResponse([row(1)], { total: 10, sampledAt: 50 }))
    })
    const page = useClientPage()
    await page.setSort('online', 'asc')
    const frozen = await page.freezeFilterSnapshot()
    expect(frozen.ok).toBe(true)
    const selection = transport.find('POST', 'api/clients/selection')
    expect(selection).toHaveLength(1)
    expect(selection[0].data).toEqual({ filter: {}, runtimeSnapshot: 'snap-a' })
    expect(page.snapshot.value?.selectionId).toBe('sel-runtime')
    page.setExcludeIds([2, 5])
    expect(page.targetInfo()).toMatchObject({ count: 8, target: { selectionId: 'sel-runtime', excludeIds: [2, 5] } })

    // A new static query leaves the frozen selection and excludes intact.
    await page.setSort('name', 'asc')
    expect(page.snapshot.value?.selectionId).toBe('sel-runtime')
    expect(page.excludeIds.value).toEqual([2, 5])
    expect(page.targetInfo()?.count).toBe(8)

    // Runtime paging stale error also leaves the frozen selection intact and does not rewrite the selection.
    await page.setSort('online', 'asc')
    stalePage2 = true
    const failed = await page.goToPage(2)
    expect(failed.ok).toBe(false)
    expect(page.snapshot.value?.selectionId).toBe('sel-runtime')
    expect(page.excludeIds.value).toEqual([2, 5])
    expect(page.targetInfo()?.count).toBe(8)
    expect(transport.find('POST', 'api/clients/selection')).toHaveLength(1)
    expect(transport.find('POST', 'api/clients/batch')).toHaveLength(0)
    page.stop()
  })

  it('prompts refresh when selection itself returns RUNTIME_SNAPSHOT_STALE without fallback or clearing the frozen selection', async () => {
    let selectionCalls = 0
    transport.setHandler((req) => {
      if (req.url === 'api/clients/selection') {
        selectionCalls++
        if (selectionCalls === 1) return ok(snapshot('sel-old', 4))
        return fail('selection stale secret', { code: 'RUNTIME_SNAPSHOT_STALE', message: 'selection stale secret' }, 200)
      }
      if (req.url === 'api/clients/page') {
        return ok(pageResponse([row(1)], { total: 10, sampledAt: 100, runtimeSnapshot: 'snap-sel' }))
      }
      return ok({})
    })
    const page = useClientPage()
    await page.setSort('connections', 'desc')
    await page.freezeFilterSnapshot()
    page.setExcludeIds([2])
    const failed = await page.freezeFilterSnapshot()
    expect(failed.ok).toBe(false)
    expect(failed.detail?.code).toBe('RUNTIME_SNAPSHOT_STALE')
    expect(failed.detail?.message).toBe(i18n.global.t('client.runtimeSnapshotStale'))
    expect(failed.detail?.raw).toBeNull()
    expect(JSON.stringify(failed)).not.toContain('selection stale secret')
    expect(page.errorCode.value).toBe('RUNTIME_SNAPSHOT_STALE')
    expect(page.snapshot.value?.selectionId).toBe('sel-old')
    expect(page.excludeIds.value).toEqual([2])
    const calls = transport.find('POST', 'api/clients/selection')
    expect(calls).toHaveLength(2)
    expect(calls[1].data).toEqual({ filter: {}, runtimeSnapshot: 'snap-sel' })
    expect(page.runtimeSnapshot.value).toBe('')
    expect(page.runtimeSnapshotStale.value).toBe(true)
    const noFallback = await page.freezeFilterSnapshot()
    expect(noFallback.ok).toBe(false)
    expect(transport.find('POST', 'api/clients/selection')).toHaveLength(2)
    expect(page.snapshot.value?.selectionId).toBe('sel-old')
    page.stop()
  })

  it('discards late selection responses after a query change or runtime stale invalidation', async () => {
    const selectionResolvers: Array<(reply: TransportReply) => void> = []
    transport.setHandler((req) => {
      if (req.url === 'api/clients/selection') {
        return new Promise<TransportReply>(resolve => { selectionResolvers.push(resolve) })
      }
      if (req.url !== 'api/clients/page') return ok({})
      if (req.params.sort === 'online') {
        return ok(pageResponse([row(1)], { total: 10, runtimeSnapshot: 'snap-old', sampledAt: 100 }))
      }
      return ok(pageResponse([row(2)], { sampledAt: 200 }))
    })
    const page = useClientPage()
    await page.setSort('online', 'asc')
    const pending = page.freezeFilterSnapshot()
    await vi.waitFor(() => expect(selectionResolvers).toHaveLength(1))
    await page.setSort('name', 'asc')
    selectionResolvers[0](ok(snapshot('sel-late', 99)))
    const late = await pending
    expect(late.stale).toBe(true)
    expect(page.snapshot.value).toBeNull()
    expect(page.selectedIds.value).toEqual([])
    page.stop()

    // Existing frozen selection remains untouched when an invalidated selection response arrives late.
    transport.reset()
    const resolvers2: Array<(reply: TransportReply) => void> = []
    let selectionCalls = 0
    transport.setHandler((req) => {
      if (req.url === 'api/clients/selection') {
        selectionCalls++
        if (selectionCalls === 1) return ok(snapshot('sel-existing', 4))
        return new Promise<TransportReply>(resolve => { resolvers2.push(resolve) })
      }
      if (req.url === 'api/clients/page') return ok(pageResponse([row(1)], { sampledAt: 300 }))
      return ok({})
    })
    const page2 = useClientPage()
    await page2.loadPage()
    await page2.freezeFilterSnapshot()
    page2.setExcludeIds([3])
    const pending2 = page2.freezeFilterSnapshot()
    await vi.waitFor(() => expect(resolvers2).toHaveLength(1))
    await page2.setSort('name', 'desc')
    resolvers2[0](ok(snapshot('sel-late2', 88)))
    await pending2
    expect(page2.snapshot.value?.selectionId).toBe('sel-existing')
    expect(page2.excludeIds.value).toEqual([3])
    page2.stop()
  })

  it('does not let current-page runtime polling change order, membership or runtimeSnapshot', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') {
        return ok(pageResponse([row(30), row(10)], { total: 2, sampledAt: 1000, runtimeSnapshot: 'snap-poll' }))
      }
      if (req.url === 'api/clients/runtime') {
        return ok({
          sampledAt: 2000,
          items: [
            { id: 10, runtime: { online: true, connections: 7, ips: 2, upBps: 10, downBps: 20 }, up: 1, down: 2, totalUp: 3, totalDown: 4, onlineAt: 5 },
            { id: 30, runtime: { online: true, connections: 1, ips: 1, upBps: 1, downBps: 2 }, up: 6, down: 7, totalUp: 8, totalDown: 9, onlineAt: 10 },
          ],
        })
      }
      return ok({})
    })
    const page = useClientPage()
    await page.setSort('online', 'asc')
    expect(page.items.value.map(r => r.id)).toEqual([30, 10])
    const refreshed = await page.refreshRuntime()
    expect(refreshed.ok).toBe(true)
    expect(transport.find('POST', 'api/clients/runtime')).toHaveLength(1)
    expect(transport.find('POST', 'api/clients/runtime')[0].data).toEqual({ ids: [30, 10] })
    expect(page.items.value.map(r => r.id)).toEqual([30, 10])
    expect(page.items.value.map(r => r.runtime?.connections)).toEqual([1, 7])
    expect(page.runtimeSnapshot.value).toBe('snap-poll')
    expect(page.page.value).toBe(1)
    expect(transport.find('GET', 'api/clients/page')).toHaveLength(1)
    page.stop()
  })
})

describe('runtime snapshot active refresh recovery', () => {
  it('restores deep page rows, dual times, token and frozen selection when refresh fails, then recovers to a new first page', async () => {
    let failRefresh = false
    let fresh = false
    transport.setHandler((req) => {
      if (req.url === 'api/clients/selection') return ok(snapshot('sel-refresh', 60))
      if (req.url !== 'api/clients/page') return ok({})
      if (req.params.page === 2) {
        return ok(pageResponse([
          row(21, { runtime: { online: true, connections: 4, ips: 1, upBps: 1, downBps: 2 } }),
          row(22, { runtime: { online: true, connections: 5, ips: 1, upBps: 1, downBps: 2 } }),
        ], { total: 60, sampledAt: 2222, runtimeSnapshot: 'snap-1' }))
      }
      if (failRefresh) return fail('gateway Bearer secret-token', { code: 'UPSTREAM', message: 'gateway Bearer secret-token' }, 503)
      if (fresh) return ok(pageResponse([row(31)], { total: 60, sampledAt: 3333, runtimeSnapshot: 'snap-2' }))
      return ok(pageResponse([row(1)], { total: 60, sampledAt: 1111, runtimeSnapshot: 'snap-1' }))
    })
    const page = useClientPage()
    await page.setSort('online', 'asc')
    await page.freezeFilterSnapshot()
    page.setExcludeIds([2, 5])
    await page.goToPage(2)
    expect(page.page.value).toBe(2)
    expect(page.items.value.map(r => r.id)).toEqual([21, 22])
    expect(page.sampledAt.value).toBe(2222)
    expect(page.runtimeSampledAt.value).toBe(2222)
    expect(page.runtimeSnapshot.value).toBe('snap-1')

    failRefresh = true
    const failed = await page.refreshPage()
    expect(failed.ok).toBe(false)
    expect(page.page.value).toBe(2)
    expect(page.items.value.map(r => r.id)).toEqual([21, 22])
    expect(page.items.value[0].runtime?.connections).toBe(4)
    expect(page.total.value).toBe(60)
    expect(page.sampledAt.value).toBe(2222)
    expect(page.runtimeSampledAt.value).toBe(2222)
    expect(page.runtimeSnapshot.value).toBe('snap-1')
    expect(page.runtimeSnapshotStale.value).toBe(false)
    expect(page.snapshot.value?.selectionId).toBe('sel-refresh')
    expect(page.excludeIds.value).toEqual([2, 5])
    expect(page.targetInfo()).toMatchObject({ count: 58, target: { selectionId: 'sel-refresh', excludeIds: [2, 5] } })
    expect(page.errorCode.value).toBe('UPSTREAM')
    expect(transport.find('GET', 'api/clients/page').at(-1)?.params).toMatchObject({ sort: 'online', order: 'asc' })
    expect(transport.find('GET', 'api/clients/page').at(-1)?.params.page ?? 1).toBe(1)
    expect('runtimeSnapshot' in transport.find('GET', 'api/clients/page').at(-1)!.params).toBe(false)
    expect(transport.find('POST', 'api/clients/selection')).toHaveLength(1)
    expect(transport.find('POST', 'api/clients/batch')).toHaveLength(0)

    failRefresh = false
    fresh = true
    const recovered = await page.refreshPage()
    expect(recovered.ok).toBe(true)
    expect(page.page.value).toBe(1)
    expect(page.items.value.map(r => r.id)).toEqual([31])
    expect(page.sampledAt.value).toBe(3333)
    expect(page.runtimeSampledAt.value).toBe(3333)
    expect(page.runtimeSnapshot.value).toBe('snap-2')
    expect(page.runtimeSnapshotStale.value).toBe(false)
    expect(page.snapshot.value?.selectionId).toBe('sel-refresh')
    expect(page.excludeIds.value).toEqual([2, 5])
    expect(page.errorCode.value).toBe('')
    expect(page.error.value).toBe('')
    page.stop()
  })

  it('ignores old in-flight runtime polling during and after refresh success or restored failure', async () => {
    const pollResolvers: Array<(reply: TransportReply) => void> = []
    let failRefresh = false
    transport.setHandler((req) => {
      if (req.url === 'api/clients/runtime') {
        return new Promise<TransportReply>(resolve => { pollResolvers.push(resolve) })
      }
      if (req.url !== 'api/clients/page') return ok({})
      if (req.params.page === 2) {
        return ok(pageResponse([row(21, { runtime: { online: true, connections: 4, ips: 1, upBps: 1, downBps: 2 } })], {
          total: 60,
          sampledAt: 2222,
          runtimeSnapshot: 'snap-1',
        }))
      }
      if (failRefresh) return fail('refresh down', { code: 'UPSTREAM' }, 503)
      if (req.params.runtimeSnapshot === 'snap-1') {
        return ok(pageResponse([row(1)], { total: 60, sampledAt: 1111, runtimeSnapshot: 'snap-1' }))
      }
      if (transport.find('GET', 'api/clients/page').length > 2) {
        return ok(pageResponse([row(31, { runtime: { online: true, connections: 1, ips: 1, upBps: 1, downBps: 2 } })], {
          total: 60,
          sampledAt: 3333,
          runtimeSnapshot: 'snap-2',
        }))
      }
      return ok(pageResponse([row(1)], { total: 60, sampledAt: 1111, runtimeSnapshot: 'snap-1' }))
    })
    const page = useClientPage()
    await page.setSort('online', 'asc')
    await page.goToPage(2)
    expect(page.items.value.map(r => r.id)).toEqual([21])
    expect(page.runtimeSampledAt.value).toBe(2222)

    const oldPoll = page.refreshRuntime()
    await vi.waitFor(() => expect(pollResolvers).toHaveLength(1))
    failRefresh = true
    const failedRefresh = page.refreshPage()
    await vi.waitFor(() => expect(transport.find('GET', 'api/clients/page').length).toBe(3))
    pollResolvers[0](ok({
      sampledAt: 9999,
      items: [
        { id: 21, runtime: { online: true, connections: 99, ips: 9, upBps: 9, downBps: 9 }, up: 99, down: 99, totalUp: 99, totalDown: 99, onlineAt: 99 },
        { id: 1, runtime: { online: true, connections: 99, ips: 9, upBps: 9, downBps: 9 }, up: 99, down: 99, totalUp: 99, totalDown: 99, onlineAt: 99 },
      ],
    }))
    await oldPoll
    const failed = await failedRefresh
    expect(failed.ok).toBe(false)
    expect(page.page.value).toBe(2)
    expect(page.items.value.map(r => r.id)).toEqual([21])
    expect(page.items.value[0].runtime?.connections).toBe(4)
    expect(page.sampledAt.value).toBe(2222)
    expect(page.runtimeSampledAt.value).toBe(2222)
    expect(page.runtimeSnapshot.value).toBe('snap-1')

    // Old poll from before the failed refresh stays stale even after state restore.
    expect(page.items.value[0].runtime?.connections).toBe(4)
    expect(page.runtimeSampledAt.value).toBe(2222)

    failRefresh = false
    const poll2 = page.refreshRuntime()
    await vi.waitFor(() => expect(pollResolvers).toHaveLength(2))
    const refreshed = await page.refreshPage()
    expect(refreshed.ok).toBe(true)
    expect(page.page.value).toBe(1)
    expect(page.items.value.map(r => r.id)).toEqual([31])
    expect(page.sampledAt.value).toBe(3333)
    expect(page.runtimeSampledAt.value).toBe(3333)
    expect(page.runtimeSnapshot.value).toBe('snap-2')
    pollResolvers[1](ok({
      sampledAt: 7777,
      items: [{ id: 31, runtime: { online: true, connections: 77, ips: 7, upBps: 7, downBps: 7 }, up: 77, down: 77, totalUp: 77, totalDown: 77, onlineAt: 77 }],
    }))
    await poll2
    expect(page.items.value[0].runtime?.connections).toBe(1)
    expect(page.runtimeSampledAt.value).toBe(3333)
    expect(page.runtimeSnapshot.value).toBe('snap-2')
    page.stop()
  })

  it('maps RUNTIME_SNAPSHOT_LIMIT to a fixed refresh prompt and restores state on failed refresh', async () => {
    let limitFailure = false
    let fresh = false
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/page') return ok({})
      if (req.params.page === 2) {
        return ok(pageResponse([row(2)], { total: 60, sampledAt: 2222, runtimeSnapshot: 'snap-1' }))
      }
      if (limitFailure) return fail('capacity secret detail', { code: 'RUNTIME_SNAPSHOT_LIMIT', message: 'capacity secret detail' }, 503)
      if (fresh) return ok(pageResponse([row(3)], { total: 60, sampledAt: 3333, runtimeSnapshot: 'snap-2' }))
      return ok(pageResponse([row(1)], { total: 60, sampledAt: 1111, runtimeSnapshot: 'snap-1' }))
    })
    const page = useClientPage()
    await page.setSort('online', 'asc')
    await page.goToPage(2)
    limitFailure = true
    const failed = await page.refreshPage()
    expect(failed.ok).toBe(false)
    expect(failed.detail?.code).toBe('RUNTIME_SNAPSHOT_LIMIT')
    expect(failed.detail?.message).toBe(i18n.global.t('client.runtimeSnapshotLimit'))
    expect(failed.detail?.raw).toBeNull()
    expect(JSON.stringify(failed)).not.toContain('capacity secret detail')
    expect(page.page.value).toBe(2)
    expect(page.items.value.map(r => r.id)).toEqual([2])
    expect(page.runtimeSnapshot.value).toBe('snap-1')
    expect(page.runtimeSnapshotStale.value).toBe(false)
    expect(page.errorCode.value).toBe('RUNTIME_SNAPSHOT_LIMIT')
    expect(page.error.value).toBe(i18n.global.t('client.runtimeSnapshotLimit'))

    limitFailure = false
    fresh = true
    const recovered = await page.refreshPage()
    expect(recovered.ok).toBe(true)
    expect(page.page.value).toBe(1)
    expect(page.items.value.map(r => r.id)).toEqual([3])
    expect(page.runtimeSnapshot.value).toBe('snap-2')
    expect(page.errorCode.value).toBe('')
    page.stop()
  })
})
