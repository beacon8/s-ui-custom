import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { RouterView } from 'vue-router'
import { installTransport, fail, ok, type TestTransport, type TransportReply } from '@/clients/testTransport'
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
    expectOnly('api/checkUpdate', 'api/status', 'api/clients/bootstrap', 'api/services/page')
    expect(transport.find('GET', 'api/services/page')[0].params).toEqual({ page: 1, q: '', limit: 20 })
    await vi.advanceTimersByTimeAsync(9999)
    expect(transport.find('GET', 'api/services/page')).toHaveLength(1)
    await vi.advanceTimersByTimeAsync(1)
    expect(transport.find('GET', 'api/services/page')).toHaveLength(2)
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(2)
    expectOnly('api/checkUpdate', 'api/status', 'api/clients/bootstrap', 'api/services/page')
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
    expectOnly('api/checkUpdate', 'api/status', 'api/clients/bootstrap', 'api/services/page', 'api/services/7/detail')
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
  wrapper = mount(Service, {
    props: { visible: true, id: row.id, data: JSON.stringify({ ...row, ...data }) },
    global: { plugins: [pinia, antd, i18n], stubs: { AppIcon: true, Teleport: true } },
  })
  await flushPromises()
  expect(transport.requests).toHaveLength(0)
  return wrapper
}

function dropdown(component: Pick<VueWrapper, 'getComponent'>) {
  component.getComponent(select).vm.$emit('dropdownVisibleChange', true)
}

describe('service editor choices', () => {
  it('looks up DERP Tailscale tags and listener detours on open with off-page saved tags', async () => {
    transport.setHandler(req => {
      if (req.url === 'api/clients/options') return ok({ items: [{ label: 'inbound', value: 1 }] })
      if (req.url === 'api/outbounds/options') return opts('endpoint')
      if (req.url === 'api/config/sections/dns') return ok({ value: { servers: [{ tag: 'new-dns' }] } })
      return opts('new-tail', 'cursor-tail')
    })
    const edit = await openEditor({ detour: 'old-listener', verify_client_endpoint: ['old-tail'], verify_client_url: [{ url: 'https://example.invalid', domain_resolver: 'old-dns' }] })
    expect(edit.getComponent(Derp).getComponent(Dial).props('mode')).toBe('basics')
    const tags = edit.findAllComponents(ServiceTagSelect)
    const tail = tags.find(tag => tag.props('kind') === 'tailscale')!
    const inbound = tags.find(tag => tag.props('kind') === 'inbound')!
    dropdown(tail)
    dropdown(inbound)
    await flushPromises()
    expect(tail.getComponent(select).props('options')).toEqual([{ label: 'old-tail', value: 'old-tail' }, { label: 'new-tail', value: 'new-tail' }])
    expect(transport.find('POST', 'api/dns/options')[0].data).toEqual({ kind: 'tailscale', q: '', cursor: '', limit: 25, tags: ['old-tail'] })
    expect(inbound.getComponent(select).props('options')).toContainEqual({ label: 'old-listener', value: 'old-listener' })
    expect(transport.find('POST', 'api/outbounds/options').map(r => r.data)).toContainEqual(expect.objectContaining({ kind: 'endpoint', listening: true, tags: ['old-listener'] }))
    tail.getComponent(select).vm.$emit('search', 'needle')
    await vi.advanceTimersByTimeAsync(250)
    expect(transport.find('POST', 'api/dns/options').at(-1)?.data).toMatchObject({ q: 'needle', tags: ['old-tail'] })
    const resolver = edit.getComponent(Derp).getComponent(Dial).findAllComponents(select).find(control => control.props('value') === 'old-dns')
    expect(resolver).toBeDefined()
    resolver!.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(resolver!.props('options')).toEqual([{ label: 'old-dns', value: 'old-dns' }, { label: 'new-dns', value: 'new-dns' }])
    expectOnly('api/dns/options', 'api/clients/options', 'api/outbounds/options', 'api/config/sections/dns')
  })

  it('uses the dedicated Shadowsocks search and ignores an older response', async () => {
    let respond: ((reply: TransportReply) => void) | undefined
    transport.setHandler(req => (req.data as { q: string }).q === ''
      ? new Promise<TransportReply>(resolve => { respond = resolve })
      : opts('ss-new'))
    const edit = await openEditor({ type: 'ssm-api', servers: { '/ss': ['ss-old'] } })
    const picker = edit.getComponent(SSMAPI).getComponent(ServiceTagSelect)
    const control = picker.getComponent(select)
    dropdown(picker)
    await flushPromises()
    expect(control.props('options')).toContainEqual({ label: 'ss-old', value: 'ss-old' })
    expect(transport.find('POST', 'api/services/ss-options')[0].data).toEqual({ q: '', cursor: '', limit: 25, tags: ['ss-old'] })
    control.vm.$emit('search', 'ne')
    await vi.advanceTimersByTimeAsync(250)
    respond?.(opts('stale-ss'))
    await flushPromises()
    expect(control.props('options')).toEqual([{ label: 'ss-old', value: 'ss-old' }, { label: 'ss-new', value: 'ss-new' }])
    expectOnly('api/services/ss-options')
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
