import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { Select } from 'ant-design-vue'
import { fail, installTransport, ok, type TestTransport, type TransportReply } from '@/clients/testTransport'
import { clearAuthenticated, setAuthenticated } from '@/plugins/auth'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import router from '@/router'
import { legacyPollPath, registerLegacyPollRoute } from './legacyPollFixture'
import Data from '@/store/modules/data'
import Dns from '@/views/Dns.vue'
import DnsModal from '@/layouts/modals/Dns.vue'
import DnsRuleOptions from '@/components/DnsRule.vue'
import Dial from '@/components/Dial.vue'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

const initial = {
  servers: [
    { type: 'tailscale', tag: 'tail-dns', endpoint: 'saved-tail' },
    { type: 'resolved', tag: 'resolved-dns', service: 'saved-resolver' },
    { type: 'udp', tag: 'udp-dns', server: '192.0.2.1', detour: 'saved-detour' },
  ],
  rules: [{ auth_user: ['saved-user'], inbound: ['saved-listener'], rule_set: ['saved-ruleset'], action: 'route', server: 'tail-dns' }],
}
const section = (version = 'v1') => ok({ section: 'dns', value: initial, version })
const page = (tags: string[], nextCursor = '') => ok({ items: tags.map((tag, i) => ({ id: i + 1, tag })), nextCursor })
let wrapper: VueWrapper | undefined
let transport: TestTransport
let visibilityBefore: PropertyDescriptor | undefined
let maintenance = false
let removeLegacyRoute: () => void

function visibility(value: string) {
  Object.defineProperty(document, 'visibilityState', { configurable: true, value })
  document.dispatchEvent(new Event('visibilitychange'))
}

beforeEach(() => {
  removeLegacyRoute = registerLegacyPollRoute(router)
  vi.useFakeTimers()
  visibilityBefore = Object.getOwnPropertyDescriptor(document, 'visibilityState')
  setActivePinia(createPinia())
  localStorage.clear()
  setAuthenticated()
  i18n.global.locale.value = 'en'
  maintenance = false
  transport = installTransport(req => {
    if (req.url === 'api/clients/bootstrap') return ok({ revision: 'dns-bootstrap', maintenance })
    if (req.url === 'api/config/sections/dns') return req.method === 'POST' ? fail('CONFIG_SECTION_CONFLICT') : section()
    if (req.url === 'api/config/sections/route') return ok({ version: 'route-v1', value: { rule_set: [
      { tag: 'active-ruleset' }, ...Array.from({ length: 24 }, (_, i) => ({ tag: `ruleset-${i}` })), { tag: 'last-ruleset' },
    ] } })
    if (req.url === 'api/clients/page') return ok({ items: [{ id: 1, name: req.params.cursor ? 'later-user' : 'first-user' }], nextCursor: req.params.cursor ? '' : 'more' })
    if (req.url === 'api/clients/options') return ok({ items: [{ value: 3, label: 'inbound-page' }], nextCursor: '' })
    const body = req.data as { kind?: string; tags?: string[]; cursor?: string; listening?: boolean } | undefined
    if (req.url === 'api/outbounds/options') return page(body?.tags ?? [body?.listening ? 'endpoint-page' : 'outbound-page'])
    if (req.url === 'api/dns/options') {
      if (body?.tags) return page(body.tags)
      return body?.cursor ? page(['more-tail']) : page([`${body?.kind}-page`], '2')
    }
    return ok({})
  })
})

afterEach(async () => {
  wrapper?.unmount()
  wrapper = undefined
  clearAuthenticated()
  await router.push('/login')
  removeLegacyRoute()
  if (visibilityBefore) Object.defineProperty(document, 'visibilityState', visibilityBefore)
  else Reflect.deleteProperty(document, 'visibilityState')
  transport.restore()
  vi.useRealTimers()
})

async function openDns() {
  await router.push('/dns')
  wrapper = mount(Dns, { global: { plugins: [antd, i18n], stubs: { AppIcon: true, DocLink: true } } })
  await flushPromises()
  return wrapper.vm as unknown as Record<string, any>
}

function noFullReads() {
  for (const path of ['api/load', 'api/onlines', 'api/outbounds', 'api/clients', 'api/inbounds', 'api/endpoints', 'api/services', 'api/config']) {
    expect(transport.requests.some(req => req.url === path), path).toBe(false)
  }
}

const values = (select: VueWrapper<InstanceType<typeof Select>>) => select.props('options')?.map(item => item.value)
const scroll = { target: { scrollTop: 85, clientHeight: 20, scrollHeight: 100 } }

describe('/dns bounded reads', () => {
  it('keeps the draft through maintenance, pages real nested controls and restores the old route full poll', async () => {
    const vm = await openDns()
    expect(Data().clients).toEqual([])
    expect(Data().outbounds).toEqual([])
    expect(transport.requests.map(r => r.url)).toEqual(['api/clients/bootstrap', 'api/config/sections/dns'])
    vm.dns.servers[2].server = '192.0.2.99'
    maintenance = true
    await vi.advanceTimersByTimeAsync(10000)
    expect(Data().maintenance).toBe(true)
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(2)
    expect(transport.find('GET', 'api/config/sections/dns')).toHaveLength(1)

    vm.showDnsRuleModal(0)
    await flushPromises()
    const fields = wrapper!.getComponent(DnsRuleOptions).findAllComponents(Select)
    const user = fields.find(field => (field.props('value') as string[])?.[0] === 'saved-user')!
    const inbound = fields.find(field => (field.props('value') as string[])?.[0] === 'saved-listener')!
    const ruleset = fields.find(field => (field.props('value') as string[])?.[0] === 'saved-ruleset')!
    expect(values(user)).toEqual(['saved-user'])
    expect(transport.find('GET', 'api/clients/page')).toHaveLength(0)
    expect(transport.find('GET', 'api/config/sections/route')).toHaveLength(0)
    for (const field of [user, inbound, ruleset]) field.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(values(user)).toEqual(['saved-user', 'first-user'])
    expect(values(inbound)).toEqual(['saved-listener', 'inbound-page', 'endpoint-page'])
    expect(values(ruleset)?.slice(0, 2)).toEqual(['saved-ruleset', 'active-ruleset'])
    expect(values(ruleset)).toHaveLength(26)
    expect(values(ruleset)).not.toContain('last-ruleset')
    ruleset.vm.$emit('popupScroll', scroll)
    await flushPromises()
    expect(values(ruleset)).toContain('last-ruleset')
    ruleset.vm.$emit('search', 'last')
    await vi.advanceTimersByTimeAsync(250)
    expect(values(ruleset)).toEqual(['saved-ruleset', 'last-ruleset'])
    expect(transport.find('GET', 'api/config/sections/route')).toHaveLength(1)
    user.vm.$emit('popupScroll', scroll)
    await flushPromises()
    expect(values(user)).toEqual(['saved-user', 'first-user', 'later-user'])
    expect(transport.find('GET', 'api/clients/page').at(-1)?.params).toMatchObject({ limit: 25, cursor: 'more' })
    vm.closeDnsRuleModal()

    vm.showDnsModal(0)
    await flushPromises()
    const modal = wrapper!.getComponent(DnsModal)
    const ts = modal.findAllComponents(Select).find(field => field.props('value') === 'saved-tail')!
    expect(values(ts)).toEqual(['saved-tail'])
    expect(transport.find('POST', 'api/dns/options')).toHaveLength(0)
    ts.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(transport.find('POST', 'api/dns/options').map(req => req.data)).toContainEqual({ kind: 'tailscale', tags: ['saved-tail'], limit: 1 })
    ts.vm.$emit('popupScroll', scroll)
    await flushPromises()
    expect(values(ts)).toEqual(['saved-tail', 'tailscale-page', 'more-tail'])
    vm.closeDnsModal()
    await flushPromises()
    vm.showDnsModal(1)
    await flushPromises()
    const resolver = modal.findAllComponents(Select).find(field => field.props('value') === 'saved-resolver')!
    resolver.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(values(resolver)).toEqual(['saved-resolver', 'resolved-page'])
    vm.closeDnsModal()
    await flushPromises()
    vm.showDnsModal(2)
    await flushPromises()
    const detour = modal.getComponent(Dial).findAllComponents(Select).find(field => field.props('value') === 'saved-detour')!
    detour.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(values(detour)).toEqual(['saved-detour', 'outbound-page'])

    await vm.saveConfig()
    expect(transport.find('POST', 'api/config/sections/dns')[0].data).toMatchObject({ version: 'v1' })
    expect(vm.errorMessage).toBe('CONFIG_SECTION_CONFLICT')
    expect(vm.dns.servers[2].server).toBe('192.0.2.99')
    expect(vm.dnsVersion).toBe('v1')
    maintenance = false
    await vi.advanceTimersByTimeAsync(10000)
    expect(Data().maintenance).toBe(false)
    expect(vm.dns.servers[2].server).toBe('192.0.2.99')
    noFullReads()
    wrapper!.unmount()
    wrapper = undefined
    Data().lastLoad = 123
    await router.push(legacyPollPath)
    await flushPromises()
    expect(transport.find('GET', 'api/load')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')[0].params.lu).toBeUndefined()
    const beforeLegacyTick = transport.find('GET', 'api/clients/bootstrap').length
    await vi.advanceTimersByTimeAsync(10000)
    expect(transport.find('GET', 'api/load')).toHaveLength(2)
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(beforeLegacyTick)
  })

  it('drops hidden and stale reads, retries a section load and a resource search', async () => {
    const sections: ((reply: TransportReply) => void)[] = []
    const pages: ((reply: TransportReply) => void)[] = []
    transport.setHandler(req => {
      if (req.url === 'api/config/sections/dns') return new Promise(resolve => { sections.push(resolve) })
      if (req.url === 'api/dns/options') {
        if ((req.data as { tags?: string[] }).tags) return page([])
        return new Promise(resolve => { pages.push(resolve) })
      }
      return ok({ revision: 'dns-bootstrap' })
    })
    const vm = await openDns()
    visibility('hidden')
    await vi.advanceTimersByTimeAsync(20000)
    sections[0](section('stale'))
    await flushPromises()
    expect(vm.sectionReady).toBe(false)
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    visibility('visible')
    await flushPromises()
    sections[1](fail('DNS read unavailable'))
    await flushPromises()
    expect(vm.errorMessage).toBe('DNS read unavailable')
    await wrapper!.get('button').trigger('click')
    await flushPromises()
    sections[2](section('fresh'))
    await flushPromises()
    expect(vm.dnsVersion).toBe('fresh')
    vm.showDnsModal(0)
    await flushPromises()
    const field = wrapper!.getComponent(DnsModal).findAllComponents(Select).find(select => select.props('value') === 'saved-tail')!
    field.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    pages[0](fail('options unavailable'))
    await flushPromises()
    expect(field.props('notFoundContent')).toBe('options unavailable')
    field.vm.$emit('dropdownVisibleChange', false)
    field.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    field.vm.$emit('search', 'new')
    await vi.advanceTimersByTimeAsync(250)
    pages[2](page(['new-tag']))
    pages[1](page(['old-tag']))
    await flushPromises()
    expect(values(field)).toEqual(['saved-tail', 'new-tag'])
    field.vm.$emit('search', 'hidden')
    await vi.advanceTimersByTimeAsync(250)
    visibility('hidden')
    pages[3](page(['hidden-tag']))
    await flushPromises()
    expect(values(field)).toEqual(['saved-tail'])
    visibility('visible')
    noFullReads()
  })
})
