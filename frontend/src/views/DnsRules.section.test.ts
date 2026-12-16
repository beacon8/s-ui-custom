import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import Data from '@/store/modules/data'
import Dns from './Dns.vue'
import Rules from './Rules.vue'
import { installTransport, ok, fail, type TestTransport, type TransportReply } from '@/clients/testTransport'
import { push } from 'notivue'
import type { Config } from '@/types/config'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))
vi.mock('vue-router', async (importOriginal) => {
  const actual = await importOriginal<typeof import('vue-router')>()
  return {
    ...actual,
    useRoute: () => ({ query: {} }),
    useRouter: () => ({ currentRoute: { value: { query: {} } }, push: vi.fn() }),
  }
})

let transport: TestTransport
let wrapper: ReturnType<typeof mount> | null = null

const settle = async () => {
  await flushPromises()
  await new Promise(resolve => setTimeout(resolve, 0))
  await flushPromises()
}

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  vi.mocked(push.error).mockClear()
  vi.mocked(push.success).mockClear()
  transport = installTransport(() => ok({}))
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
  transport.restore()
})

const saveButton = (w: ReturnType<typeof mount>) => {
  const button = w.findAll('button').find(item => item.text().trim() === 'Save')
  expect(button).toBeTruthy()
  return button!
}

describe('Dns.vue section draft and routing save', () => {
  it('loads only dns+version, survives polling store replacement and saves with explicit apply state', async () => {
    let saveResponse = ok({
      section: 'dns',
      value: { servers: [{ tag: 'dns-a', type: 'udp', server: '203.0.113.99' }], rules: [] },
      version: 'dns-v2',
      apply: { state: 'pending', version: '7' },
    })
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/config/sections/dns') {
        return ok({
          section: 'dns',
          value: { servers: [{ tag: 'dns-a', type: 'udp', server: '203.0.113.10' }], rules: [] },
          version: 'dns-v1',
        })
      }
      if (req.method === 'POST' && req.url === 'api/config/sections/dns') return saveResponse
      return ok({})
    })
    wrapper = mount(Dns, {
      global: { plugins: [antd, i18n], stubs: { DnsVue: true, DnsRuleVue: true, AppIcon: true } },
      attachTo: document.body,
    })
    await settle()
    expect(transport.find('GET', 'api/config/sections/dns')).toHaveLength(1)
    expect(transport.requests.some(r => r.url === 'api/load')).toBe(false)
    expect(wrapper.text()).toContain('203.0.113.10')
    expect(saveButton(wrapper).attributes('disabled')).toBeDefined()

    // Simulate background polling replacing Data().config while editing.
    const vm = wrapper.vm as unknown as Record<string, any>
    vm.dns.servers[0].server = '203.0.113.88'
    await settle()
    Data().setNewData({
      config: {
        log: { level: 'info' },
        dns: { servers: [{ tag: 'polluted', type: 'udp', server: '198.51.100.9' }], rules: [] },
        route: { rules: [], rule_set: [], default_domain_resolver: '' },
        inbounds: [],
        outbounds: [],
        experimental: {},
      } as Config,
    })
    await settle()
    expect((vm.dns.servers[0] as { server: string }).server).toBe('203.0.113.88')
    expect(wrapper.text()).toContain('203.0.113.88')
    expect(wrapper.text()).not.toContain('polluted')
    expect(saveButton(wrapper).attributes('disabled')).toBeUndefined()

    await saveButton(wrapper).trigger('click')
    await settle()
    const posts = transport.find('POST', 'api/config/sections/dns')
    expect(posts).toHaveLength(1)
    expect(posts[0].data).toEqual({
      version: 'dns-v1',
      value: { servers: [{ tag: 'dns-a', type: 'udp', server: '203.0.113.88' }], rules: [] },
    })
    expect(vm.dnsVersion).toBe('dns-v2')
    expect(vm.saveNotice).toBe('Saved; waiting to apply')
    expect(vm.applyAlertType).toBe('warning')
    expect(wrapper.text()).toContain('Saved; waiting to apply')
    expect(vi.mocked(push.success)).toHaveBeenCalledWith(expect.objectContaining({ message: 'Saved; waiting to apply' }))

    // Conflict keeps the edited form and old baseline version, allowing retry.
    saveResponse = fail('config section dns changed since it was loaded; reload the section and retry', { code: 'CONFIG_SECTION_CONFLICT', field: 'version' })
    vi.mocked(push.success).mockClear()
    vi.mocked(push.error).mockClear()
    vm.dns.servers[0].server = '203.0.113.100'
    await settle()
    await saveButton(wrapper).trigger('click')
    await settle()
    const conflictPosts = transport.find('POST', 'api/config/sections/dns')
    expect(conflictPosts).toHaveLength(2)
    expect((conflictPosts[1].data as { version: string }).version).toBe('dns-v2')
    expect((vm.dns.servers[0] as { server: string }).server).toBe('203.0.113.100')
    expect(vm.dnsVersion).toBe('dns-v2')
    expect(vm.errorMessage).toContain('changed since it was loaded')
    expect(wrapper.text()).toContain('changed since it was loaded')
    expect(vm.saveNotice).toBe('')
    expect(vi.mocked(push.success)).not.toHaveBeenCalled()
    expect(vi.mocked(push.error)).toHaveBeenCalled()
    expect(saveButton(wrapper).attributes('disabled')).toBeUndefined()

    // A saved config whose core apply failed still reports saved-but-not-applied.
    saveResponse = ok({
      section: 'dns',
      value: { servers: [{ tag: 'dns-a', type: 'udp', server: '203.0.113.100' }], rules: [] },
      version: 'dns-v3',
      apply: { state: 'failed', version: '8' },
    })
    await saveButton(wrapper).trigger('click')
    await settle()
    expect(vm.dnsVersion).toBe('dns-v3')
    expect(vm.applyAlertType).toBe('error')
    expect(vm.saveNotice).toBe('Save success · Apply failed')
    expect(wrapper.text()).toContain('Save success · Apply failed')
  })
})

describe('Rules.vue section draft and route save', () => {
  it('loads only route+version, isolates polling and keeps draft on conflict', async () => {
    let saveResponse = ok({
      section: 'route',
      value: { final: 'direct', rules: [{ action: 'sniff' }, { domain_suffix: ['base.example'], action: 'route', outbound: 'direct' }], rule_set: [], default_mark: 123 },
      version: 'route-v2',
      apply: { state: 'applied', version: '9' },
    })
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/config/sections/route') {
        return ok({
          section: 'route',
          value: { final: 'direct', rules: [{ action: 'sniff' }, { domain_suffix: ['base.example'], action: 'route', outbound: 'direct' }], rule_set: [] },
          version: 'route-v1',
        })
      }
      if (req.method === 'POST' && req.url === 'api/config/sections/route') return saveResponse
      return ok({})
    })
    wrapper = mount(Rules, {
      global: {
        plugins: [antd, i18n],
        stubs: { RuleVue: true, RulesetVue: true, RulesetImport: true, RulesetPreset: true, RuleImport: true, AppIcon: true },
      },
      attachTo: document.body,
    })
    await settle()
    expect(transport.find('GET', 'api/config/sections/route')).toHaveLength(1)
    expect(transport.requests.some(r => r.url === 'api/load')).toBe(false)
    expect(wrapper.text()).toContain('base.example')
    expect(saveButton(wrapper).attributes('disabled')).toBeDefined()

    const vm = wrapper.vm as unknown as Record<string, any>
    vm.routeMark = 123
    await settle()
    Data().setNewData({
      config: {
        log: { level: 'info' },
        dns: { servers: [{ tag: 'dns-polluted', type: 'udp' }], rules: [] },
        route: { final: 'polluted-final', rules: [{ domain_suffix: ['polluted.example'], action: 'route', outbound: 'direct' }], rule_set: [], default_domain_resolver: '' },
        inbounds: [],
        outbounds: [],
        experimental: {},
      } as unknown as Config,
    })
    await settle()
    expect(vm.route.final).toBe('direct')
    expect(vm.route.default_mark).toBe(123)
    expect(wrapper.text()).not.toContain('polluted.example')
    expect(saveButton(wrapper).attributes('disabled')).toBeUndefined()

    await saveButton(wrapper).trigger('click')
    await settle()
    const posts = transport.find('POST', 'api/config/sections/route')
    expect(posts).toHaveLength(1)
    expect((posts[0].data as { version: string }).version).toBe('route-v1')
    const savedValue = (posts[0].data as { value: Record<string, unknown> }).value
    expect(savedValue.default_mark).toBe(123)
    expect(JSON.stringify(savedValue.rules)).toContain('base.example')
    expect(vm.routeVersion).toBe('route-v2')
    expect(vm.saveNotice).toBe('Save success · Applied')
    expect(vm.applyAlertType).toBe('success')
    expect(wrapper.text()).toContain('Save success · Applied')
    expect(vi.mocked(push.success)).toHaveBeenCalled()

    saveResponse = fail('config section route changed since it was loaded; reload the section and retry', { code: 'CONFIG_SECTION_CONFLICT', field: 'version' })
    vi.mocked(push.success).mockClear()
    vi.mocked(push.error).mockClear()
    vm.routeMark = 456
    await settle()
    await saveButton(wrapper).trigger('click')
    await settle()
    const conflictPosts = transport.find('POST', 'api/config/sections/route')
    expect(conflictPosts).toHaveLength(2)
    expect((conflictPosts[1].data as { version: string }).version).toBe('route-v2')
    expect(vm.route.default_mark).toBe(456)
    expect(vm.routeVersion).toBe('route-v2')
    expect(vm.errorMessage).toContain('changed since it was loaded')
    expect(wrapper.text()).toContain('changed since it was loaded')
    expect(vm.saveNotice).toBe('')
    expect(vi.mocked(push.success)).not.toHaveBeenCalled()
    expect(vi.mocked(push.error)).toHaveBeenCalled()
  })
})

describe('Dns.vue and Rules.vue in-flight response and initial baseline guards', () => {
  it('blocks editing/submitting before the first dns version and retries after a load failure without rebind text', async () => {
    let getAttempts = 0
    let resolveRetry: ((reply: TransportReply) => void) | null = null
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/config/sections/dns') {
        getAttempts++
        if (getAttempts === 1) return fail('', null)
        return new Promise<TransportReply>(resolve => { resolveRetry = resolve })
      }
      if (req.method === 'POST' && req.url === 'api/config/sections/dns') {
        return ok({ section: 'dns', value: req.data && (req.data as { value: unknown }).value, version: 'dns-v2', apply: { state: 'pending' } })
      }
      return ok({})
    })
    wrapper = mount(Dns, {
      global: { plugins: [antd, i18n], stubs: { DnsVue: true, DnsRuleVue: true, AppIcon: true } },
      attachTo: document.body,
    })
    await settle()
    const vm = wrapper.vm as unknown as Record<string, any>
    expect(transport.find('GET', 'api/config/sections/dns')).toHaveLength(1)
    expect(vm.sectionReady).toBe(false)
    expect(vm.dnsVersion).toBe('')
    expect(wrapper.text()).toContain('failed')
    expect(wrapper.text().toLowerCase()).not.toContain('precheck')
    expect(wrapper.text().toLowerCase()).not.toContain('rebind')
    expect(wrapper.findAll('button').some(b => b.text().trim() === 'Save')).toBe(false)
    // Modal/edit helpers are inert before a version exists.
    vm.showDnsModal(-1)
    vm.saveDnsModal({ tag: 'blocked', type: 'udp', server: '203.0.113.5' })
    vm.finalDns = 'blocked'
    await settle()
    expect(vm.dns.servers).toEqual([])
    expect(vm.dns.final).toBeUndefined()
    await vm.saveConfig()
    expect(transport.find('POST', 'api/config/sections/dns')).toHaveLength(0)

    const retry = wrapper.findAll('button').find(b => b.text().trim() === 'Refresh')
    expect(retry).toBeTruthy()
    await retry!.trigger('click')
    await settle()
    expect(transport.find('GET', 'api/config/sections/dns')).toHaveLength(2)
    expect(resolveRetry).not.toBeNull()
    resolveRetry!(ok({
      section: 'dns',
      value: { servers: [{ tag: 'dns-a', type: 'udp', server: '203.0.113.10' }], rules: [] },
      version: 'dns-v1',
    }))
    await settle()
    expect(vm.sectionReady).toBe(true)
    expect(vm.dnsVersion).toBe('dns-v1')
    expect(wrapper.text()).toContain('203.0.113.10')
    expect(wrapper.findAll('button').some(b => b.text().trim() === 'Save')).toBe(true)
  })

  it('keeps a newer dns edit made while save is in flight, updates the saved baseline/version, and uses it next save', async () => {
    let resolveSave: ((reply: TransportReply) => void) | null = null
    let postCount = 0
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/config/sections/dns') {
        return ok({
          section: 'dns',
          value: { servers: [{ tag: 'dns-a', type: 'udp', server: '203.0.113.10' }], rules: [] },
          version: 'dns-v1',
        })
      }
      if (req.method === 'POST' && req.url === 'api/config/sections/dns') {
        postCount++
        const value = (req.data as { value: { servers: Array<{ server: string }> } }).value
        if (postCount === 1) return new Promise<TransportReply>(resolve => { resolveSave = resolve })
        return ok({ section: 'dns', value, version: 'dns-v3', apply: { state: 'applied', version: '9' } })
      }
      return ok({})
    })
    wrapper = mount(Dns, {
      global: { plugins: [antd, i18n], stubs: { DnsVue: true, DnsRuleVue: true, AppIcon: true } },
      attachTo: document.body,
    })
    await settle()
    const vm = wrapper.vm as unknown as Record<string, any>
    vm.dns.servers[0].server = '203.0.113.88'
    await settle()
    await saveButton(wrapper).trigger('click')
    await settle()
    expect(transport.find('POST', 'api/config/sections/dns')).toHaveLength(1)
    expect((transport.find('POST', 'api/config/sections/dns')[0].data as { version: string }).version).toBe('dns-v1')
    expect(vm.loading).toBe(true)

    // New edit arrives before the older confirmation response.
    vm.dns.servers[0].server = '203.0.113.77'
    await settle()
    resolveSave!(ok({
      section: 'dns',
      value: { servers: [{ tag: 'dns-a', type: 'udp', server: '203.0.113.88' }], rules: [] },
      version: 'dns-v2',
      apply: { state: 'pending', version: '8' },
    }))
    await settle()
    expect((vm.dns.servers[0] as { server: string }).server).toBe('203.0.113.77')
    expect((vm.savedDns.servers[0] as { server: string }).server).toBe('203.0.113.88')
    expect(vm.dnsVersion).toBe('dns-v2')
    expect(vm.loading).toBe(false)
    expect(vm.stateChange).toBe(false)
    expect(saveButton(wrapper).attributes('disabled')).toBeUndefined()
    expect(vm.saveNotice).toBe('Saved; waiting to apply')
    expect(wrapper.text()).toContain('203.0.113.77')

    await saveButton(wrapper).trigger('click')
    await settle()
    const posts = transport.find('POST', 'api/config/sections/dns')
    expect(posts).toHaveLength(2)
    expect(posts[1].data).toEqual({
      version: 'dns-v2',
      value: { servers: [{ tag: 'dns-a', type: 'udp', server: '203.0.113.77' }], rules: [] },
    })
    expect(vm.dnsVersion).toBe('dns-v3')
    expect(vm.stateChange).toBe(true)
    expect(saveButton(wrapper).attributes('disabled')).toBeDefined()
  })

  it('keeps a newer route edit during save, exposes save busy state and retries initial route load', async () => {
    let getAttempts = 0
    let resolveGet: ((reply: TransportReply) => void) | null = null
    let resolveSave: ((reply: TransportReply) => void) | null = null
    let postCount = 0
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/config/sections/route') {
        getAttempts++
        if (getAttempts === 1) return new Promise<TransportReply>(resolve => { resolveGet = resolve })
        return ok({
          section: 'route',
          value: { final: 'direct', rules: [{ action: 'sniff' }], rule_set: [] },
          version: 'route-v1',
        })
      }
      if (req.method === 'POST' && req.url === 'api/config/sections/route') {
        postCount++
        const data = req.data as { value: Record<string, unknown>; version: string }
        if (postCount === 1) return new Promise<TransportReply>(resolve => { resolveSave = resolve })
        return ok({ section: 'route', value: data.value, version: 'route-v3', apply: { state: 'applied', version: '10' } })
      }
      return ok({})
    })
    wrapper = mount(Rules, {
      global: {
        plugins: [antd, i18n],
        stubs: { RuleVue: true, RulesetVue: true, RulesetImport: true, RulesetPreset: true, RuleImport: true, AppIcon: true },
      },
      attachTo: document.body,
    })
    await settle()
    const vm = wrapper.vm as unknown as Record<string, any>
    expect(vm.sectionReady).toBe(false)
    expect(wrapper.findAll('button').some(b => b.text().trim() === 'Save')).toBe(false)
    vm.showRuleModal(-1)
    expect(vm.ruleModal.visible).toBe(false)
    vm.routeMark = 111
    expect(vm.route.default_mark).toBeUndefined()
    await vm.saveConfig()
    expect(transport.find('POST', 'api/config/sections/route')).toHaveLength(0)
    expect(resolveGet).not.toBeNull()
    resolveGet!(fail('route load failed', null))
    await settle()
    expect(vm.sectionReady).toBe(false)
    expect(vm.routeVersion).toBe('')
    expect(vm.errorMessage).toBe('route load failed')
    expect(wrapper.text()).toContain('route load failed')
    expect(wrapper.text().toLowerCase()).not.toContain('rebind')
    const retry = wrapper.findAll('button').find(b => b.text().trim() === 'Refresh')
    expect(retry).toBeTruthy()
    await retry!.trigger('click')
    await settle()
    expect(transport.find('GET', 'api/config/sections/route')).toHaveLength(2)
    expect(vm.sectionReady).toBe(true)
    expect(vm.routeVersion).toBe('route-v1')
    expect(saveButton(wrapper).attributes('disabled')).toBeDefined()

    vm.routeMark = 123
    await settle()
    await saveButton(wrapper).trigger('click')
    await settle()
    expect(transport.find('POST', 'api/config/sections/route')).toHaveLength(1)
    expect(vm.loading).toBe(true)
    expect(saveButton(wrapper).classes()).toContain('ant-btn-loading')
    expect(saveButton(wrapper).attributes('disabled')).toBeDefined()
    // Edit route again while the first save response is delayed.
    vm.routeMark = 456
    await settle()
    resolveSave!(ok({
      section: 'route',
      value: { final: 'direct', rules: [{ action: 'sniff' }], rule_set: [], default_mark: 123 },
      version: 'route-v2',
      apply: { state: 'applied', version: '9' },
    }))
    await settle()
    expect(vm.route.default_mark).toBe(456)
    expect(vm.savedRoute.default_mark).toBe(123)
    expect(vm.routeVersion).toBe('route-v2')
    expect(vm.loading).toBe(false)
    expect(vm.stateChange).toBe(false)
    expect(saveButton(wrapper).classes()).not.toContain('ant-btn-loading')
    expect(saveButton(wrapper).attributes('disabled')).toBeUndefined()

    await saveButton(wrapper).trigger('click')
    await settle()
    const posts = transport.find('POST', 'api/config/sections/route')
    expect(posts).toHaveLength(2)
    expect((posts[1].data as { version: string }).version).toBe('route-v2')
    expect((posts[1].data as { value: { default_mark: number } }).value.default_mark).toBe(456)
    expect(vm.routeVersion).toBe('route-v3')
    expect(vm.stateChange).toBe(true)
  })

  it('keeps draft and baseline untouched on delayed conflict while a newer edit exists', async () => {
    let resolveConflict: ((reply: TransportReply) => void) | null = null
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/config/sections/route') {
        return ok({
          section: 'route',
          value: { final: 'direct', rules: [{ action: 'sniff' }], rule_set: [] },
          version: 'route-v1',
        })
      }
      if (req.method === 'POST' && req.url === 'api/config/sections/route') {
        return new Promise<TransportReply>(resolve => { resolveConflict = resolve })
      }
      return ok({})
    })
    wrapper = mount(Rules, {
      global: {
        plugins: [antd, i18n],
        stubs: { RuleVue: true, RulesetVue: true, RulesetImport: true, RulesetPreset: true, RuleImport: true, AppIcon: true },
      },
      attachTo: document.body,
    })
    await settle()
    const vm = wrapper.vm as unknown as Record<string, any>
    vm.routeMark = 123
    await settle()
    await saveButton(wrapper).trigger('click')
    await settle()
    vm.routeMark = 789
    await settle()
    resolveConflict!(fail('route conflict remote changed', { code: 'CONFIG_SECTION_CONFLICT', field: 'version' }))
    await settle()
    expect(vm.route.default_mark).toBe(789)
    expect(vm.savedRoute.default_mark).toBeUndefined()
    expect(vm.routeVersion).toBe('route-v1')
    expect(vm.loading).toBe(false)
    expect(vm.stateChange).toBe(false)
    expect(vm.errorMessage).toBe('route conflict remote changed')
    expect(saveButton(wrapper).attributes('disabled')).toBeUndefined()
    expect(transport.find('POST', 'api/config/sections/route')).toHaveLength(1)
  })
})
