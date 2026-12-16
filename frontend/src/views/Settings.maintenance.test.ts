import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { ref } from 'vue'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import Data from '@/store/modules/data'
import Settings from './Settings.vue'
import { installTransport, ok, fail, type TestTransport, type TransportReply } from '@/clients/testTransport'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))
vi.mock('vue-router', async (importOriginal) => {
  const actual = await importOriginal<typeof import('vue-router')>()
  return { ...actual, onBeforeRouteLeave: () => {} }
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

let transport: TestTransport
let wrapper: ReturnType<typeof mount> | null = null
let confirmMock: ReturnType<typeof vi.fn>

const settle = async () => {
  await flushPromises()
  await new Promise(resolve => setTimeout(resolve, 0))
  await flushPromises()
}

const findButton = (label: string) =>
  wrapper!.findAll('button').find(item => item.text().trim() === label)

const button = (label: string) => {
  const found = findButton(label)
  expect(found).toBeTruthy()
  return found!
}

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  confirmMock = vi.fn(() => true)
  vi.stubGlobal('confirm', confirmMock)
  Data().maintenance = false
  transport = installTransport((req) => {
    if (req.method === 'GET' && req.url === 'api/settings') return ok(panelSettings)
    return ok({})
  })
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  vi.unstubAllGlobals()
  transport.restore()
  document.body.innerHTML = ''
})

const mountSettings = async () => {
  wrapper = mount(Settings, {
    attachTo: document.body,
    global: {
      plugins: [antd, i18n],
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
  await settle()
}

describe('Settings maintenance recovery', () => {
  it('offers no manual stop-core control while maintenance is off', async () => {
    await mountSettings()
    expect(findButton(i18n.global.t('actions.startCore'))).toBeUndefined()
    expect(findButton('Stop Core')).toBeUndefined()
    expect(transport.find('POST', 'api/maintenance')).toHaveLength(0)
    expect(confirmMock).not.toHaveBeenCalled()
  })

  it('allows explicit start recovery when maintenance is already true and never auto-starts', async () => {
    Data().maintenance = true
    const pendingBootstrap: Array<(reply: TransportReply) => void> = []
    let resolveMaintenance: ((reply: TransportReply) => void) | undefined
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/settings') return ok(panelSettings)
      if (req.method === 'GET' && req.url === 'api/clients/bootstrap') {
        return new Promise<TransportReply>((resolve) => { pendingBootstrap.push(resolve) })
      }
      if (req.method === 'POST' && req.url === 'api/maintenance') {
        return new Promise<TransportReply>((resolve) => { resolveMaintenance = resolve })
      }
      return ok({})
    })
    await mountSettings()
    expect(transport.find('POST', 'api/maintenance')).toHaveLength(0)
    expect(Data().maintenance).toBe(true)

    void Data().loadClientsBootstrap()
    await settle()
    expect(pendingBootstrap).toHaveLength(1)

    await button(i18n.global.t('actions.startCore')).trigger('click')
    await settle()
    expect(confirmMock).not.toHaveBeenCalled()
    expect(transport.find('POST', 'api/maintenance')[0].data).toBe('enable=false')

    // An older poll with a conflicting value answers while recovery is in flight.
    pendingBootstrap[0](ok({ revision: 'early', maintenance: false }))
    await settle()
    expect(Data().maintenance).toBe(true)

    void Data().loadClientsBootstrap()
    await settle()
    expect(pendingBootstrap).toHaveLength(2)

    resolveMaintenance!(ok({}))
    await settle()
    expect(Data().maintenance).toBe(false)

    pendingBootstrap[1](ok({ revision: 'late', maintenance: true }))
    await settle()
    expect(Data().maintenance).toBe(false)
    expect(findButton(i18n.global.t('actions.startCore'))).toBeUndefined()
    expect(findButton('Stop Core')).toBeUndefined()
    expect(transport.find('POST', 'api/restartApp')).toHaveLength(0)
    expect(transport.find('POST', 'api/restartSb')).toHaveLength(0)
  })

  it('keeps maintenance state and recovery control when starting fails', async () => {
    Data().maintenance = true
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/settings') return ok(panelSettings)
      if (req.method === 'POST' && req.url === 'api/maintenance') return fail('start failed')
      return ok({})
    })
    await mountSettings()
    await button(i18n.global.t('actions.startCore')).trigger('click')
    await settle()
    expect(Data().maintenance).toBe(true)
    expect(findButton(i18n.global.t('actions.startCore'))).toBeTruthy()
    expect(wrapper!.text()).toContain(i18n.global.t('setting.maintenanceOnHint'))
  })
})
