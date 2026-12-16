import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { flushPromises, mount } from '@vue/test-utils'
import { ref } from 'vue'
import { RouterView } from 'vue-router'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import { installTransport, ok, fail, type TestTransport, type TransportReply } from '@/clients/testTransport'
import { setAuthenticated, clearAuthenticated } from '@/plugins/auth'
import { logout } from '@/plugins/httputil'
import Data from '@/store/modules/data'
import router from '@/router'
import { legacyPollPath, registerLegacyPollRoute } from './legacyPollFixture'
import Settings from '@/views/Settings.vue'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

const bootstrapReply = (maintenance = false) => ok({
  revision: maintenance ? 'r-maint' : 'r-run',
  maintenance,
  subURI: 'https://sub/',
  enableTraffic: true,
  os: 'linux',
})

const panelSettings = {
  webListen: '',
  webDomain: '',
  webPort: '2095',
  webCertFile: '',
  webKeyFile: '',
  webPath: '/app/',
  webURI: '',
  serviceCode: '',
  sessionMaxAge: '0',
  trafficAge: '30',
  statsBucketSeconds: '60',
  ipv4Prefix: '32',
  ipv6Prefix: '64',
  ipLimitDryRun: 'false',
  timeLocation: 'Asia/Tehran',
  subListen: '',
  subPort: '2096',
  subPath: '/sub/',
  subDomain: '',
  subCertFile: '',
  subKeyFile: '',
  subUpdates: '12',
  subEncode: 'true',
  subShowInfo: 'false',
  subRemarkPrefix: 'true',
  subURI: '',
  subCustomHeaders: '',
  subJsonExt: '',
  subClashExt: '',
  subClashNoDefGrp: 'false',
  subClashSprtAll: 'false',
  subClashUdp: 'false',
  globalReset: '',
}

const summary = () => ({
  user: { count: 1, items: ['user-1'] },
  inbound: { count: 0, items: [] },
  outbound: { count: 0, items: [] },
})

const restoreVisibility = (descriptor: PropertyDescriptor | undefined) => {
  if (descriptor) Object.defineProperty(document, 'visibilityState', descriptor)
  else Reflect.deleteProperty(document, 'visibilityState')
}

let transport: TestTransport
let visibilityDescriptor: PropertyDescriptor | undefined
let view: ReturnType<typeof mount> | undefined

let removeLegacyRoute: () => void

beforeEach(() => {
  removeLegacyRoute = registerLegacyPollRoute(router)
  vi.useFakeTimers()
  visibilityDescriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState')
  setActivePinia(createPinia())
  localStorage.clear()
  localStorage.setItem('locale', 'en')
  setAuthenticated()
  transport = installTransport((req) => {
    if (req.url === 'api/clients/bootstrap') return bootstrapReply(true)
    if (req.url === 'api/onlineSummary') return ok(summary())
    if (req.url === 'api/onlines') return ok({ user: ['legacy-user'], inbound: [], outbound: [] })
    if (req.url === 'api/load') {
      return ok({ config: {}, maintenance: false, outbounds: [{ id: 1, tag: 'old' }], onlines: { user: ['legacy-user'] } })
    }
    return ok({})
  })
})

afterEach(async () => {
  view?.unmount()
  view = undefined
  clearAuthenticated()
  await router.push('/login').catch(() => {})
  removeLegacyRoute()
  restoreVisibility(visibilityDescriptor)
  vi.useRealTimers()
  transport.restore()
})

describe('router bounded polling for admins and settings routes', () => {
  it.each(['/admins', '/settings'])('polls only clients/bootstrap on direct entry to %s and every 10s', async (path) => {
    await router.push(path)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlineSummary')).toHaveLength(0)
    expect(Data().maintenance).toBe(true)
    expect(Data().clientRevision).toBe('r-maint')

    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(2)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlineSummary')).toHaveLength(0)
  })

  it('switches with one timer and keeps legacy, home, clients and outbounds compatibility', async () => {
    await router.push(legacyPollPath)
    await flushPromises()
    expect(transport.find('GET', 'api/load')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')[0].params.lu).toBeUndefined()

    transport.reset()
    await router.push('/admins')
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(2)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)

    transport.reset()
    await router.push('/settings')
    await flushPromises()
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)

    transport.reset()
    await router.push('/clients')
    await flushPromises()
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)

    transport.reset()
    await router.push('/outbounds')
    await flushPromises()
    expect(transport.requests.map(req => req.url)).toEqual(['api/clients/bootstrap'])
    await vi.advanceTimersByTimeAsync(20000)
    await flushPromises()
    expect(transport.requests.map(req => req.url)).toEqual(Array(3).fill('api/clients/bootstrap'))

    transport.reset()
    await router.push(legacyPollPath)
    await flushPromises()
    expect(transport.find('GET', 'api/load')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')[0].params.lu).toBeUndefined()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('GET', 'api/load')).toHaveLength(2)

    transport.reset()
    await router.push('/')
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    expect(transport.find('GET', 'api/onlineSummary')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(2)
    expect(transport.find('GET', 'api/onlineSummary')).toHaveLength(2)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
  })

  it('requests only settings on save and keeps bounded polling after a lost reply and a manual retry', async () => {
    let loseReply = true
    transport.setHandler((req) => {
      if (req.url === 'api/clients/bootstrap') return bootstrapReply(false)
      if (req.url === 'api/status') return ok({ sbd: { running: true, maintenance: false } })
      if (req.method === 'GET' && req.url === 'api/settings') return ok(panelSettings)
      if (req.method === 'POST' && req.url === 'api/save') {
        if (loseReply) return { networkError: true, data: null }
        return ok({ settings: { ...panelSettings, webListen: '0.0.0.0', subRemarkPrefix: 'false' } })
      }
      return ok({})
    })
    await router.push('/settings')
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)

    view = mount(RouterView, {
      global: {
        plugins: [router, antd, i18n],
        provide: { loading: ref(false) },
        stubs: {
          TokenModal: true,
          SubJsonExtVue: true,
          SubClashExtVue: true,
          BackupPanel: true,
          AppIcon: true,
        },
      },
    })
    await flushPromises()
    expect(transport.find('GET', 'api/settings')).toHaveLength(1)
    expect(transport.find('GET', 'api/status')[0].params).toEqual({ r: 'sbd' })
    expect(transport.find('GET', 'api/checkUpdate')).toHaveLength(1)
    const wrapper = view.getComponent(Settings)
    const vm = wrapper.vm as unknown as { settings: Record<string, string> }
    vm.settings.webListen = '0.0.0.0'
    vm.settings.subRemarkPrefix = 'false'
    await flushPromises()
    const saveButton = () => wrapper.findAll('button').find(item => item.text().trim() === i18n.global.t('actions.save'))!
    expect(saveButton().attributes('disabled')).toBeUndefined()
    await saveButton().trigger('click')
    await flushPromises()
    const requests = transport.find('POST', 'api/save')
    expect(requests).toHaveLength(1)
    const form = new URLSearchParams(String(requests[0].data))
    expect(form.get('response')).toBe('settings')
    expect(form.get('object')).toBe('settings')
    expect(form.get('action')).toBe('set')
    expect(JSON.parse(form.get('data')!).subRemarkPrefix).toBe('false')
    expect(saveButton().attributes('disabled')).toBeUndefined()

    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('POST', 'api/save')).toHaveLength(1)
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(2)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)

    loseReply = false
    await saveButton().trigger('click')
    await flushPromises()
    expect(transport.find('POST', 'api/save')).toHaveLength(2)
    expect(saveButton().attributes('disabled')).toBeDefined()

    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('POST', 'api/save')).toHaveLength(2)
    expect(transport.find('GET', 'api/settings')).toHaveLength(1)
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(3)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
    await router.push('/outbounds')
    await flushPromises()
    expect(view.findComponent(Settings).exists()).toBe(false)
  })

  it('recovers after a failed bootstrap without falling back to api/load or api/onlines', async () => {
    let failed = true
    transport.setHandler((req) => {
      if (req.url === 'api/clients/bootstrap') {
        return failed ? fail('down', null, 503) : bootstrapReply(true)
      }
      return ok({})
    })
    await router.push('/settings')
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
    expect(Data().maintenance).toBe(false)

    failed = false
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(2)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
    expect(Data().maintenance).toBe(true)
    expect(Data().clientRevision).toBe('r-maint')
  })

  it('pauses while hidden, drops late replies and resumes with bounded polling', async () => {
    const pending: Array<{ url: string; resolve: (reply: TransportReply) => void }> = []
    transport.setHandler((req) => {
      if (req.url === 'api/clients/bootstrap') {
        return new Promise<TransportReply>((resolve) => { pending.push({ url: req.url, resolve }) })
      }
      return ok({})
    })
    await router.push('/settings')
    await flushPromises()
    expect(pending).toHaveLength(1)

    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => 'hidden' })
    document.dispatchEvent(new Event('visibilitychange'))
    pending[0].resolve(bootstrapReply(true))
    await flushPromises()
    expect(Data().maintenance).toBe(false)
    expect(Data().clientRevision).toBe('')
    await vi.advanceTimersByTimeAsync(30000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)

    transport.setHandler((req) => {
      if (req.url === 'api/clients/bootstrap') return bootstrapReply(true)
      return ok({})
    })
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => 'visible' })
    document.dispatchEvent(new Event('visibilitychange'))
    await flushPromises()
    expect(Data().maintenance).toBe(true)
    expect(Data().clientRevision).toBe('r-maint')
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(3)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
  })

  it('stops on logout and ignores late replies from the previous route', async () => {
    let resolveBootstrap: ((value: TransportReply) => void) | undefined
    transport.setHandler((req) => {
      if (req.url === 'api/clients/bootstrap') {
        if (resolveBootstrap) return ok({ revision: 'outbounds-current', maintenance: false })
        return new Promise<TransportReply>((resolve) => { resolveBootstrap = resolve })
      }
      return ok({})
    })
    await router.push('/admins')
    await flushPromises()
    expect(resolveBootstrap).toBeTruthy()

    await logout()
    await flushPromises()
    expect(transport.find('GET', 'api/logout')).toHaveLength(1)
    expect(router.currentRoute.value.path).toBe('/login')
    resolveBootstrap!(bootstrapReply(true))
    await flushPromises()
    expect(Data().maintenance).toBe(false)
    expect(Data().clientRevision).toBe('')
    await vi.advanceTimersByTimeAsync(30000)
    await flushPromises()
    expect(transport.find('GET', 'api/clients/bootstrap')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)

    // Leaving settings for outbounds unmounts the page and drops its in-flight
    // bootstrap; returning to a legacy page does a fresh full reload.
    setAuthenticated()
    resolveBootstrap = undefined
    await router.push('/settings')
    await flushPromises()
    expect(resolveBootstrap).toBeTruthy()
    await router.push('/outbounds')
    await flushPromises()
    resolveBootstrap!(bootstrapReply(true))
    await flushPromises()
    expect(Data().maintenance).toBe(false)
    expect(Data().clientRevision).toBe('outbounds-current')
    expect(transport.requests.some(r => r.url === 'api/load' || r.url === 'api/onlines')).toBe(false)

    let resolveLoad: ((value: TransportReply) => void) | undefined
    transport.setHandler((req) => {
      if (req.url === 'api/load') {
        return new Promise<TransportReply>((resolve) => { resolveLoad = resolve })
      }
      return ok({})
    })
    await router.push(legacyPollPath)
    await flushPromises()
    expect(resolveLoad).toBeTruthy()
    expect(transport.find('GET', 'api/load')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')[0].params.lu).toBeUndefined()
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
    resolveLoad!(ok({ config: {}, maintenance: true, outbounds: [{ id: 2, tag: 'fresh' }] }))
    await flushPromises()
    expect(Data().outbounds).toEqual([{ id: 2, tag: 'fresh' }])
    expect(Data().maintenance).toBe(true)
  })
})
