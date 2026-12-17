import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { installTransport, ok, type TestTransport } from './testTransport'
import { useRemoteOptions } from './useRemoteOptions'

let transport: TestTransport
beforeEach(() => {
  transport = installTransport(() => ok({ items: [], nextCursor: '' }))
})
afterEach(() => { transport.restore() })

const page = (ids: number[], nextCursor = '') => ok({
  items: ids.map(id => ({ value: id, label: `in-${id}` })),
  nextCursor,
})

describe('useRemoteOptions bounded paging', () => {
  it('loads more pages with the opaque cursor and preserves order without duplicates', async () => {
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/options') return ok({})
      if (req.params.cursor === 'c2') return page([101, 102, 103], '')
      return page(Array.from({ length: 100 }, (_, i) => i + 1), 'c2')
    })
    const remote = useRemoteOptions('inbound', 0, 100)
    await remote.searchNow('')
    expect(remote.options.value.map(o => o.value)).toHaveLength(100)
    expect(transport.requests[0].params.cursor).toBeUndefined()
    expect(remote.nextCursor.value).toBe('c2')
    await remote.loadMore()
    expect(transport.requests[1].params.cursor).toBe('c2')
    expect(remote.options.value.map(o => o.value)).toEqual([...Array.from({ length: 100 }, (_, i) => i + 1), 101, 102, 103])
    expect(remote.nextCursor.value).toBe('')
    await remote.loadMore()
    expect(transport.requests).toHaveLength(2)
  })

  it('keeps the current page when a later page fails and can retry it', async () => {
    let attempts = 0
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/options') return ok({})
      if (req.params.cursor === 'c2') {
        attempts++
        if (attempts === 1) return { status: 503, data: { success: false, msg: 'upstream', obj: { code: 'UPSTREAM' } } }
        return page([101], '')
      }
      return page([1, 2], 'c2')
    })
    const remote = useRemoteOptions('inbound', 0, 2)
    await remote.searchNow('')
    const failed = await remote.loadMore()
    expect(failed).toBe(false)
    expect(remote.options.value.map(o => o.value)).toEqual([1, 2])
    expect(remote.nextCursor.value).toBe('c2')
    expect(remote.error.value).toContain('upstream')
    await remote.loadMore()
    expect(remote.options.value.map(o => o.value)).toEqual([1, 2, 101])
  })

  it('discards stale pages after a newer search or query change', async () => {
    const resolvers: Array<(value: any) => void> = []
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/options') return ok({})
      if (req.params.q === 'hist') {
        return Promise.resolve(page([99], ''))
      }
      if (req.params.cursor === 'c2') {
        return new Promise(resolve => { resolvers.push(resolve) })
      }
      return page([1, 2], 'c2')
    })
    const remote = useRemoteOptions('inbound', 0, 2)
    await remote.searchNow('')
    const staleMore = remote.loadMore()
    await vi.waitFor(() => expect(resolvers).toHaveLength(1))
    await remote.searchNow('hist')
    expect(remote.options.value.map(o => o.value)).toEqual([99])
    resolvers[0](page([3, 4], ''))
    await staleMore
    expect(remote.options.value.map(o => o.value)).toEqual([99])
    expect(remote.nextCursor.value).toBe('')
  })

  it('fetchAll reads every page from an unfiltered first page and ignores echo/history', async () => {
    const all: number[][] = [[12, 10, 11], [9, 8]]
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/options') return ok({})
      if (req.params.ids === '99') return page([99], '')
      if (req.params.q === 'history') return page([77], '')
      if (req.params.q && req.params.q !== '') return page([], '')
      if (req.params.cursor === 'c2') return page(all[1], '')
      return page(all[0], 'c2')
    })
    const remote = useRemoteOptions('inbound', 0, 3)
    await remote.resolveIds([99])
    await remote.searchNow('history')
    const result = await remote.fetchAll()
    expect(result.map(o => o.value)).toEqual([12, 10, 11, 9, 8])
    const allCalls = transport.requests.filter(r => r.url === 'api/clients/options' && r.params.q === undefined && r.params.ids === undefined)
    expect(allCalls.map(r => r.params.cursor ?? '')).toEqual(['', 'c2'])
  })

  it('open loads the unfiltered first page once and restores it after a search', async () => {
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/options') return ok({})
      if (req.params.q === 'needle') return page([99], '')
      if (req.params.cursor === 'c2') return page([51], '')
      return page(Array.from({ length: 50 }, (_, i) => i + 1), 'c2')
    })
    const remote = useRemoteOptions('inbound')
    await remote.open()
    expect(transport.requests).toHaveLength(1)
    expect(transport.requests[0].params).toMatchObject({ kind: 'inbound', limit: 50 })
    expect(transport.requests[0].params.q).toBeUndefined()
    expect(transport.requests[0].params.ids).toBeUndefined()
    expect(remote.options.value).toHaveLength(50)
    await remote.open()
    expect(transport.requests).toHaveLength(1)
    await remote.loadMore()
    expect(transport.requests).toHaveLength(2)
    expect(transport.requests[1].params.cursor).toBe('c2')
    await remote.searchNow('needle')
    expect(remote.options.value.map(option => option.value)).toEqual([99])
    await remote.open()
    expect(remote.options.value).toHaveLength(50)
    expect(remote.nextCursor.value).toBe('c2')
    expect(transport.requests.at(-1)?.params.q).toBeUndefined()
  })

  it('reset discards late selected-id labels and open ignores stale default responses', async () => {
    let resolveIds: ((reply: ReturnType<typeof ok>) => void) | null = null
    let resolveFirst: ((reply: ReturnType<typeof ok>) => void) | null = null
    let defer = true
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/options') return ok({})
      if (req.params.ids) {
        if (defer) {
          return new Promise(resolve => { resolveIds = resolve as (reply: ReturnType<typeof ok>) => void })
        }
        return page([1], '')
      }
      if (defer) {
        return new Promise(resolve => { resolveFirst = resolve as (reply: ReturnType<typeof ok>) => void })
      }
      return page([2], '')
    })
    const remote = useRemoteOptions('inbound')
    const lateIds = remote.resolveIds([1])
    await vi.waitFor(() => expect(resolveIds).not.toBeNull())
    const lateOpen = remote.open()
    await vi.waitFor(() => expect(resolveFirst).not.toBeNull())
    remote.reset()
    defer = false
    resolveIds!(page([1], ''))
    resolveFirst!(page([1], ''))
    await Promise.all([lateIds, lateOpen])
    expect(remote.options.value).toEqual([])

    await remote.open()
    expect(remote.options.value.map(option => option.value)).toEqual([2])
  })

  it('fetchAll rejects on a later-page failure and reports stale cancellation', async () => {
    let calls = 0
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/options') return ok({})
      calls++
      if (req.params.cursor === 'c2') {
        return { status: 503, data: { success: false, msg: 'page 2 failed', obj: { code: 'UPSTREAM' } } }
      }
      return page([1, 2], 'c2')
    })
    const remote = useRemoteOptions('inbound', 0, 2)
    await expect(remote.fetchAll()).rejects.toThrow('page 2 failed')
    expect(calls).toBe(2)
    // Old fetchAll result must not be returned as success after cancel.
    let resolveLate: ((value: any) => void) | null = null
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/options') return ok({})
      return new Promise(resolve => { resolveLate = resolve })
    })
    const pending = remote.fetchAll()
    await vi.waitFor(() => expect(resolveLate).not.toBeNull())
    remote.cancel()
    resolveLate!(page([5], ''))
    await expect(pending).rejects.toThrow()
  })
})
