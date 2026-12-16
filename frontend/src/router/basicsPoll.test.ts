import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { Select } from 'ant-design-vue'
import { installTransport, ok, fail, type TestTransport, type TransportReply } from '@/clients/testTransport'
import { setAuthenticated, clearAuthenticated } from '@/plugins/auth'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import router from '@/router'
import { legacyPollPath, registerLegacyPollRoute } from './legacyPollFixture'
import Data from '@/store/modules/data'
import Basics from '@/views/Basics.vue'
import Dial from '@/components/Dial.vue'
import HttpClient from '@/layouts/modals/HttpClient.vue'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

const initial = {
  ntp: { enabled: true, detour: 'old-out', domain_resolver: { server: 'old-dns', strategy: 'prefer_ipv4' } },
  experimental: {
    clash_api: { external_ui_download_detour: 'old-out' },
    v2ray_api: { stats: { enabled: true, inbounds: ['old-endpoint'], outbounds: ['old-out'], users: ['old-user'] } },
  },
  http_clients: [{ tag: 'hc', detour: 'old-endpoint', domain_resolver: 'old-dns' }],
}
const optionPage = (tags: string[], nextCursor = '') => ({ items: tags.map((tag, i) => ({ id: i + 1, kind: 'endpoint', tag })), nextCursor })
const basics = (version = 'v1') => ok({ section: 'basics', value: initial, version })
const dns = (tags: string[]) => ok({ section: 'dns', version: 'dns-v1', value: { servers: tags.map(tag => ({ tag, password: 'unused' })) } })
let transport: TestTransport
let wrapper: VueWrapper | undefined
let oldVisibility: PropertyDescriptor | undefined

const visibility = (value: string) => {
  Object.defineProperty(document, 'visibilityState', { configurable: true, value })
  document.dispatchEvent(new Event('visibilitychange'))
}

let removeLegacyRoute: () => void

beforeEach(() => {
  removeLegacyRoute = registerLegacyPollRoute(router)
  vi.useFakeTimers()
  oldVisibility = Object.getOwnPropertyDescriptor(document, 'visibilityState')
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  setAuthenticated()
  transport = installTransport(req => {
    if (req.url === 'api/clients/bootstrap') return ok({ revision: 'basics', maintenance: true })
    if (req.url === 'api/config/sections/basics') return basics()
    if (req.url === 'api/config/sections/dns') return dns(['new-dns'])
    if (req.url === 'api/outbounds/options') {
      const body = req.data as { cursor?: string; tags?: string[]; listening?: boolean }
      if (body.tags) return ok(optionPage([]))
      if (body.listening) return ok(optionPage(['listening-endpoint']))
      return body.cursor ? ok(optionPage(['more-out'])) : ok(optionPage(['new-out'], 'out-next'))
    }
    if (req.url === 'api/clients/options') return ok({ items: [{ label: 'new-inbound', value: 4 }], nextCursor: '' })
    if (req.url === 'api/clients/page') return ok({ items: [{ id: 8, name: 'new-user' }], nextCursor: '' })
    return ok({})
  })
})

afterEach(async () => {
  wrapper?.unmount()
  wrapper = undefined
  clearAuthenticated()
  await router.push('/login')
  removeLegacyRoute()
  if (oldVisibility) Object.defineProperty(document, 'visibilityState', oldVisibility)
  else Reflect.deleteProperty(document, 'visibilityState')
  transport.restore()
  vi.useRealTimers()
})

const openBasics = async () => {
  await router.push('/basics')
  wrapper = mount(Basics, { global: { plugins: [antd, i18n], stubs: { DocLink: true, AppIcon: true } } })
  await flushPromises()
  return wrapper.vm as unknown as Record<string, any>
}

const expand = async (title: string) => {
  const header = wrapper!.findAll('.ant-collapse-header').find(item => item.text().includes(title))
  expect(header).toBeDefined()
  await header!.trigger('click')
  await flushPromises()
}

const noFullReads = () => {
  for (const path of ['api/load', 'api/onlines', 'api/outbounds', 'api/clients', 'api/inbounds', 'api/endpoints', 'api/config']) {
    expect(transport.requests.some(req => req.url === path), path).toBe(false)
  }
}

describe('/basics bounded reads', () => {
  it('opens the real dial and HTTP client forms, pages and backfills options, and saves only edited Basics keys', async () => {
    const vm = await openBasics()
    expect(Data().clients).toEqual([])
    expect(Data().outbounds).toEqual([])
    expect(Data().maintenance).toBe(true)
    expect(transport.find('GET', 'api/config/sections/basics')).toHaveLength(1)
    expect(transport.requests).toHaveLength(2)
    await vi.advanceTimersByTimeAsync(10000)
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(2)
    expect(transport.find('GET', 'api/config/sections/basics')).toHaveLength(1)

    await expand('NTP')
    const ntp = wrapper!.getComponent(Dial)
    const detour = ntp.findAllComponents(Select).find(w => w.props('value') === 'old-out')!
    const resolver = ntp.findAllComponents(Select).find(w => w.props('value') === 'old-dns')!
    expect(resolver.props('options')).toEqual([{ value: 'old-dns', label: 'old-dns' }])
    expect(transport.find('GET', 'api/config/sections/dns')).toHaveLength(0)
    detour.vm.$emit('dropdownVisibleChange', true)
    resolver.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(detour.props('options')?.map(item => item.value)).toEqual(['old-out', 'new-out'])
    expect(transport.find('POST', 'api/outbounds/options').map(req => req.data)).toContainEqual({ kind: 'all', tags: ['old-out'], limit: 1 })
    detour.vm.$emit('popupScroll', { target: { scrollTop: 80, clientHeight: 25, scrollHeight: 100 } })
    resolver.vm.$emit('search', 'new')
    await vi.advanceTimersByTimeAsync(250)
    expect(detour.props('options')?.map(item => item.value)).toEqual(['old-out', 'new-out', 'more-out'])
    expect(resolver.props('options')?.map(item => item.value)).toEqual(['old-dns', 'new-dns'])
    expect(transport.find('GET', 'api/config/sections/dns')).toHaveLength(1)
    resolver.vm.$emit('update:value', 'new-dns')
    expect(vm.appConfig.ntp.domain_resolver).toEqual({ server: 'new-dns', strategy: 'prefer_ipv4' })

    vm.showHttpClientModal(0)
    await flushPromises()
    const http = wrapper!.getComponent(HttpClient)
    const httpDial = http.getComponent(Dial)
    const httpDetour = httpDial.findAllComponents(Select).find(w => w.props('value') === 'old-endpoint')!
    httpDetour.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(httpDetour.props('options')?.map(item => item.value)).toEqual(['old-endpoint', 'new-out'])
    httpDetour.vm.$emit('update:value', 'new-out')
    await flushPromises()
    http.vm.saveChanges()
    expect(vm.httpClients[0].detour).toBe('new-out')

    vm.inboundOptions.onDropdownVisibleChange(true)
    vm.outboundOptions.onDropdownVisibleChange(true)
    vm.clientOptions.onDropdownVisibleChange(true)
    vm.clashOptions.onDropdownVisibleChange(true)
    await flushPromises()
    expect(vm.inboundOptions.options.map((item: { value: string }) => item.value)).toEqual(['old-endpoint', 'new-inbound', 'listening-endpoint'])
    expect(vm.clientOptions.options.map((item: { value: string }) => item.value)).toEqual(['old-user', 'new-user'])
    expect(transport.find('GET', 'api/clients/page')[0].params.limit).toBe(25)
    expect(transport.find('POST', 'api/outbounds/options').map(req => req.data)).toContainEqual({ kind: 'endpoint', tags: ['old-endpoint'], listening: true, limit: 1 })

    const userSearches: Array<(reply: TransportReply) => void> = []
    transport.setHandler(req => req.url === 'api/clients/page'
      ? new Promise(resolve => { userSearches.push(resolve) })
      : ok({ revision: 'basics', maintenance: true }))
    vm.clientOptions.onSearch('older')
    await vi.advanceTimersByTimeAsync(250)
    vm.clientOptions.onSearch('newer')
    await vi.advanceTimersByTimeAsync(250)
    expect(transport.find('GET', 'api/clients/page').slice(-2).map(req => req.params.q)).toEqual(['older', 'newer'])
    userSearches[1](ok({ items: [{ name: 'newer-user' }], nextCursor: '' }))
    userSearches[0](ok({ items: [{ name: 'older-user' }], nextCursor: '' }))
    await flushPromises()
    expect(vm.clientOptions.options.map((item: { value: string }) => item.value)).toEqual(['old-user', 'newer-user'])

    const previousHandler = transport.find('GET', 'api/clients/bootstrap').length
    transport.setHandler(req => req.url === 'api/config/sections/basics'
      ? ok({ section: 'basics', value: vm.appConfig, version: 'v2', apply: { state: 'pending' } })
      : ok({ revision: 'basics', maintenance: true }))
    await vm.saveConfig()
    expect(transport.find('POST', 'api/config/sections/basics')[0].data).toMatchObject({ version: 'v1' })
    expect(Object.keys((transport.find('POST', 'api/config/sections/basics')[0].data as { value: object }).value).sort()).toEqual(['http_clients', 'ntp'])
    expect(vm.basicsVersion).toBe('v2')
    expect(Data().config.dns).toBeUndefined()
    await vi.advanceTimersByTimeAsync(10000)
    expect(transport.find('GET', 'api/config/sections/dns')).toHaveLength(1)
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(previousHandler + 1)
    noFullReads()

    wrapper!.unmount()
    wrapper = undefined
    Data().lastLoad = 123
    await router.push(legacyPollPath)
    await flushPromises()
    expect(transport.find('GET', 'api/load')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')[0].params.lu).toBeUndefined()
  })

  it('drops hidden and unmounted replies and retries failed loads on the same page', async () => {
    const replies: Array<(reply: TransportReply) => void> = []
    transport.setHandler(req => req.url === 'api/config/sections/basics' || req.url === 'api/config/sections/dns'
      ? new Promise(resolve => { replies.push(resolve) })
      : ok({ revision: 'basics' }))
    const vm = await openBasics()
    expect(replies).toHaveLength(1)
    visibility('hidden')
    await vi.advanceTimersByTimeAsync(20000)
    replies[0](basics('stale'))
    await flushPromises()
    expect(vm.sectionReady).toBe(false)
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    visibility('visible')
    await flushPromises()
    replies[1](fail('failed Basics read'))
    await flushPromises()
    expect(vm.errorMessage).toBe('failed Basics read')
    await wrapper!.get('button').trigger('click')
    await flushPromises()
    replies[2](basics('fresh'))
    await flushPromises()
    expect(vm.basicsVersion).toBe('fresh')
    await expand('NTP')
    const resolver = wrapper!.getComponent(Dial).findAllComponents(Select).find(w => w.props('value') === 'old-dns')!
    resolver.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    visibility('hidden')
    replies[3](dns(['stale-dns']))
    await flushPromises()
    expect(resolver.props('options')?.map(item => item.value)).toEqual(['old-dns'])
    visibility('visible')
    resolver.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    replies[4](fail('failed DNS read'))
    await flushPromises()
    expect(resolver.props('notFoundContent')).toBe('failed DNS read')
    resolver.vm.$emit('dropdownVisibleChange', false)
    resolver.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    const child = wrapper!.getComponent(Dial).vm as unknown as Record<string, any>
    wrapper!.unmount()
    wrapper = undefined
    replies[5](dns(['late-after-unmount']))
    await flushPromises()
    expect(child.basicsResolverOptions.options.map((item: { value: string }) => item.value)).toEqual(['old-dns'])
    noFullReads()
  })
})
