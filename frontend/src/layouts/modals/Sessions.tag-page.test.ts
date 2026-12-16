import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { Table, Tag, Tooltip } from 'ant-design-vue'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import { fail, installTransport, ok, type TestTransport, type TransportReply } from '@/clients/testTransport'
import Inbounds from '@/views/Inbounds.vue'
import Outbounds from '@/views/Outbounds.vue'
import Endpoints from '@/views/Endpoints.vue'
import Sessions from './Sessions.vue'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn(), warning: vi.fn() } }))
vi.mock('@/router', () => ({ default: { push: vi.fn() } }))
vi.mock('vue-router', async (original) => ({
  ...await original<typeof import('vue-router')>(),
  useRouter: () => ({ currentRoute: { value: { query: {} } }, push: vi.fn() }),
}))

const rawTag = '  Edge_Tag  '
const pagePath = 'api/sessions/page'
const projected = (id: number, tag = rawTag, outbound = tag) => ({
  id: String(9007199254740993n + BigInt(id)), inbound: tag, outbound, user: 'fixture-user', network: 'tcp',
  source: '192.0.2.1:1234', client: '192.0.2.1:1234', destination: `session-${id}.invalid:443`,
  domain: '', createdAt: 0, up: id, down: 0, tagSide: 'both', ruleMatched: false,
})
const page = (items: unknown[] = [projected(1)], total = items.length, nextCursor = '', sampledAt = 1700000000000) =>
  ok({ items, total, nextCursor, sampledAt })
const earlyRows = Array.from({ length: 50 }, (_, i) => projected(51 - i))
let view: VueWrapper | undefined
let transport: TestTransport
let visibility: 'hidden' | 'visible'
let savedVisibility: PropertyDescriptor | undefined

beforeEach(() => {
  vi.useFakeTimers()
  localStorage.clear()
  i18n.global.locale.value = 'en'
  setActivePinia(createPinia())
  visibility = 'visible'
  savedVisibility = Object.getOwnPropertyDescriptor(document, 'visibilityState')
  Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => visibility })
  transport = installTransport(req => { throw new Error(`unexpected ${req.method} ${req.url}`) })
})

afterEach(() => {
  view?.unmount()
  view = undefined
  document.body.innerHTML = ''
  transport.restore()
  if (savedVisibility) Object.defineProperty(document, 'visibilityState', savedVisibility)
  else Reflect.deleteProperty(document, 'visibilityState')
  vi.useRealTimers()
})

const stubs = { teleport: true, AppIcon: true, Stats: true, InboundVue: true, OutboundVue: true, EndpointVue: true }
function setVisibility(next: 'hidden' | 'visible') {
  visibility = next
  document.dispatchEvent(new Event('visibilitychange'))
}
function assertOnlyReads(...allowed: string[]) {
  expect(transport.requests.filter(req => req.method !== 'GET' || !allowed.includes(req.url))).toEqual([])
}
function button(modal: Pick<VueWrapper, 'findAll'>, label: string) {
  return modal.findAll('button').find(button => button.text() === i18n.global.t(label))!
}
async function openTag(props: Partial<InstanceType<typeof Sessions>['$props']> = {}) {
  const modal = mount(Sessions, {
    props: { visible: true, resource: 'endpoint', tag: rawTag, tagPagination: true, ...props },
    attachTo: document.body,
    global: { plugins: [antd, i18n], stubs },
  })
  view = modal
  await flushPromises()
  return modal
}
const pageReads = () => transport.find('GET', pagePath).map(req => req.params)

const callers = [
  { parent: Inbounds, resource: 'inbound', list: 'api/inbounds/page' },
  { parent: Outbounds, resource: 'outbound', list: 'api/outbounds/page' },
  { parent: Endpoints, resource: 'endpoint', list: 'api/endpoints/page' },
] as const

it.each(callers)('opens $resource from the actual parent online action with an explicit read-only page', async ({ parent, resource, list }) => {
  transport.setHandler(req => {
    if (req.url === pagePath) return page()
    if (req.url === 'api/outbounds/onlines') return ok({ online: [1] })
    if (req.url === list) return ok({
      items: [{ id: 1, tag: rawTag, type: 'socks', listen_port: 0, enabled: true, enable: true, online: true, tls_id: 0, userCount: 0, peerCount: null }],
      total: 1, totalAll: 1, types: ['socks'], nextCursor: '', revision: 'rev',
      counts: { total: 1, testable: 1, selectable: 1, filteredTestable: 1, filteredSelectable: 1 },
    })
    throw new Error(`unexpected ${req.url}`)
  })
  const parentView = mount(parent, { attachTo: document.body, global: { plugins: [antd, i18n], stubs } })
  view = parentView
  await flushPromises()
  const online = parentView.findAllComponents(Tag).find(tag => tag.text() === i18n.global.t('online'))!
  await online.trigger('click')
  await flushPromises()
  const modal = parentView.getComponent(Sessions)
  expect(modal.props('tagPagination')).toBe(true)
  expect(modal.text()).toContain('session-1.invalid:443')
  expect(modal.text()).toContain('Registration ID ↓')
  expect(modal.text()).not.toContain(i18n.global.t('sessions.closeAll'))
  expect(pageReads()).toEqual([{ resource, tag: rawTag, view: 'tag', limit: 50 }])
  expect(transport.requests.filter(req => req.url !== 'api/outbounds/onlines').every(req => req.method === 'GET' && [list, pagePath].includes(req.url))).toBe(true)
})

describe('read-only sessions page', () => {
  it('renders only the 50 server-ordered string IDs, navigates both ways and refreshes only page one', async () => {
    localStorage.setItem('sessionsAutoRefresh', 'true')
    transport.setHandler(req => req.params.cursor ? page([projected(1)], 51) : page(earlyRows, 51, 'tail'))
    const modal = await openTag()
    const table = modal.getComponent(Table)
    expect(table.props('dataSource')).toEqual(earlyRows)
    expect(table.props('pagination')).toBe(false)
    expect((table.props('columns') as { key: string; sorter?: unknown }[]).find(col => col.key === 'up')?.sorter).toBe(true)
    expect(modal.text().match(/session-51\.invalid/g)).toHaveLength(1)
    await button(modal, 'client.exportNextPage').trigger('click')
    await flushPromises()
    expect(table.props('dataSource')).toEqual([projected(1)])
    expect(button(modal, 'client.exportNextPage').attributes('disabled')).toBeDefined()
    await vi.advanceTimersByTimeAsync(10_000)
    expect(pageReads()).toEqual([{ resource: 'endpoint', tag: rawTag, view: 'tag', limit: 50 }, { resource: 'endpoint', tag: rawTag, view: 'tag', limit: 50, cursor: 'tail' }])
    await button(modal, 'client.exportPrevPage').trigger('click')
    await flushPromises()
    expect(table.props('dataSource')).toEqual(earlyRows)
    await vi.advanceTimersByTimeAsync(5000)
    expect(pageReads()).toHaveLength(4)
    expect(pageReads().slice(2)).toEqual(Array(2).fill({ resource: 'endpoint', tag: rawTag, view: 'tag', limit: 50 }))
    assertOnlyReads(pagePath)
  })

  it('shows invalid cursors and lets the operator explicitly return to an empty home', async () => {
    let stopped = false
    transport.setHandler(req => {
      if (req.params.cursor) return fail('expired', { code: 'INVALID_CURSOR' }, 400)
      return stopped ? page([], 0) : page(earlyRows, 51, 'stale')
    })
    const modal = await openTag()
    stopped = true
    await button(modal, 'client.exportNextPage').trigger('click')
    await flushPromises()
    expect(modal.text()).toContain(i18n.global.t('client.runtimeSnapshotStale'))
    expect(modal.text()).not.toContain(i18n.global.t('sessions.empty'))
    await vi.advanceTimersByTimeAsync(15_000)
    expect(pageReads()).toHaveLength(2)
    await button(modal, 'actions.update').trigger('click')
    await flushPromises()
    expect(pageReads().at(-1)).toEqual({ resource: 'endpoint', tag: rawTag, view: 'tag', limit: 50 })
    expect(modal.text()).toContain(i18n.global.t('sessions.empty'))
    expect(modal.text()).not.toContain(i18n.global.t('client.runtimeSnapshotStale'))
    assertOnlyReads(pagePath)
  })

  it.each([
    { label: 'invalid side', rows: [{ ...projected(1), tagSide: 'unknown' }] },
    { label: 'non-boolean rule flag', rows: [{ ...projected(1), ruleMatched: 'true' }] },
    { label: 'out of order', rows: [projected(1), projected(2)] },
    { label: 'duplicate ID', rows: [projected(1), projected(1)] },
    { label: 'unprojected rule', rows: [{ ...projected(1), rule: 'raw-sensitive-rule' }] },
    { label: 'close token', rows: [{ ...projected(1), sessionRef: 'raw-close-token' }] },
  ])('fails closed on $label responses', async ({ rows }) => {
    transport.setHandler(() => page(rows))
    const modal = await openTag()
    expect(modal.text()).toContain(i18n.global.t('client.runtimeUnavailable'))
    expect(modal.text()).not.toContain('session-1.invalid')
    expect(modal.text()).not.toContain(i18n.global.t('sessions.closeAll'))
    assertOnlyReads(pagePath)
  })

  it('trusts the exact server-side match even when the long tag display differs', async () => {
    const raw = 'x'.repeat(253) + '\t界尾'
    const display = 'x'.repeat(253) + '\uFFFD\uFFFD'
    transport.setHandler(() => page([{ ...projected(1, 'elsewhere', display), tagSide: 'outbound' }]))
    const modal = await openTag({ tag: raw })
    expect(pageReads()).toEqual([{ resource: 'endpoint', tag: raw, view: 'tag', limit: 50 }])
    expect(modal.text()).toContain('session-1.invalid')
    expect(modal.text()).not.toContain(i18n.global.t('client.runtimeUnavailable'))
    assertOnlyReads(pagePath)
  })

  it('keeps only the latest intent through retagging, hiding and reopening', async () => {
    const replies: Array<(reply: TransportReply) => void> = []
    transport.setHandler(() => new Promise(resolve => replies.push(resolve)))
    const modal = await openTag({ resource: 'inbound' })
    await modal.setProps({ resource: 'outbound', tag: 'discard-me' })
    setVisibility('hidden')
    await modal.setProps({ visible: false })
    await modal.setProps({ visible: true, resource: 'endpoint', tag: 'new' })
    expect(pageReads()).toEqual([{ resource: 'inbound', tag: rawTag, view: 'tag', limit: 50 }])
    replies[0](page([projected(9)]))
    await flushPromises()
    expect(pageReads()).toHaveLength(1)
    setVisibility('visible')
    setVisibility('visible')
    await flushPromises()
    expect(pageReads()).toEqual([{ resource: 'inbound', tag: rawTag, view: 'tag', limit: 50 }, { resource: 'endpoint', tag: 'new', view: 'tag', limit: 50 }])
    setVisibility('hidden')
    replies[1](page([projected(8, 'new')] ))
    await flushPromises()
    expect(modal.text()).not.toContain('session-8.invalid')
    setVisibility('visible')
    await flushPromises()
    expect(pageReads()).toHaveLength(3)
    replies[2](page([projected(7, 'elsewhere', 'new')]))
    await flushPromises()
    expect(modal.text()).toContain('session-7.invalid')
    expect(modal.text()).not.toContain('session-9.invalid')
    assertOnlyReads(pagePath)
  })

  it('invalid scope never falls back and a supplied stable client ID takes precedence', async () => {
    transport.setHandler(() => ok({ items: [], total: 0, nextCursor: '', sampledAt: 0, clientId: 17 }))
    const modal = await openTag({ resource: 'user', tag: '' })
    expect(transport.requests).toEqual([])
    expect(modal.text()).toContain(i18n.global.t('client.runtimeUnavailable'))
    await modal.setProps({ resource: 'endpoint', clientId: 17 })
    await flushPromises()
    expect(transport.find('GET', 'api/clients/17/sessions').map(req => req.params)).toEqual([{ limit: 50 }])
    assertOnlyReads('api/clients/17/sessions')
  })
})

describe('server-side usage ordering', () => {
  const context = { view: 'tag', resource: 'endpoint', tag: rawTag, limit: 50 }
  const clickUsage = (modal: Awaited<ReturnType<typeof openTag>>) => modal.get('th.ant-table-column-has-sorters').trigger('click')

  it('changes order on header clicks, preserves the frozen page, and explicitly returns to live requests', async () => {
    localStorage.setItem('sessionsAutoRefresh', 'true')
    const sampled = 1700000000000
    // This snapshot's sums exceed int64, and its server order differs from registration order.
    const sortedRows = [...earlyRows].reverse().map((item, index) => ({ ...item, up: 9e18 + index * 4096, down: 9e18 }))
    const tail = { ...projected(1), up: 9e18 + 50 * 4096, down: 9e18 }
    let ascendingStarts = 0
    transport.setHandler(req => {
      if (req.params.sort === 'usageAsc' && req.params.cursor) return page([tail], 51, '', sampled)
      if (req.params.sort === 'usageAsc') return page(sortedRows, 51, 'sorted-tail', sampled + 1000 * ascendingStarts++)
      if (req.params.sort === 'usageDesc') return page([projected(19)], 1, '', sampled + 8000)
      return page(earlyRows, 51, 'live-tail')
    })
    const modal = await openTag()
    const rows = () => modal.getComponent(Table).props('dataSource')
    const time = (ms: number) => i18n.global.t('sessions.snapshotAt', { time: new Date(ms).toLocaleString(document.documentElement.lang || undefined) })
    expect(pageReads()).toEqual([context])
    await clickUsage(modal)
    await flushPromises()
    expect(pageReads()).toEqual([context, { ...context, sort: 'usageAsc' }])
    expect(rows()).toEqual(sortedRows)
    expect(modal.text()).toContain(time(sampled))
    await vi.advanceTimersByTimeAsync(15_000)
    expect(pageReads()).toHaveLength(2)
    await button(modal, 'client.exportNextPage').trigger('click')
    await flushPromises()
    expect(pageReads().at(-1)).toEqual({ ...context, sort: 'usageAsc', cursor: 'sorted-tail' })
    expect(rows()).toEqual([tail])
    await button(modal, 'client.exportPrevPage').trigger('click')
    await flushPromises()
    expect(rows()).toEqual(sortedRows)
    expect(pageReads()).toHaveLength(3)
    await button(modal, 'sessions.resample').trigger('click')
    await flushPromises()
    expect(pageReads().at(-1)).toEqual({ ...context, sort: 'usageAsc' })
    expect(modal.text()).toContain(time(sampled + 1000))
    await clickUsage(modal)
    await flushPromises()
    expect(pageReads().at(-1)).toEqual({ ...context, sort: 'usageDesc' })
    expect(rows()).toEqual([projected(19)])
    await button(modal, 'sessions.liveOrder').trigger('click')
    await flushPromises()
    expect(pageReads().at(-1)).toEqual(context)
    await vi.advanceTimersByTimeAsync(5000)
    expect(pageReads().slice(-2)).toEqual([context, context])
    expect(pageReads()).toHaveLength(7)
    assertOnlyReads(pagePath)
  })

  it.each([
    { code: 'SORT_LIMIT', message: 'sessions.sortLimit' },
    { code: 'SORT_BUSY', message: 'sessions.sortBusy' },
    { code: 'INVALID_CURSOR', message: 'client.runtimeSnapshotStale' },
  ])('explains $code and offers live browsing without automatically falling back', async ({ code, message }) => {
    localStorage.setItem('sessionsAutoRefresh', 'true')
    transport.setHandler(req => req.params.sort ? fail(code, { code }) : page())
    const modal = await openTag()
    await clickUsage(modal)
    await flushPromises()
    expect(modal.text()).toContain(i18n.global.t(message))
    await vi.advanceTimersByTimeAsync(10_000)
    expect(pageReads()).toHaveLength(2)
    expect(pageReads()[1].sort).toBe('usageAsc')
    await button(modal, 'sessions.liveOrder').trigger('click')
    await flushPromises()
    expect(pageReads()).toHaveLength(3)
    expect(pageReads()[2]).toEqual(context)
    expect(modal.text()).toContain(i18n.global.t('sessions.registrationOrder'))
    assertOnlyReads(pagePath)
  })

  it('rejects a changed freeze timestamp and discards the old sorted response after a tag change', async () => {
    let resolveOld: ((reply: TransportReply) => void) | undefined
    let delayed = false
    transport.setHandler(req => {
      if (req.params.cursor) return page([projected(1)], 51, '', 1700000001000)
      if (req.params.sort && delayed) return new Promise(resolve => { resolveOld = resolve })
      if (req.params.sort) return page(earlyRows, 51, 'sorted')
      return page([projected(req.params.tag === 'new' ? 9 : 1)])
    })
    const modal = await openTag()
    await clickUsage(modal)
    await flushPromises()
    await button(modal, 'client.exportNextPage').trigger('click')
    await flushPromises()
    expect(modal.text()).toContain(i18n.global.t('client.runtimeUnavailable'))
    delayed = true
    await button(modal, 'sessions.resample').trigger('click')
    await flushPromises()
    await modal.setProps({ tag: 'new' })
    expect(pageReads().at(-1)).toMatchObject({ tag: rawTag, sort: 'usageAsc' })
    resolveOld?.(page([projected(2)]))
    await flushPromises()
    expect(pageReads().at(-1)).toEqual({ ...context, tag: 'new' })
    expect(modal.text()).toContain('session-9.invalid')
    expect(modal.text()).not.toContain('session-2.invalid')
    assertOnlyReads(pagePath)
  })

  it.each([
    { resource: 'inbound', side: 'inbound', matched: true, show: true },
    { resource: 'endpoint', side: 'outbound', matched: true, show: true },
    { resource: 'outbound', side: 'outbound', matched: true, show: false },
    { resource: 'endpoint', side: 'both', matched: false, show: false },
  ])('shows only the allowed rule hint for $resource with matched=$matched', async ({ resource, side, matched, show }) => {
    transport.setHandler(() => page([{ ...projected(1), tagSide: side, ruleMatched: matched }]))
    const modal = await openTag({ resource })
    expect(modal.findAllComponents(Tooltip).some(tooltip => tooltip.props('title') === i18n.global.t('sessions.ruleMatched'))).toBe(show)
    assertOnlyReads(pagePath)
  })

  it('rejects an inbound result when only its outbound side matched', async () => {
    transport.setHandler(() => page([{ ...projected(1), tagSide: 'outbound' }]))
    const modal = await openTag({ resource: 'inbound' })
    expect(modal.text()).toContain(i18n.global.t('client.runtimeUnavailable'))
    assertOnlyReads(pagePath)
  })
})
