import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { installTransport, ok, fail, type TestTransport, type TransportReply } from '@/clients/testTransport'
import { setAuthenticated, clearAuthenticated } from '@/plugins/auth'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import router from '@/router'
import { legacyPollPath, registerLegacyPollRoute } from './legacyPollFixture'
import Data from '@/store/modules/data'
import Tls from '@/views/Tls.vue'
import CertProvider from '@/layouts/modals/CertProvider.vue'
import Acme from '@/components/tls/Acme.vue'
import OriginCa from '@/components/tls/OriginCa.vue'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

const tls = { id: 1, name: 'first', server: { server_name: 'example.invalid', certificate_provider: 'shared' }, client: { alpn: ['h2'] } }
const provider = { tag: 'shared', type: 'tailscale' }
const page = (name = tls.name) => ({ items: [{ ...tls, name }], inbounds: [{ id: 3, tls_id: 1, tag: 'linked' }], total: 21 })
let transport: TestTransport
let wrapper: VueWrapper | undefined
let oldVisibility: PropertyDescriptor | undefined

const setVisibility = (value: string) => {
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
  setAuthenticated()
  transport = installTransport(req => {
    if (req.url === 'api/clients/bootstrap') return ok({ revision: 'tls', os: 'linux' })
    if (req.url === 'api/tls/page') return ok(page())
    if (req.url === 'api/tls/providerUsage') return ok({ shared: 4 })
    if (req.url === 'api/config/sections/certificate_providers') return ok({ version: 'p1', value: [provider] })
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

const openTls = async (withProviderForm = false) => {
  await router.push('/tls')
  wrapper = mount(Tls, { global: { plugins: [antd, i18n], stubs: { TlsVue: true, CertProviderVue: !withProviderForm, AppIcon: true } } })
  await flushPromises()
  return wrapper.vm as unknown as Record<string, any>
}

const expectBounded = () => {
  expect(transport.find('GET', 'api/load')).toHaveLength(0)
  expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
}

describe('/tls bounded startup and polling', () => {
  it('loads TLS and bootstrap directly, polls at ten seconds, then restores a full load on a legacy route', async () => {
    const vm = await openTls()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    expect(transport.find('GET', 'api/tls/page')[0].params).toMatchObject({ page: 1, limit: 20 })
    expect(vm.tlsInbounds(1)).toEqual(['linked'])
    vm.showModal(1)
    expect(JSON.parse(vm.modal.data)).toEqual(tls)
    expect(vm.providerUsage.shared).toBe(4)
    expectBounded()
    await vi.advanceTimersByTimeAsync(9999)
    expect(transport.find('GET', 'api/tls/page')).toHaveLength(1)
    await vi.advanceTimersByTimeAsync(1)
    expect(transport.find('GET', 'api/tls/page')).toHaveLength(2)
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(2)
    expectBounded()
    wrapper?.unmount()
    wrapper = undefined
    Data().lastLoad = 123
    await router.push(legacyPollPath)
    await flushPromises()
    expect(transport.find('GET', 'api/load')[0].params.lu).toBeUndefined()
    await vi.advanceTimersByTimeAsync(10000)
    expect(transport.find('GET', 'api/tls/page')).toHaveLength(2)
  })

  it('ignores a late hidden-page response after a fresh search', async () => {
    const vm = await openTls()
    let oldReply: ((reply: TransportReply) => void) | undefined
    transport.setHandler(req => {
      if (req.url !== 'api/tls/page') return ok({})
      if (req.params.q === 'new') return ok(page('new'))
      return new Promise<TransportReply>(resolve => { oldReply = resolve })
    })
    await vi.advanceTimersByTimeAsync(10000)
    expect(oldReply).toBeDefined()
    setVisibility('hidden')
    await vi.advanceTimersByTimeAsync(20000)
    expect(transport.find('GET', 'api/tls/page')).toHaveLength(2)
    vm.search = 'new'
    await vi.advanceTimersByTimeAsync(250)
    setVisibility('visible')
    await flushPromises()
    expect(vm.tlsConfigs[0].name).toBe('new')
    oldReply!(ok(page('late')))
    await flushPromises()
    expect(vm.tlsConfigs[0].name).toBe('new')
    expectBounded()
  })

  it('uses whole-resource name checks for cloning and only refreshes after a confirmed save', async () => {
    const vm = await openTls()
    transport.setHandler(req => {
      if (req.url === 'api/tls/page' && req.params.name) return ok({ total: req.params.name === 'first-copy' ? 1 : 0 })
      if (req.url === 'api/tls/page') return ok(page('refreshed'))
      if (req.url === 'api/save') return ok({ saved: true })
      return ok({})
    })
    await vm.clone(tls)
    const write = transport.find('POST', 'api/save')[0]
    const form = new URLSearchParams(String(write.data))
    expect(form.get('response')).toBe('tlsSaved')
    expect(JSON.parse(form.get('data')!)).toMatchObject({ ...tls, id: 0, name: 'first-copy-copy' })
    expect(vm.tlsConfigs[0].name).toBe('refreshed')
    transport.setHandler(() => fail('tls in use'))
    await vm.delTls(1)
    expect(vm.tlsError).toBe('tls in use')
    expect(transport.find('GET', 'api/tls/page')).toHaveLength(4)
    expectBounded()
  })

  it('supplies both certificate forms with HTTP client tags without populating global config', async () => {
    const vm = await openTls(true)
    transport.setHandler(req => {
      if (req.url === 'api/config/sections/basics') return ok({ version: 'basics', value: { http_clients: [{ tag: 'shared-http' }] } })
      return ok({})
    })
    vm.showProviderModal(-1)
    await flushPromises()
    const modal = wrapper!.getComponent(CertProvider)
    expect(modal.getComponent(Acme).props('httpClients')).toEqual(['shared-http'])
    modal.vm.changeType('cloudflare-origin-ca')
    await flushPromises()
    expect(modal.getComponent(OriginCa).props('httpClients')).toEqual(['shared-http'])
    expect(Data().config.http_clients ?? []).toEqual([])
    expectBounded()
  })

  it('blocks a provider removal while a TLS outside the current page still references it', async () => {
    const vm = await openTls()
    await vm.delProvider(0)
    expect(transport.find('POST', 'api/config/sections/certificate_providers')).toHaveLength(0)
    expect(vm.providerError).toBeTruthy()
    expect(vm.providersVersion).toBe('p1')
  })
})
