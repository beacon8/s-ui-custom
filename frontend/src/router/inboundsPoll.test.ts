import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { RouterView } from 'vue-router'
import { Switch } from 'ant-design-vue'
import { setAuthenticated, clearAuthenticated } from '@/plugins/auth'
import { installTransport, ok, fail, type TestTransport, type TransportReply } from '@/clients/testTransport'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import router from '@/router'
import { legacyPollPath, registerLegacyPollRoute } from './legacyPollFixture'
import Data from '@/store/modules/data'
import Inbounds from '@/views/Inbounds.vue'
import { createInbound } from '@/types/inbounds'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

const pagePath = 'api/inbounds/page'
const bootstrapPath = 'api/clients/bootstrap'
const page = (tag = 'visible-inbound', enable = true) => ok({
  items: [{ id: 1, tag, type: 'socks', enable, tls_id: 0, userCount: 0, online: false }],
  total: 1,
  totalAll: 1,
  types: ['socks'],
})
const detail = createInbound('socks', { id: 1, tag: 'visible-inbound', enable: true, listen_port: 1080 })
let transport: TestTransport
let root: ReturnType<typeof mount> | undefined
let oldHidden: PropertyDescriptor | undefined

const setHidden = async (value: boolean) => {
  Object.defineProperty(document, 'hidden', { configurable: true, value })
  document.dispatchEvent(new Event('visibilitychange'))
  await flushPromises()
}

const noFullReads = () => {
  const paths = ['api/load', 'api/onlines', 'api/clients', 'api/tls', 'api/endpoints', 'api/outbounds']
  expect(transport.requests.filter(req => paths.includes(req.url) || (req.url === 'api/inbounds' && !req.params.id))).toEqual([])
}

let removeLegacyRoute: () => void

beforeEach(() => {
  removeLegacyRoute = registerLegacyPollRoute(router)
  vi.useFakeTimers()
  oldHidden = Object.getOwnPropertyDescriptor(document, 'hidden')
  Object.defineProperty(document, 'hidden', { configurable: true, value: false })
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  setAuthenticated()
  transport = installTransport(req => {
    if (req.url === bootstrapPath) return ok({ revision: 'inbounds', maintenance: false, enableTraffic: true })
    if (req.url === pagePath) return page()
    if (req.url === 'api/status') return ok({ sbd: { running: true, maintenance: false } })
    return ok({})
  })
})

afterEach(async () => {
  root?.unmount()
  root = undefined
  clearAuthenticated()
  await router.push('/login')
  removeLegacyRoute()
  if (oldHidden) Object.defineProperty(document, 'hidden', oldHidden)
  else Reflect.deleteProperty(document, 'hidden')
  transport.restore()
  vi.useRealTimers()
})

const openInbounds = async () => {
  await router.push('/inbounds')
  root = mount(RouterView, {
    global: {
      plugins: [router, antd, i18n],
      stubs: { Teleport: true, InboundVue: true, Stats: true, Sessions: true, AppIcon: true, UpdateModal: true },
    },
  })
  await flushPromises()
  return root.getComponent(Inbounds)
}

describe('/inbounds bounded route and mounted view', () => {
  it('uses only bounded data at cold entry and on ten-second rounds, pauses while hidden and discards a late page', async () => {
    const view = await openInbounds()
    expect(router.currentRoute.value.meta.boundedBootstrap).toBe(true)
    expect(Data().inbounds).toEqual([])
    expect(Data().clients).toEqual([])
    expect(Data().tlsConfigs).toEqual([])
    expect(Data().endpoints).toEqual([])
    expect(view.text()).toContain('visible-inbound')
    expect(transport.find('GET', bootstrapPath)).toHaveLength(1)
    expect(transport.find('GET', pagePath)).toHaveLength(1)
    noFullReads()

    await vi.advanceTimersByTimeAsync(10000)
    expect(transport.find('GET', bootstrapPath)).toHaveLength(2)
    expect(transport.find('GET', pagePath)).toHaveLength(2)
    let finishPage!: (reply: TransportReply) => void
    transport.setHandler(req => {
      if (req.url === pagePath) return new Promise(resolve => { finishPage = resolve })
      if (req.url === bootstrapPath) return ok({ maintenance: false })
      return ok({})
    })
    await vi.advanceTimersByTimeAsync(10000)
    expect(transport.find('GET', pagePath)).toHaveLength(3)
    await setHidden(true)
    finishPage(page('late-hidden'))
    await vi.advanceTimersByTimeAsync(20000)
    expect(view.text()).not.toContain('late-hidden')
    expect(transport.find('GET', bootstrapPath)).toHaveLength(3)
    expect(transport.find('GET', pagePath)).toHaveLength(3)

    transport.setHandler(req => req.url === pagePath ? page('resumed') : ok({ maintenance: false }))
    await setHidden(false)
    expect(view.text()).toContain('resumed')
    expect(transport.find('GET', bootstrapPath)).toHaveLength(4)
    expect(transport.find('GET', pagePath)).toHaveLength(4)
    noFullReads()
  })

  it('retries a failed page, refreshes after a compact write and keeps the first full reload limited to the legacy route', async () => {
    let firstPage = true
    let enabled = true
    transport.setHandler(req => {
      if (req.url === pagePath) {
        if (firstPage) {
          firstPage = false
          return fail('temporary page error', null, 503)
        }
        return page('visible-inbound', enabled)
      }
      if (req.url === bootstrapPath) return ok({ revision: 'inbounds', maintenance: false })
      if (req.url === 'api/inbounds' && req.params.id === '1') return ok({ inbounds: [detail] })
      if (req.url === 'api/save') {
        const form = new URLSearchParams(String(req.data))
        expect(form.get('object')).toBe('inbounds')
        expect(form.get('action')).toBe('edit')
        expect(form.get('response')).toBe('inboundSaved')
        expect(JSON.parse(form.get('data')!)).toMatchObject({ id: 1, enable: false, listen_port: 1080 })
        enabled = false
        return ok({ saved: true, apply: { state: 'pending', version: '12' } })
      }
      if (req.url === 'api/load') return ok({ config: {}, clients: [], inbounds: [], services: [] })
      if (req.url === 'api/status') return ok({ sbd: { running: true, maintenance: false } })
      return ok({})
    })
    const view = await openInbounds()
    expect(view.text()).toContain('temporary page error')
    await view.findAll('button').find(button => button.text() === i18n.global.t('ui.dbAdmin.refresh'))!.trigger('click')
    await flushPromises()
    expect(view.text()).toContain('visible-inbound')
    expect(transport.find('GET', pagePath)).toHaveLength(2)
    noFullReads()

    transport.reset()
    view.getComponent(Switch).vm.$emit('change', false)
    await flushPromises()
    expect(transport.requests.map(req => `${req.method} ${req.url}`)).toEqual([
      'GET api/inbounds', 'POST api/save', 'GET api/inbounds/page',
    ])
    expect(view.text()).toContain(i18n.global.t('client.applyPendingSaved'))
    expect(view.getComponent(Switch).props('checked')).toBe(false)
    noFullReads()

    Data().lastLoad = 12345
    transport.reset()
    await router.push(legacyPollPath)
    await flushPromises()
    expect(root!.findComponent(Inbounds).exists()).toBe(false)
    const legacyReads = transport.find('GET', 'api/load')
    expect(legacyReads).toHaveLength(1)
    expect(legacyReads[0].params.lu).toBeUndefined()
    await vi.advanceTimersByTimeAsync(10000)
    expect(transport.find('GET', pagePath)).toHaveLength(0)
    expect(transport.find('GET', 'api/load')).toHaveLength(2)

    transport.reset()
    await router.push('/inbounds')
    await flushPromises()
    expect(root!.getComponent(Inbounds).text()).toContain('visible-inbound')
    await vi.advanceTimersByTimeAsync(10000)
    expect(transport.find('GET', pagePath)).toHaveLength(2)
    expect(transport.find('GET', bootstrapPath)).toHaveLength(2)
    noFullReads()
  })
})
