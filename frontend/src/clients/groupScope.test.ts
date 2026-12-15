import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { mount, flushPromises } from '@vue/test-utils'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import ClientEditBulk from '@/layouts/modals/ClientEditBulk.vue'
import { installTransport, ok, fail, type TestTransport } from './testTransport'
import { buildClientFilter, buildClientPageParams } from './api'
import { useClientPage } from './useClientPage'
import type { ClientFilter, ClientPageRow, ClientSelection } from '@/types/clients'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

let transport: TestTransport
let wrapper: ReturnType<typeof mount> | null = null

const row = (id: number): ClientPageRow => ({
  id, enable: true, name: `c-${id}`, inbounds: [], volume: 0, expiry: 0,
  up: 0, down: 0, desc: '', group: '', remark: '', runtime: null,
})
const pageResponse = (items: ClientPageRow[]) => ({
  items, total: items.length, nextCursor: '', sampledAt: 1,
  counts: { expired: 0, expiring: 0, quota: 0 },
})

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  transport = installTransport((req) => {
    if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
    if (req.url === 'api/clients/selection') return ok({ selectionId: 'sel', count: 1, expiresAt: Math.floor(Date.now() / 1000) + 300 })
    if (req.url === 'api/clients/batch') return ok({ matched: 1, changed: 1, apply: { state: 'applied' } })
    if (req.url === 'api/clients/page') return ok(pageResponse([]))
    return ok({})
  })
})
afterEach(() => {
  wrapper?.unmount(); wrapper = null
  transport.restore()
})

describe('group scope filter semantics (failing regression)', () => {
  it('keeps ungrouped empty string and literal dash instead of dropping them to all', () => {
    expect(buildClientFilter({ group: '' })).toEqual({ group: '' })
    expect(buildClientFilter({ group: '-' })).toEqual({ group: '-' })
    expect(buildClientFilter({})).toEqual({})
    expect(buildClientFilter({ group: undefined })).toEqual({})
  })

  it('passes exact groups arrays and rejects invalid groups instead of all-select', () => {
    expect(buildClientFilter({ groups: ['g1', 'g2'] })).toEqual({ groups: ['g1', 'g2'] })
    expect(buildClientFilter({ groups: ['', '-', 'a,b'] })).toEqual({ groups: ['', '-', 'a,b'] })
    for (const invalid of [
      { groups: [] },
      { groups: null },
      { groups: ['a', 1] },
      { groups: ['a', 'a'] },
      { group: 'g1', groups: ['g2'] },
      { group: '', groups: ['g2'] },
    ]) {
      expect(() => buildClientFilter(invalid as unknown as ClientFilter), JSON.stringify(invalid)).toThrow()
    }
  })

  it('page query rejects groups (selection-only) and keeps group empty value in request params', async () => {
    expect(() => buildClientPageParams({ limit: 50, groups: ['g1'] } as any)).toThrow()
    expect(buildClientPageParams({ limit: 50, group: '' })).toMatchObject({ group: '' })
    expect(buildClientPageParams({ limit: 50, group: '-' })).toMatchObject({ group: '-' })
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') return ok(pageResponse([row(1)]))
      return ok({})
    })
    const page = useClientPage()
    await page.applyFilter({ group: '' })
    expect(transport.find('GET', 'api/clients/page').at(-1)?.params.group).toBe('')
    await page.applyFilter({ group: '-' })
    expect(transport.find('GET', 'api/clients/page').at(-1)?.params.group).toBe('-')
    await page.applyFilter({ group: null })
    expect('group' in (transport.find('GET', 'api/clients/page').at(-1)?.params ?? {})).toBe(false)
    page.stop()
  })

  it('freezes ungrouped/literal groups consistently and clears old selection on filter change failure rollback', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/selection') {
        return ok({ selectionId: 'sel-g', count: 2, expiresAt: Math.floor(Date.now() / 1000) + 300 })
      }
      if (req.url === 'api/clients/page') return ok(pageResponse([row(1)]))
      return ok({})
    })
    const page = useClientPage()
    await page.applyFilter({ group: '' })
    await page.freezeFilterSnapshot()
    expect(transport.find('POST', 'api/clients/selection').at(-1)?.data).toEqual({ filter: { group: '' } })
    await page.applyFilter({ group: '-' })
    await page.freezeFilterSnapshot()
    expect(transport.find('POST', 'api/clients/selection').at(-1)?.data).toEqual({ filter: { group: '-' } })
    page.stop()
  })

  it('late freeze from slow A never attaches to fast B or after clear/unmount', async () => {
    const selectionResolvers: Array<(value: any) => void> = []
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') return ok(pageResponse([row(1)]))
      if (req.url === 'api/clients/selection') {
        return new Promise(resolve => { selectionResolvers.push(resolve) })
      }
      return ok({})
    })
    const page = useClientPage()
    await page.setSearch('A')
    const pA = page.freezeFilterSnapshot()
    await vi.waitFor(() => expect(selectionResolvers).toHaveLength(1))
    await page.setSearch('B')
    const pB = page.freezeFilterSnapshot()
    await vi.waitFor(() => expect(selectionResolvers).toHaveLength(2))
    selectionResolvers[1](ok({ selectionId: 'sel-B', count: 2, expiresAt: Math.floor(Date.now() / 1000) + 300 }))
    await pB
    selectionResolvers[0](ok({ selectionId: 'sel-A', count: 100, expiresAt: Math.floor(Date.now() / 1000) + 300 }))
    await pA
    expect(page.snapshot.value?.selectionId).toBe('sel-B')
    expect(page.snapshot.value?.count).toBe(2)

    // Clearing while a freeze is pending must not attach the late answer.
    page.clearSnapshot()
    const pClear = page.freezeFilterSnapshot()
    await vi.waitFor(() => expect(selectionResolvers).toHaveLength(3))
    await page.clearFilter()
    selectionResolvers[2](ok({ selectionId: 'sel-late', count: 99, expiresAt: Math.floor(Date.now() / 1000) + 300 }))
    await pClear
    expect(page.snapshot.value).toBeNull()

    // Unmounted page must ignore a late freeze response.
    const pStop = page.freezeFilterSnapshot()
    await vi.waitFor(() => expect(selectionResolvers).toHaveLength(4))
    page.stop()
    selectionResolvers[3](ok({ selectionId: 'sel-stopped', count: 9, expiresAt: Math.floor(Date.now() / 1000) + 300 }))
    await pStop
    expect(page.snapshot.value).toBeNull()
    page.stop()
  })

  it('restores page size and persisted setting when page-size change fails', async () => {
    localStorage.setItem('items-per-page', '10')
    transport.setHandler((req) => {
      if (req.url === 'api/clients/page') {
        if (req.params.limit === 25) return fail('unavailable', { code: 'DEPENDENCY_UNAVAILABLE' }, 503)
        return ok(pageResponse([row(1)]))
      }
      return ok({})
    })
    const page = useClientPage()
    expect(page.limit.value).toBe(10)
    await page.loadPage()
    const result = await page.setPageSize(25)
    expect(result.ok).toBe(false)
    expect(page.limit.value).toBe(10)
    expect(localStorage.getItem('items-per-page')).toBe('10')
    page.stop()
  })

  it('ClientEditBulk groups mode freezes once with exact groups and ignores late all snapshot after switching', async () => {
    const resolvers: Array<(value: any) => void> = []
    transport.setHandler((req) => {
      if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
      if (req.url === 'api/clients/selection') {
        return new Promise(resolve => { resolvers.push(resolve) })
      }
      if (req.url === 'api/clients/batch') return ok({ matched: 2, changed: 2, apply: { state: 'applied' } })
      return ok({})
    })
    wrapper = mount(ClientEditBulk, {
      props: { visible: false, selectedIds: [], filter: { group: '' }, snapshot: null, excludeIds: [] },
      global: { plugins: [antd, i18n] },
    })
    await wrapper.setProps({ visible: true })
    await flushPromises()
    const vm = wrapper.vm as unknown as Record<string, any>

    // Switch all -> snapshot quickly; late all response must not be attached.
    vm.targetMode = 'all'
    const pendingAll = vm.freezeTargetSnapshot()
    await vi.waitFor(() => expect(resolvers).toHaveLength(1))
    vm.targetMode = 'snapshot'
    const pendingSnapshot = vm.freezeTargetSnapshot()
    await vi.waitFor(() => expect(resolvers).toHaveLength(2))
    resolvers[1](ok({ selectionId: 'sel-filter', count: 7, expiresAt: Math.floor(Date.now() / 1000) + 300 }))
    await pendingSnapshot
    resolvers[0](ok({ selectionId: 'sel-all', count: 100000, expiresAt: Math.floor(Date.now() / 1000) + 300 }))
    await pendingAll
    await flushPromises()
    expect(vm.activeSnapshot?.selectionId).toBe('sel-filter')
    expect(vm.targetCount).toBe(7)

    // Groups target selection supports exact empty/literal dash and one snapshot + one batch.
    transport.reset()
    transport.setHandler((req) => {
      if (req.url === 'api/clients/options') return ok({ items: [], nextCursor: '' })
      if (req.url === 'api/clients/selection') {
        return ok({ selectionId: 'sel-groups', count: 50000, expiresAt: Math.floor(Date.now() / 1000) + 300 })
      }
      if (req.url === 'api/clients/batch') return ok({ matched: 49999, changed: 49999, apply: { state: 'applied' } })
      return ok({})
    })
    vm.targetMode = 'groups'
    vm.selectedGroups = ['', '-', 'a,b']
    await vm.freezeTargetSnapshot()
    vm.excludeIdsLocal = [4]
    expect(vm.targetCount).toBe(49999)
    vm.actionMode = 'delete_bulk'
    await vm.saveChanges()
    await flushPromises()
    expect(transport.find('POST', 'api/clients/selection')).toHaveLength(1)
    expect(transport.find('POST', 'api/clients/selection')[0].data).toEqual({ filter: { groups: ['', '-', 'a,b'] } })
    expect(transport.find('POST', 'api/clients/batch')[0].data).toEqual({
      target: { selectionId: 'sel-groups', excludeIds: [4] }, action: 'delete', params: {},
    })
  })
})
