import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { Select } from 'ant-design-vue'
import { installTransport, ok, fail, type TestTransport, type TransportReply, type RecordedRequest } from '@/clients/testTransport'
import { setAuthenticated, clearAuthenticated } from '@/plugins/auth'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import router from '@/router'
import { legacyPollPath, registerLegacyPollRoute } from './legacyPollFixture'
import Data from '@/store/modules/data'
import Rules from '@/views/Rules.vue'
import RuleModal from '@/layouts/modals/Rule.vue'
import RulesetModal from '@/layouts/modals/Ruleset.vue'
import RuleImport from '@/layouts/modals/RuleImport.vue'
import RulesetImport from '@/layouts/modals/RulesetImport.vue'
import RulesetPreset from '@/layouts/modals/RulesetPreset.vue'
import ReferenceSelect from '@/rules/ReferenceSelect.vue'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

const initial = {
  final: 'old-target', default_domain_resolver: { server: 'old-dns', strategy: 'prefer_ipv4' }, default_http_client: 'old-http',
  rules: [{ action: 'route', outbound: 'old-target', inbound: ['old-in'], auth_user: ['old-user'], rule_set: ['local-set'], preferred_by: ['old-pref'] }],
  rule_set: [],
}
const route = (version = 'r1') => ok({ section: 'route', version, value: initial })
const options = (tags: string[], nextCursor = '') => ok({ items: tags.map((tag, i) => ({ tag, id: i + 1, kind: 'outbound', type: 'socks' })), nextCursor })
let transport: TestTransport
let wrapper: VueWrapper | undefined
let oldVisibility: PropertyDescriptor | undefined
let polls: number

const visibility = (value: string) => {
  Object.defineProperty(document, 'visibilityState', { configurable: true, value })
  document.dispatchEvent(new Event('visibilitychange'))
}

const defaultHandler = (req: RecordedRequest) => {
  if (req.url === 'api/clients/bootstrap') return ok({ revision: 'r', maintenance: ++polls % 2 === 0 })
  if (req.url === 'api/config/sections/route') return route()
  if (req.url === 'api/config/managed-route-rules') return ok({ items: [], total: 0, page: 1, pageSize: 10, effectiveAvailable: true })
  if (req.url === 'api/config/sections/dns') return ok({ version: 'dns', value: { servers: [{ tag: 'new-dns', unrelated: true }] } })
  if (req.url === 'api/config/sections/basics') return ok({ version: 'b', value: { http_clients: [{ tag: 'new-http', unrelated: true }] } })
  if (req.url === 'api/clients/options') return ok({ items: [{ label: 'new-in', value: 7 }], nextCursor: '' })
  if (req.url === 'api/clients/page') return ok({ items: [{ name: 'new-user' }], nextCursor: '' })
  if (req.url === 'api/outbounds/options') {
    const body = req.data as { limit?: number; cursor?: string; tags?: string[]; listening?: boolean }
    if (body.tags?.[0] === 'plain' || body.tags?.[0] === 'bound') {
      const tag = body.tags[0]
      return ok({ items: [{ tag, kind: 'outbound', type: 'direct', id: tag === 'plain' ? 71 : 72 }], nextCursor: '' })
    }
    if (body.tags) return options([])
    if (body.listening) return options(['endpoint-listening'])
    if (body.limit === 1) return options(['first-out'])
    return body.cursor ? options(['more-out']) : options(['new-out'], 'next')
  }
  if (req.url === 'api/outbounds/71') return ok({ id: 71, tag: 'plain', type: 'direct' })
  if (req.url === 'api/outbounds/72') return ok({ id: 72, tag: 'bound', type: 'direct', bind_interface: 'lo' })
  return ok({})
}

let removeLegacyRoute: () => void

beforeEach(() => {
  removeLegacyRoute = registerLegacyPollRoute(router)
  vi.useFakeTimers()
  oldVisibility = Object.getOwnPropertyDescriptor(document, 'visibilityState')
  localStorage.clear()
  setActivePinia(createPinia())
  i18n.global.locale.value = 'en'
  setAuthenticated()
  polls = 0
  transport = installTransport(defaultHandler)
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
  vi.unstubAllGlobals()
  vi.useRealTimers()
})

const openRules = async () => {
  await router.push('/rules')
  wrapper = mount(Rules, { global: { plugins: [antd, i18n, router], stubs: { DocLink: true, AppIcon: true } } })
  await flushPromises()
  return wrapper.vm as unknown as Record<string, any>
}

const noFullReads = () => {
  for (const path of ['api/load', 'api/onlines', 'api/clients', 'api/outbounds', 'api/inbounds', 'api/endpoints', 'api/config']) {
    expect(transport.requests.some(req => req.url === path), path).toBe(false)
  }
}

const choices = (select: ReturnType<VueWrapper['getComponent']>) =>
  select.findComponent(Select).props('options')?.map(item => item.value)

describe('/rules bounded reads', () => {
  it('loads only route and bootstrap from a cold store, then lazily resolves route defaults', async () => {
    const vm = await openRules()
    expect(Data().clients).toEqual([])
    expect(Data().outbounds).toEqual([])
    expect(transport.requests.map(r => r.url).sort()).toEqual(['api/clients/bootstrap', 'api/config/managed-route-rules', 'api/config/sections/route'])
    expect(Data().maintenance).toBe(false)
    vm.routeMark = 123
    await vi.advanceTimersByTimeAsync(10000)
    expect(Data().maintenance).toBe(true)
    expect(vm.routeMark).toBe(123)
    expect(transport.find('GET', 'api/config/sections/route')).toHaveLength(1)
    vm.settingsOpen = true
    await flushPromises()
    const [outbound, dns, http] = wrapper!.findAllComponents(ReferenceSelect)
    expect(choices(outbound)).toEqual(['old-target'])
    expect(choices(dns)).toEqual(['old-dns'])
    expect(choices(http)).toEqual(['old-http'])
    for (const select of [outbound, dns, http]) select.getComponent(Select).vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(choices(outbound)).toEqual(['old-target', 'new-out'])
    expect(choices(dns)).toEqual(['old-dns', 'new-dns'])
    expect(choices(http)).toEqual(['old-http', 'new-http'])
    dns.getComponent(Select).vm.$emit('update:value', 'new-dns')
    expect(vm.route.default_domain_resolver).toEqual({ server: 'new-dns', strategy: 'prefer_ipv4' })
    outbound.getComponent(Select).vm.$emit('popupScroll', { target: { scrollTop: 100, scrollHeight: 120, clientHeight: 20 } })
    await flushPromises()
    expect(choices(outbound)).toEqual(['old-target', 'new-out', 'more-out'])
    expect(transport.find('POST', 'api/outbounds/options').map(req => req.data)).toContainEqual({ kind: 'all', tags: ['old-target'], limit: 1 })
    await vi.advanceTimersByTimeAsync(10000)
    expect(transport.find('GET', 'api/config/sections/dns')).toHaveLength(1)
    expect(transport.find('GET', 'api/config/sections/basics')).toHaveLength(1)
    expect(Data().config.dns).toBeUndefined()
    expect(Data().config.http_clients).toBeUndefined()

    transport.setHandler(req => {
      if (req.method === 'POST' && req.url === 'api/config/sections/route') {
        const draft = (req.data as { value: object }).value
        return ok({ section: 'route', value: draft, version: 'r2', apply: { state: 'pending' } })
      }
      return defaultHandler(req)
    })
    await vm.saveConfig()
    expect(transport.find('POST', 'api/config/sections/route')[0].data).toMatchObject({ version: 'r1', value: { default_mark: 123 } })
    expect(vm.routeVersion).toBe('r2')
    noFullReads()

    wrapper!.unmount()
    wrapper = undefined
    Data().lastLoad = 21
    await router.push(legacyPollPath)
    await flushPromises()
    expect(transport.find('GET', 'api/load')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')[0].params.lu).toBeUndefined()
  })

  it('keeps local rule-set labels, pages rule conditions and preserves first-outbound defaults', async () => {
    const vm = await openRules()
    vm.activeTab = 'rulesets'
    await flushPromises()
    expect(wrapper!.get('.ruleset-empty').text()).toContain(i18n.global.t('ruleset.empty'))
    vm.activeTab = 'rules'
    vm.rulesets.push({ type: 'local', tag: 'local-set', path: '/fixture.srs', format: 'binary' })
    await flushPromises()
    vm.showRuleModal(0)
    await flushPromises()
    const modal = wrapper!.getComponent(RuleModal)
    const [inbound, client, preferred] = modal.findAllComponents(ReferenceSelect)
    const inboundSelect = inbound.getComponent(Select)
    const clientSelect = client.getComponent(Select)
    expect(choices(inbound)).toEqual(['old-in'])
    expect(choices(client)).toEqual(['old-user'])
    inboundSelect.vm.$emit('dropdownVisibleChange', true)
    clientSelect.vm.$emit('dropdownVisibleChange', true)
    clientSelect.vm.$emit('search', 'new-u')
    await vi.advanceTimersByTimeAsync(250)
    expect(choices(inbound)).toEqual(['old-in', 'new-in', 'endpoint-listening'])
    expect(choices(client)).toEqual(['old-user', 'new-user'])
    expect(transport.find('GET', 'api/clients/page').at(-1)?.params).toMatchObject({ q: 'new-u', limit: 25 })
    expect(modal.findAllComponents(Select).find(select => String(select.props('id')).endsWith('-rule_set'))?.props('value')).toEqual(['local-set'])
    transport.setHandler(req => {
      if (req.url === 'api/outbounds/options') {
        const body = req.data as { limit?: number; listening?: boolean }
        if (body.limit === 1 || body.listening) return options([])
      }
      return defaultHandler(req)
    })
    preferred.getComponent(Select).vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(choices(preferred)).toEqual(['old-pref', 'new-in'])
    transport.setHandler(defaultHandler)
    inboundSelect.vm.$emit('update:value', ['old-in', 'endpoint-listening'])
    modal.vm.saveChanges()
    expect(vm.rules[0].inbound).toEqual(['old-in', 'endpoint-listening'])
    vm.showRuleModal(-1)
    await flushPromises()
    expect(modal.vm.ruleData.outbound).toBe('first-out')
    expect(transport.find('POST', 'api/outbounds/options').map(req => req.data)).toContainEqual({ kind: 'all', limit: 1 })
    noFullReads()
  })

  it('keeps the import and preset targets and resolves only the exact download detour when needed', async () => {
    const vm = await openRules()
    vm.showImportRule()
    await flushPromises()
    const rulesImport = wrapper!.getComponent(RuleImport)
    rulesImport.vm.rawJson = JSON.stringify({ route: { rules: [{ action: 'route', outbound: 'paste-target' }], rule_set: [{ type: 'local', tag: 'paste-set', path: '/fixture.srs' }] } })
    rulesImport.vm.parseJson()
    rulesImport.vm.save()
    expect(vm.rules.some((rule: { outbound: string }) => rule.outbound === 'paste-target')).toBe(true)

    vm.showImportRulesets()
    await flushPromises()
    const imported = wrapper!.getComponent(RulesetImport)
    imported.vm.importRawText = 'https://example.invalid/imported.srs'
    imported.vm.parseImport()
    imported.vm.importDetour = 'plain'
    await imported.vm.save()
    expect(vm.rulesets.find((item: { tag: string }) => item.tag === 'imported').http_client).toBeUndefined()
    expect(transport.find('GET', 'api/outbounds/71')).toHaveLength(1)

    vm.presetRulesetsModal.visible = true
    await flushPromises()
    const preset = wrapper!.getComponent(RulesetPreset)
    preset.vm.selected = ['geoip-private']
    preset.vm.detour = 'bound'
    preset.vm.addRoute = true
    preset.vm.routeTo = 'preset-target'
    await preset.vm.save()
    expect(vm.rulesets.find((item: { tag: string }) => item.tag === 'geoip-private').http_client).toEqual({ detour: 'bound' })
    expect(vm.rules.at(-1)).toMatchObject({ action: 'route', outbound: 'preset-target', rule_set: ['geoip-private'] })
    expect(transport.find('GET', 'api/outbounds/72')).toHaveLength(1)
    vm.showRulesetModal(vm.rulesets.findIndex((item: { tag: string }) => item.tag === 'geoip-private'))
    await flushPromises()
    const ruleset = wrapper!.getComponent(RulesetModal)
    expect(choices(ruleset.findAllComponents(ReferenceSelect)[1])).toEqual(['bound'])
    noFullReads()
  })

  it('discards a late rule import when its modal has been closed and reopened', async () => {
    const vm = await openRules()
    let resolveImport: ((response: Response) => void) | undefined
    vi.stubGlobal('fetch', vi.fn(() => new Promise<Response>(resolve => { resolveImport = resolve })))
    vm.showImportRule()
    await flushPromises()
    const modal = wrapper!.getComponent(RuleImport)
    modal.vm.fetchUrl = 'https://example.invalid/old.json'
    const old = modal.vm.fetchFromUrl()
    await flushPromises()
    modal.vm.close()
    await flushPromises()
    vm.showImportRule()
    await flushPromises()
    modal.vm.rawJson = JSON.stringify({ rules: [{ action: 'route', outbound: 'new-import' }] })
    modal.vm.parseJson()
    resolveImport!(new Response(JSON.stringify({ rules: [{ action: 'route', outbound: 'stale-import' }] })))
    await old
    expect(modal.vm.parsed?.rules?.[0].outbound).toBe('new-import')
    noFullReads()
  })

  it('retries hidden or failed reads, ignores older lookups and keeps unsaved changes on version conflict', async () => {
    const reads: Array<(reply: TransportReply) => void> = []
    transport.setHandler(req => req.url === 'api/config/sections/route' && req.method === 'GET'
      ? new Promise(resolve => { reads.push(resolve) }) : defaultHandler(req))
    const vm = await openRules()
    visibility('hidden')
    reads[0](route('stale'))
    await vi.advanceTimersByTimeAsync(20000)
    expect(vm.sectionReady).toBe(false)
    expect(polls).toBe(1)
    visibility('visible')
    await flushPromises()
    reads[1](fail('route unavailable'))
    await flushPromises()
    expect(vm.errorMessage).toBe('route unavailable')
    await wrapper!.get('button').trigger('click')
    await flushPromises()
    reads[2](route())
    await flushPromises()
    expect(vm.routeVersion).toBe('r1')
    let delayedDefault: ((reply: TransportReply) => void) | undefined
    let pendingSave: ((reply: TransportReply) => void) | undefined
    transport.setHandler(req => {
      if (req.url === 'api/outbounds/options') return new Promise(resolve => { delayedDefault = resolve })
      if (req.url === 'api/config/sections/route') return new Promise(resolve => { pendingSave = resolve })
      return defaultHandler(req)
    })
    vm.showRuleModal(-1)
    await flushPromises()
    vm.showRuleModal(0)
    delayedDefault!(options(['late']))
    await flushPromises()
    expect(vm.ruleModal.index).toBe(0)
    vm.closeRuleModal()
    vm.routeMark = 42
    const attempt = vm.saveConfig()
    await flushPromises()
    vm.routeMark = 84
    pendingSave!(fail('route version conflict', { code: 'CONFIG_SECTION_CONFLICT' }))
    await attempt
    expect(vm.routeMark).toBe(84)
    expect(vm.routeVersion).toBe('r1')
    expect(vm.errorMessage).toContain('conflict')
    expect(transport.find('POST', 'api/config/sections/route')).toHaveLength(1)
    expect(transport.find('GET', 'api/config/sections/route')).toHaveLength(3)
    noFullReads()
  })
})
