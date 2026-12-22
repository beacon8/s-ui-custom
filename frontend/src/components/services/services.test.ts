import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { RouterView } from 'vue-router'
import { installTransport, fail, ok, type RecordedRequest, type TestTransport, type TransportReply } from '@/clients/testTransport'
import { setAuthenticated, clearAuthenticated } from '@/plugins/auth'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import router from '@/router'
import Data from '@/store/modules/data'
import Services from '@/views/Services.vue'
import Service from '@/layouts/modals/Service.vue'
import Api from './Api.vue'
import Derp from './Derp.vue'
import Ccm from './Ccm.vue'
import Ocm from './Ocm.vue'
import SSMAPI from './SSMAPI.vue'
import ServiceTagSelect from './ServiceTagSelect.vue'
import ServiceTls from './ServiceTls.vue'
import Dial from '@/components/Dial.vue'
import type { ServiceRow } from './api'

vi.mock('notivue', () => ({ push: { success: vi.fn(), error: vi.fn() } }))

let transport: TestTransport
let wrapper: VueWrapper | undefined
let pinia: ReturnType<typeof createPinia>
const row = { id: 7, type: 'derp', tag: 'first-service', listen: '::', listen_port: 443, tls_id: 49 }
const rows = (items: ServiceRow[] = [row], total = 1, nextCursor = '') => ok({ items, total, totalAll: 21, nextCursor })
const opts = (tag: string, nextCursor = '') => ok({ items: [{ id: 3, tag }], nextCursor })
const select = { name: 'ASelect' }

beforeEach(() => {
  vi.useFakeTimers()
  pinia = createPinia()
  setActivePinia(pinia)
  localStorage.clear()
  setAuthenticated()
  transport = installTransport(req => {
    if (req.url === 'api/services/page') return rows()
    if (req.url === `api/services/${row.id}/detail`) return ok({ ...row, config_path: 'detail-only' })
    return ok({})
  })
})

afterEach(async () => {
  wrapper?.unmount()
  wrapper = undefined
  clearAuthenticated()
  await router.push('/login')
  transport.restore()
  vi.useRealTimers()
})

async function mountedServices(actualRoute = false) {
  await router.push('/services')
  wrapper = actualRoute
    ? mount(RouterView, { global: { plugins: [pinia, router, antd, i18n], stubs: { AppIcon: true } } })
    : mount(Services, { global: { plugins: [pinia, antd, i18n], stubs: { AppIcon: true } } })
  await flushPromises()
  return actualRoute ? wrapper.getComponent(Services) : wrapper
}

function expectOnly(...urls: string[]) {
  expect([...new Set(transport.requests.map(request => request.url))].sort()).toEqual(urls.sort())
}

function form(index: number) {
  return new URLSearchParams(String(transport.find('POST', 'api/save')[index]?.rawData))
}

describe('/services bounded data', () => {
  it('mounts through the real route from an empty store and polls only the bounded endpoints', async () => {
    expect(Data().services).toHaveLength(0)
    const view = await mountedServices(true)
    expect(view.text()).toContain(row.tag)
    expectOnly('api/checkUpdate', 'api/nodes', 'api/status', 'api/clients/bootstrap', 'api/services/page')
    expect(transport.find('GET', 'api/services/page')[0].params).toEqual({ page: 1, q: '', limit: 20 })
    await vi.advanceTimersByTimeAsync(9999)
    expect(transport.find('GET', 'api/services/page')).toHaveLength(1)
    await vi.advanceTimersByTimeAsync(1)
    expect(transport.find('GET', 'api/services/page')).toHaveLength(2)
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(2)
    expectOnly('api/checkUpdate', 'api/nodes', 'api/status', 'api/clients/bootstrap', 'api/services/page')
  })

  it('shows a placeholder for null or omitted ports and preserves numeric ports including zero', async () => {
    const { listen_port: _, ...withoutPort } = row
    transport.setHandler(req => req.url === 'api/services/page'
      ? rows([
          row,
          { ...row, id: 8, tag: 'null-port', listen_port: null },
          { ...withoutPort, id: 9, tag: 'absent-port' },
          { ...row, id: 10, tag: 'zero-port', listen_port: 0 },
        ], 4)
      : ok({}))
    const view = await mountedServices()
    const portCells = view.findAll('.ant-card').map(card => card.findAll('.ant-row .ant-col')[3]?.text())
    expect(portCells).toEqual(['443', '-', '-', '0'])
  })

  it('discards a detail response after leaving the route and stops the old page poll', async () => {
    let respond: ((reply: TransportReply) => void) | undefined
    transport.setHandler(req => {
      if (req.url === 'api/services/page') return rows()
      if (req.url === 'api/services/7/detail') return new Promise<TransportReply>(resolve => { respond = resolve })
      return ok({})
    })
    const view = await mountedServices(true)
    void (view.vm as unknown as { showModal(id: number): Promise<void> }).showModal(7)
    await flushPromises()
    clearAuthenticated()
    await router.push('/login')
    await flushPromises()
    const calls = transport.find('GET', 'api/services/page').length
    respond?.(ok(row))
    await vi.advanceTimersByTimeAsync(10_000)
    expect(transport.find('GET', 'api/services/page')).toHaveLength(calls)
    setAuthenticated()
    await router.push('/services')
    await flushPromises()
    expect(wrapper!.findComponent(Service).exists()).toBe(false)
    expectOnly('api/checkUpdate', 'api/nodes', 'api/status', 'api/clients/bootstrap', 'api/services/page', 'api/services/7/detail')
  })

  it('uses a cursor for the next page, reacts to limits and search, and falls back after deleting the final row', async () => {
    const last = { ...row, id: 99, tag: 'last' }
    let deleted = false
    transport.setHandler(req => {
      if (req.url === 'api/save') {
        deleted = true
        return ok({ saved: true })
      }
      if (req.url === 'api/services/page') {
        if (req.params.cursor) return rows([last], 21)
        if (req.params.page === 2) return rows([], 20)
        return rows([row], deleted ? 20 : 21, deleted ? '' : 'next')
      }
      return ok({})
    })
    const view = await mountedServices()
    // <script setup> bindings are accessible on the test wrapper.
    const vm = view.vm as unknown as {
      changePage: (p: number, size: number) => void
      delSrv: (item: ServiceRow) => Promise<void>
      filter: (text: string) => void
    }
    vm.changePage(2, 20)
    await flushPromises()
    expect(view.text()).toContain('last')
    expect(transport.find('GET', 'api/services/page').at(-1)?.params).toEqual({ limit: 20, q: '', cursor: 'next' })
    await vm.delSrv(last)
    await flushPromises()
    expect(view.text()).not.toContain('last')
    expect(form(0).get('object')).toBe('services')
    expect(form(0).get('action')).toBe('del')
    expect(form(0).get('response')).toBe('serviceSaved')
    expect(form(0).get('data')).toBe('"last"')
    expect(transport.find('GET', 'api/services/page').slice(-2).map(req => req.params.page)).toEqual([2, 1])
    vm.changePage(1, 10)
    await flushPromises()
    expect(transport.find('GET', 'api/services/page').at(-1)?.params.limit).toBe(10)
    vm.changePage(1, 50)
    await flushPromises()
    vm.filter('  derp  ')
    await vi.advanceTimersByTimeAsync(250)
    expect(transport.find('GET', 'api/services/page').at(-1)?.params).toEqual({ page: 1, limit: 50, q: 'derp' })
    expectOnly('api/clients/bootstrap', 'api/services/page', 'api/save')
  })

  it('ignores late list and edit responses across search, and keeps the open draft on poll and failed saves', async () => {
    let oldPage: ((reply: TransportReply) => void) | undefined
    let oldDetail: ((reply: TransportReply) => void) | undefined
    let writes = 0
    const replacement = { ...row, id: 8, tag: 'searched' }
    transport.setHandler(req => {
      if (req.url === 'api/services/page') {
        if (req.params.q === 'old') return new Promise<TransportReply>(resolve => { oldPage = resolve })
        return rows(req.params.q === 'new' ? [replacement] : [row])
      }
      if (req.url === 'api/services/7/detail') return new Promise<TransportReply>(resolve => { oldDetail = resolve })
      if (req.url === 'api/services/8/detail') return ok({ ...replacement, config_path: 'private-detail' })
      if (req.url === 'api/save') {
        writes++
        if (writes === 1) return fail('validation failed')
        return writes === 2 ? ok({ services: [replacement] }) : ok({ saved: true })
      }
      return ok({})
    })
    const view = await mountedServices()
    const vm = view.vm as unknown as { filter: (text: string) => void; showModal(id: number): Promise<void> }
    void vm.showModal(7)
    await flushPromises()
    vm.filter('old')
    await vi.advanceTimersByTimeAsync(250)
    vm.filter('new')
    await vi.advanceTimersByTimeAsync(250)
    oldPage?.(rows([{ ...row, tag: 'stale-page' }]))
    oldDetail?.(ok(row))
    await flushPromises()
    expect(view.text()).toContain('searched')
    expect(view.text()).not.toContain('stale-page')
    expect(view.findComponent(Service).exists()).toBe(false)
    await vm.showModal(8)
    await flushPromises()
    const editor = view.getComponent(Service).vm
    expect(editor.srv).toMatchObject({ config_path: 'private-detail' })
    editor.srv.tag = 'unsaved-draft'
    await editor.saveChanges()
    await vi.advanceTimersByTimeAsync(10_000)
    expect(view.getComponent(Service).vm.srv.tag).toBe('unsaved-draft')
    expect(writes).toBe(1)
    await editor.saveChanges()
    await flushPromises()
    expect(view.getComponent(Service).vm.srv.tag).toBe('unsaved-draft')
    expect(writes).toBe(2)
    expect(form(1).get('response')).toBe('serviceSaved')
    expect(JSON.parse(form(1).get('data')!)).toMatchObject({ id: 8, tag: 'unsaved-draft' })
    const before = transport.find('GET', 'api/services/page').length
    await editor.saveChanges()
    await flushPromises()
    expect(view.findComponent(Service).exists()).toBe(false)
    expect(transport.find('GET', 'api/services/page')).toHaveLength(before + 1)
    expect(transport.find('GET', 'api/services/page').at(-1)?.params.q).toBe('new')
    expect(writes).toBe(3)
    expectOnly('api/clients/bootstrap', 'api/services/page', 'api/services/7/detail', 'api/services/8/detail', 'api/save')
  })
})

async function openEditor(data: object) {
  const editor = mount(Service, {
    props: { visible: true, id: row.id, data: JSON.stringify({ ...row, ...data }) },
    global: { plugins: [pinia, antd, i18n], stubs: { AppIcon: true, Teleport: true } },
  })
  wrapper = editor
  await flushPromises()
  expect(transport.requests).toHaveLength(0)
  return editor
}

function dropdown(component: Pick<VueWrapper, 'getComponent'>) {
  component.getComponent(select).vm.$emit('dropdownVisibleChange', true)
}

function strictServiceTagPage(req: RecordedRequest, options: { id: number; tag: string }[]) {
  const tailscale = req.url === 'api/dns/options'
  const { q = '', cursor = '', limit = 25, tags = [], kind } = req.data as {
    q?: string; cursor?: string; limit?: number; tags?: string[]; kind?: string
  }
  const term = q.trim().toLowerCase()
  const encode = (id: number) => tailscale ? String(id) : `${term}:${id}`
  const after = cursor ? Number(tailscale ? cursor : cursor.slice(term.length + 1)) : 0
  if (!Number.isInteger(limit) || limit < 1 || limit > (tailscale ? 100 : 50) || q.length > 256 ||
      (tailscale && (kind !== 'tailscale' || tags.length > limit || (cursor && tags.length))) ||
      (cursor && (after <= 0 || !Number.isSafeInteger(after) || cursor !== encode(after)))) {
    return fail('invalid option filter or cursor', null, 400)
  }
  const ordered = [...options].sort((a, b) => a.id - b.id)
  if (tags.length) {
    const exact = ordered.filter(option => tags.includes(option.tag))
    return ok({ items: exact.slice(0, tailscale ? limit : undefined), nextCursor: '' })
  }
  const matched = ordered.filter(option => option.id > after && option.tag.toLowerCase().includes(term))
  const items = matched.slice(0, limit)
  return ok({ items, nextCursor: matched.length > limit ? encode(items[limit - 1].id) : '' })
}

describe('service editor choices', () => {
  it('looks up DERP Tailscale tags and listener detours on open with off-page saved tags', async () => {
    transport.setHandler(req => {
      if (req.url === 'api/clients/options') return ok({ items: [{ label: 'inbound', value: 1 }] })
      if (req.url === 'api/outbounds/options') return opts('endpoint')
      if (req.url === 'api/config/sections/dns') return ok({ value: { servers: [{ tag: 'new-dns' }] } })
      return strictServiceTagPage(req, [{ id: 3, tag: 'needle-tail' }, { id: 60, tag: 'old-tail' }])
    })
    const edit = await openEditor({ detour: 'old-listener', verify_client_endpoint: ['old-tail'], verify_client_url: [{ url: 'https://example.invalid', domain_resolver: 'old-dns' }] })
    expect(edit.getComponent(Derp).getComponent(Dial).props('mode')).toBe('basics')
    const tags = edit.findAllComponents(ServiceTagSelect)
    const tail = tags.find(tag => tag.props('kind') === 'tailscale')!
    const inbound = tags.find(tag => tag.props('kind') === 'inbound')!
    dropdown(tail)
    dropdown(inbound)
    await flushPromises()
    expect(transport.find('POST', 'api/dns/options')[0].data).toEqual({ kind: 'tailscale', q: '', cursor: '', limit: 25 })
    expect(inbound.getComponent(select).props('options')).toContainEqual({ label: 'old-listener', value: 'old-listener' })
    expect(transport.find('POST', 'api/outbounds/options').map(r => r.data)).toContainEqual(expect.objectContaining({ kind: 'endpoint', listening: true, tags: ['old-listener'] }))
    tail.getComponent(select).vm.$emit('search', 'needle')
    await vi.advanceTimersByTimeAsync(250)
    expect(transport.find('POST', 'api/dns/options').at(-1)?.data).toEqual({ kind: 'tailscale', q: 'needle', cursor: '', limit: 25 })
    const resolver = edit.getComponent(Derp).getComponent(Dial).findAllComponents(select).find(control => control.props('value') === 'old-dns')
    expect(resolver).toBeDefined()
    resolver!.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(resolver!.props('options')).toEqual([{ label: 'old-dns', value: 'old-dns' }, { label: 'new-dns', value: 'new-dns' }])
    expectOnly('api/dns/options', 'api/clients/options', 'api/outbounds/options', 'api/config/sections/dns')
  })

  it.each([
    { kind: 'tailscale', url: 'api/dns/options', draft: { verify_client_endpoint: ['old-tag'] } },
    { kind: 'ss', url: 'api/services/ss-options', draft: { type: 'ssm-api', servers: { '/ss': 'old-tag', '/other': 'untouched' } } },
  ])('pages and saves new $kind tags while preserving off-page references', async ({ kind, url, draft }) => {
    const options = [
      ...Array.from({ length: 25 }, (_, i) => ({ id: i + 1, tag: `plain-${i + 1}` })),
      ...Array.from({ length: 26 }, (_, i) => ({ id: i + 26, tag: `needle-${i + 1}` })),
      { id: 52, tag: 'old-tag' }, { id: 53, tag: 'stale-late' },
    ]
    let late: (() => void) | undefined
    let failContinuation = true
    const cursor = kind === 'tailscale' ? '50' : 'needle:50'
    transport.setHandler(req => {
      if (req.url === 'api/save') return ok({ saved: true })
      expect(req.url).toBe(url)
      const request = req.data as { q: string; cursor: string }
      if (request.q === 'stale') return new Promise(resolve => {
        late = () => resolve(strictServiceTagPage(req, options))
      })
      if (request.cursor && failContinuation) {
        failContinuation = false
        return fail('temporary option failure')
      }
      return strictServiceTagPage(req, options)
    })
    const edit = await openEditor(draft)
    const picker = kind === 'ss'
      ? edit.getComponent(SSMAPI).findAllComponents(ServiceTagSelect)[0]
      : edit.getComponent(Derp).getComponent(ServiceTagSelect)
    const control = picker.getComponent(select)
    const values = () => (control.props('options') as { value: string }[]).map(option => option.value)
    const search = async (q: string) => {
      control.vm.$emit('search', q)
      await vi.advanceTimersByTimeAsync(250)
    }
    const scroll = async () => {
      control.vm.$emit('popupScroll', { target: { scrollTop: 80, clientHeight: 20, scrollHeight: 100 } })
      await flushPromises()
    }

    dropdown(picker)
    await flushPromises()
    expect(values()).toEqual(['old-tag', ...options.slice(0, 25).map(option => option.tag)])
    expect(edit.vm.srv).toMatchObject(draft)
    await search('stale')
    await search('needle')
    late?.()
    await flushPromises()
    expect(values()).toEqual(['old-tag', ...options.slice(25, 50).map(option => option.tag)])
    expect(edit.vm.srv).toMatchObject(draft)
    await scroll()
    expect(control.props('notFoundContent')).toBe('temporary option failure')
    expect(values()).not.toContain('needle-26')
    await scroll()
    expect(values()).toContain('needle-26')
    expect(control.props('notFoundContent')).toBeUndefined()
    await scroll() // service has no further cursor
    if (kind === 'tailscale') {
      control.vm.$emit('update:value', [])
      await flushPromises()
      expect(edit.vm.srv).toMatchObject({ verify_client_endpoint: [] })
    }
    control.vm.$emit('update:value', kind === 'ss' ? 'needle-26' : ['needle-26'])
    await search('')
    expect(values()).toEqual(['needle-26', ...options.slice(0, 25).map(option => option.tag)])
    await edit.vm.saveChanges()
    expect(form(0).get('response')).toBe('serviceSaved')
    expect(JSON.parse(form(0).get('data')!)).toMatchObject(kind === 'ss'
      ? { servers: { '/ss': 'needle-26', '/other': 'untouched' } }
      : { verify_client_endpoint: ['needle-26'] })
    expect(transport.find('POST', 'api/save')).toHaveLength(1)
    expect(transport.find('POST', url).map(req => req.data)).toEqual([
      ['', ''], ['stale', ''], ['needle', ''], ['needle', cursor], ['needle', cursor], ['', ''],
    ].map(([q, cursor]) => ({ ...(kind === 'tailscale' ? { kind } : {}), q, cursor, limit: 25 })))
    expectOnly(url, 'api/save')
  })

  it.each([{ type: 'ccm', component: Ccm }, { type: 'ocm', component: Ocm }])('uses the bounded detour selector for $type', async ({ type, component }) => {
    transport.setHandler(() => opts('found'))
    const edit = await openEditor({ type, detour: 'off-page' })
    dropdown(edit.getComponent(component).getComponent(ServiceTagSelect))
    await flushPromises()
    expect(transport.find('POST', 'api/outbounds/options').map(req => req.data)).toContainEqual(expect.objectContaining({ tags: ['off-page'] }))
    expectOnly('api/outbounds/options')
  })

  it('reads TLS and HTTP client choices only on demand and retains existing selections', async () => {
    transport.setHandler(req => req.url === 'api/tls/page'
      ? ok({ items: [{ id: 4, name: 'tls-new' }], total: 1 })
      : ok({ value: { http_clients: [{ tag: 'new-client' }] } }))
    const edit = await openEditor({ type: 'api', dashboard: { enabled: true, http_client: 'old-client' } })
    const tls = edit.getComponent(ServiceTls)
    const api = edit.getComponent(Api)
    dropdown(tls)
    const httpClient = api.findAllComponents(select).find(control => control.props('value') === 'old-client')
    expect(httpClient).toBeDefined()
    httpClient!.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(tls.getComponent(select).props('options')).toContainEqual({ value: 49, label: '#49' })
    expect(api.text()).toContain('old-client')
    expectOnly('api/tls/page', 'api/config/sections/basics')
  })
})
