import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { RouterView } from 'vue-router'
import { Pagination, Select } from 'ant-design-vue'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import router from '@/router'
import { clearAuthenticated, setAuthenticated } from '@/plugins/auth'
import { fail, installTransport, ok, type TestTransport, type TransportReply } from '@/clients/testTransport'
import Dial from '@/components/Dial.vue'
import EndpointModal from '@/layouts/modals/Endpoint.vue'
import Stats from '@/layouts/modals/Stats.vue'
import Sessions from '@/layouts/modals/Sessions.vue'
import QrCode from '@/layouts/modals/WgQrCode.vue'
import type { EndpointRow } from '@/endpoints/api'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

const row = (id: number): EndpointRow => ({
  id, tag: `endpoint-${id}`, type: id === 1 ? 'wireguard' : 'tailscale',
  listen_port: id === 2 ? null : id === 3 ? 0 : 51820,
  firstAddress: '192.0.2.1/32', peerCount: id === 1 ? 1 : null, online: id === 1,
})
const detail = {
  ...row(1), address: ['192.0.2.1/32'], private_key: 'mock-server-private',
  peers: [{ public_key: 'mock-peer-public', allowed_ips: ['192.0.2.2/32'] }],
  ext: { public_key: 'mock-server-public', keys: [{ public_key: 'mock-peer-public', private_key: 'mock-peer-private' }] },
  tls: { certificate_path: '' },
}
const page = (ids: number[], total = ids.length, nextCursor = '', totalAll = total) =>
  ok({ items: ids.map(row), total, totalAll, nextCursor })
const deferred = () => {
  let resolve!: (reply: TransportReply) => void
  const promise = new Promise<TransportReply>(done => { resolve = done })
  return { promise, resolve }
}

let transport: TestTransport
let wrapper: ReturnType<typeof mount> | undefined
const requests = (url: string, method = 'GET') => transport.find(method, `api/${url}`)
let visibilityDescriptor: PropertyDescriptor | undefined

function setVisibility(value: 'hidden' | 'visible') {
  Object.defineProperty(document, 'visibilityState', { configurable: true, value })
  document.dispatchEvent(new Event('visibilitychange'))
}

beforeEach(() => {
  visibilityDescriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState')
  localStorage.clear()
  setAuthenticated()
  i18n.global.locale.value = 'en'
  transport = installTransport(req => {
    if (req.url === 'api/clients/bootstrap') return ok({ revision: 'r1', enableTraffic: true })
    if (req.url === 'api/endpoints/page') return page([1, 2, 3], 11)
    if (req.url === 'api/endpoints/1/detail') return ok(detail)
    return ok({})
  })
})

afterEach(async () => {
  wrapper?.unmount()
  wrapper = undefined
  clearAuthenticated()
  await router.push('/login')
  transport.restore()
  if (visibilityDescriptor) Object.defineProperty(document, 'visibilityState', visibilityDescriptor)
  else Reflect.deleteProperty(document, 'visibilityState')
  vi.useRealTimers()
})

async function openPage() {
  const pinia = createPinia()
  setActivePinia(pinia)
  await router.push('/endpoints')
  wrapper = mount(RouterView, {
    attachTo: document.body,
    global: {
      plugins: [pinia, router, antd, i18n],
      stubs: {
        AppBar: true, Drawer: true, UpdateModal: true, CoreBanner: true,
        Stats: true, Sessions: true, AppIcon: true, UrlTestTarget: true,
        Wireguard: true, TailscaleVue: true, teleport: true,
        QrcodeVue: { props: ['value'], template: '<div class="test-qr">{{ value }}</div>' },
      },
    },
  })
  await flushPromises()
  return wrapper
}

function assertNoFullReads() {
  expect(transport.requests.filter(req => ['api/load', 'api/onlines', 'api/endpoints'].includes(req.url))).toEqual([])
}

function postBody() {
  return new URLSearchParams(String(requests('save', 'POST').at(-1)?.rawData))
}

describe('endpoints bounded route', () => {
  it('mounts with empty state, keeps online/statistics/session actions, and polls one page', async () => {
    vi.useFakeTimers()
    const view = await openPage()
    expect(requests('clients/bootstrap')).toHaveLength(1)
    expect(requests('endpoints/page')).toHaveLength(1)
    expect(requests('endpoints/page')[0].params).toEqual({ page: 1, limit: 10, q: '' })
    expect(view.text()).toContain('endpoint-1')
    expect(view.text()).toContain('192.0.2.1/32')
    const cardText = (tag: string) => view.findAll('.ant-card')
      .find(card => card.get('.ant-card-head-title').text() === tag)?.text()
    expect(cardText('endpoint-1')).toMatch(/Port\s*51820/)
    expect(cardText('endpoint-2')).toMatch(/Port\s*-/)
    expect(cardText('endpoint-3')).toMatch(/Port\s*-/)
    expect(transport.requests.some(req => req.url.includes('/detail'))).toBe(false)
    expect(view.text()).not.toContain('mock-peer-private')
    await view.findAll('.ant-tag').find(tag => tag.text() === i18n.global.t('online'))!.trigger('click')
    expect(view.getComponent(Sessions).props('tag')).toBe('endpoint-1')
    await view.get(`[aria-label="${i18n.global.t('stats.graphTitle')}"]`).trigger('click')
    expect(view.getComponent(Stats).props('tag')).toBe('endpoint-1')
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(requests('endpoints/page')).toHaveLength(2)
    expect(requests('clients/bootstrap')).toHaveLength(2)
    assertNoFullReads()
  })

  it('discards the hidden page response and restores the current filtered page once, including after a failed refresh', async () => {
    vi.useFakeTimers()
    const late = deferred()
    let filteredSecondPage = 0
    transport.setHandler(req => {
      if (req.url !== 'api/endpoints/page') return ok({})
      if (req.params.q !== 'wireguard' || req.params.page !== 2) return page([1], 25)
      filteredSecondPage++
      if (filteredSecondPage === 1) return page([11], 25)
      if (filteredSecondPage === 2) return late.promise
      if (filteredSecondPage === 3) return fail('page unavailable')
      return page([12], 25)
    })
    const view = await openPage()
    await view.get('input[aria-label="Search endpoints by tag or type"]').setValue('wireguard')
    await view.get('.ant-input-search-button').trigger('click')
    await flushPromises()
    await view.get('.ant-pagination-item-2').trigger('click')
    await flushPromises()
    expect(view.text()).toContain('endpoint-11')
    await vi.advanceTimersByTimeAsync(10000)
    expect(filteredSecondPage).toBe(2)

    setVisibility('hidden')
    late.resolve(page([99], 25))
    await flushPromises()
    expect(view.text()).not.toContain('endpoint-99')
    expect(view.text()).toContain('endpoint-11')
    await vi.advanceTimersByTimeAsync(29800)
    expect(filteredSecondPage).toBe(2)

    setVisibility('visible')
    setVisibility('visible')
    await flushPromises()
    expect(filteredSecondPage).toBe(3)
    expect(requests('endpoints/page').at(-1)?.params).toEqual({ page: 2, limit: 10, q: 'wireguard' })
    expect(view.text()).toContain('page unavailable')
    await vi.advanceTimersByTimeAsync(9999)
    expect(filteredSecondPage).toBe(3)
    await vi.advanceTimersByTimeAsync(1)
    await flushPromises()
    expect(filteredSecondPage).toBe(4)
    expect(view.text()).toContain('endpoint-12')
    expect(view.text()).not.toContain('page unavailable')
    assertNoFullReads()
  })

  it('defers the refresh when an edit acknowledgement arrives while hidden', async () => {
    vi.useFakeTimers()
    const saveReply = deferred()
    let saved = false
    transport.setHandler(req => {
      if (req.url === 'api/endpoints/page') return page([saved ? 2 : 1])
      if (req.url === 'api/endpoints/1/detail') return ok(detail)
      if (req.url === 'api/save') return saveReply.promise
      return ok({})
    })
    const view = await openPage()
    await view.get('[aria-label="Edit"]').trigger('click')
    await flushPromises()
    const modal = view.getComponent(EndpointModal)
    await modal.findAll('button').find(button => button.text() === 'Save')!.trigger('click')
    await flushPromises()
    expect(requests('save', 'POST')).toHaveLength(1)
    setVisibility('hidden')
    saved = true
    saveReply.resolve(ok({ saved: true }))
    await flushPromises()
    expect(modal.props('visible')).toBe(false)
    expect(requests('endpoints/page')).toHaveLength(1)
    expect(view.text()).toContain('endpoint-1')

    setVisibility('visible')
    await flushPromises()
    expect(requests('endpoints/page')).toHaveLength(2)
    expect(requests('save', 'POST')).toHaveLength(1)
    expect(view.text()).toContain('endpoint-2')
    expect(requests('endpoints/1/detail')).toHaveLength(1)
  })

  it('waits for visibility on hidden mount and stops listening on unmount with a request pending', async () => {
    vi.useFakeTimers()
    setVisibility('hidden')
    const late = deferred()
    transport.setHandler(req => req.url === 'api/endpoints/page' ? late.promise : ok({}))
    await openPage()
    expect(requests('endpoints/page')).toHaveLength(0)
    setVisibility('visible')
    await flushPromises()
    expect(requests('endpoints/page')).toHaveLength(1)

    wrapper?.unmount()
    wrapper = undefined
    late.resolve(page([1]))
    setVisibility('hidden')
    setVisibility('visible')
    await vi.advanceTimersByTimeAsync(20000)
    await flushPromises()
    expect(requests('endpoints/page')).toHaveLength(1)
  })

  it('ignores late pages and details when searching or changing selection', async () => {
    const oldPage = deferred()
    const oldDetail = deferred()
    transport.setHandler(req => {
      if (req.url === 'api/endpoints/page') {
        if (req.params.q === 'warp') return page([3], 1, '', 20)
        if (req.params.page === 2) return oldPage.promise
        return page([1, 2], 20)
      }
      if (req.url === 'api/endpoints/1/detail') return oldDetail.promise
      if (req.url === 'api/endpoints/2/detail') return ok(row(2))
      return ok({})
    })
    const view = await openPage()
    await view.findAll('[aria-label="Edit"]')[0].trigger('click')
    await view.findAll('[aria-label="Edit"]')[1].trigger('click')
    await flushPromises()
    oldDetail.resolve(ok(detail))
    await flushPromises()
    expect(view.getComponent(EndpointModal).props('id')).toBe(2)
    await view.getComponent(EndpointModal).findAll('button').find(btn => btn.text() === 'Close')!.trigger('click')
    await view.get('.ant-pagination-item-2').trigger('click')
    const input = view.get('input[aria-label="Search endpoints by tag or type"]')
    await input.setValue('warp')
    await view.get('.ant-input-search-button').trigger('click')
    await flushPromises()
    oldPage.resolve(page([11], 20))
    await flushPromises()
    expect(requests('endpoints/page').at(-1)?.params).toEqual({ page: 1, limit: 10, q: 'warp' })
    expect(view.text()).toContain('endpoint-3')
    expect(view.text()).not.toContain('endpoint-11')
    assertNoFullReads()
  })

  it('loads edit and QR details only on demand and retains the edit draft after an unconfirmed save', async () => {
    vi.useFakeTimers()
    let confirmSave = false
    transport.setHandler(req => {
      if (req.url === 'api/endpoints/page') return page([1])
      if (req.url === 'api/endpoints/1/detail') return ok(detail)
      if (req.url === 'api/save') return confirmSave ? ok({ saved: true }) : { networkError: true, data: null }
      return ok({})
    })
    const view = await openPage()
    await view.get('[aria-label="QR Code"]').trigger('click')
    await flushPromises()
    const qr = view.getComponent(QrCode)
    expect(qr.props('visible')).toBe(true)
    expect((qr.vm as unknown as { wgLinks: string[] }).wgLinks[0]).toContain('PrivateKey = mock-peer-private')
    expect(requests('endpoints/1/detail')).toHaveLength(1)
    qr.vm.$emit('close')
    await flushPromises()
    await view.get('[aria-label="Edit"]').trigger('click')
    await flushPromises()
    expect(requests('endpoints/1/detail')).toHaveLength(2)
    const modal = view.getComponent(EndpointModal)
    const tag = modal.get('input.ant-input')
    await tag.setValue('my-unsaved-tag')
    const clickSave = () => modal.findAll('button').find(btn => btn.text() === 'Save')!.trigger('click')
    await clickSave()
    await flushPromises()
    expect(requests('save', 'POST')).toHaveLength(1)
    expect(postBody().get('response')).toBe('endpointSaved')
    expect(postBody().get('object')).toBe('endpoints')
    expect(postBody().get('action')).toBe('edit')
    const submitted = JSON.parse(postBody().get('data') ?? '{}')
    expect(submitted.tag).toBe('my-unsaved-tag')
    expect(submitted.tls).toBeUndefined()
    expect(modal.props('visible')).toBe(true)
    expect(modal.text()).toContain('did not confirm')
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect((tag.element as HTMLInputElement).value).toBe('my-unsaved-tag')
    expect(requests('save', 'POST')).toHaveLength(1)
    const before = requests('endpoints/page').length
    confirmSave = true
    await clickSave()
    await flushPromises()
    expect(requests('save', 'POST')).toHaveLength(2)
    expect(requests('endpoints/page')).toHaveLength(before + 1)
    expect(modal.props('visible')).toBe(false)
    expect(requests('keypairs')).toHaveLength(0)
    assertNoFullReads()
  })

  it('uses the 188 selector for on-demand search and selected-tag backfill', async () => {
    vi.useFakeTimers()
    transport.setHandler(req => {
      if (req.url === 'api/endpoints/page') return page([1], 51)
      if (req.url === 'api/endpoints/1/detail') return ok({ ...detail, detour: 'stored-detour' })
      if (req.url === 'api/outbounds/options') return ok({ items: [{ id: 21, tag: 'remote-option' }], nextCursor: '' })
      return ok({})
    })
    const view = await openPage()
    const pagination = view.getComponent(Pagination)
    expect(pagination.props('pageSizeOptions')).toEqual(['10', '20', '50'])
    pagination.vm.$emit('change', 1, 20)
    await flushPromises()
    pagination.vm.$emit('change', 1, 50)
    await flushPromises()
    expect(requests('endpoints/page').map(req => req.params.limit)).toEqual([10, 20, 50])
    await view.get('[aria-label="Edit"]').trigger('click')
    await flushPromises()
    expect(requests('outbounds/options', 'POST')).toHaveLength(0)
    const selector = view.getComponent(EndpointModal).getComponent(Dial).getComponent(Select)
    expect(selector.props('options')).toContainEqual({ label: 'stored-detour', value: 'stored-detour' })
    selector.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(requests('outbounds/options', 'POST').map(req => req.data)).toEqual(expect.arrayContaining([
      expect.objectContaining({ kind: 'all', limit: 25 }),
      expect.objectContaining({ kind: 'all', tags: ['stored-detour'], limit: 1 }),
    ]))
    selector.vm.$emit('search', 'remote')
    await vi.advanceTimersByTimeAsync(250)
    await flushPromises()
    expect(requests('outbounds/options', 'POST').at(-1)?.data).toMatchObject({ q: 'remote', limit: 25 })
    assertNoFullReads()
  })

  it('opens a new draft using simulated keys and sends one bounded create save', async () => {
    transport.setHandler(req => {
      if (req.url === 'api/endpoints/page') return page([1])
      if (req.url === 'api/keypairs') return ok(['PrivateKey: mock-private', 'PublicKey: mock-public'])
      if (req.url === 'api/save') return ok({ saved: true })
      return ok({})
    })
    const view = await openPage()
    await view.findAll('button').find(btn => btn.text() === 'Add')!.trigger('click')
    await flushPromises()
    const modal = view.getComponent(EndpointModal)
    await modal.get('input.ant-input').setValue('new-endpoint')
    await modal.findAll('button').find(btn => btn.text() === 'Save')!.trigger('click')
    await flushPromises()
    expect(requests('keypairs')).toHaveLength(1)
    expect(requests('save', 'POST')).toHaveLength(1)
    expect(postBody().get('action')).toBe('new')
    expect(postBody().get('response')).toBe('endpointSaved')
    expect(JSON.parse(postBody().get('data') ?? '{}')).toMatchObject({ tag: 'new-endpoint' })
    expect(modal.props('visible')).toBe(false)
    assertNoFullReads()
  })

  it('uses a small delete acknowledgement and returns from an emptied last page', async () => {
    let deleted = false
    transport.setHandler(req => {
      if (req.url === 'api/endpoints/page') {
        if (req.params.page === 2) return page(deleted ? [] : [11], deleted ? 10 : 11)
        return page([1], deleted ? 10 : 11)
      }
      if (req.url === 'api/save') {
        deleted = true
        return ok({ saved: true })
      }
      return ok({})
    })
    const view = await openPage()
    await view.get('.ant-pagination-item-2').trigger('click')
    await flushPromises()
    await view.get('[aria-label="Delete"]').trigger('click')
    await flushPromises()
    await view.get('.ant-popconfirm-buttons .ant-btn-dangerous').trigger('click')
    await flushPromises()
    expect(postBody().get('response')).toBe('endpointSaved')
    expect(postBody().get('data')).toBe(JSON.stringify('endpoint-11'))
    expect(requests('endpoints/page').map(req => req.params.page)).toEqual([1, 2, 2, 1])
    expect(view.text()).toContain('endpoint-1')
    expect(view.text()).not.toContain('endpoint-11')
    assertNoFullReads()
  })

  it('tests all tags with bounded cursor pages and concurrency, and deduplicates repeated tags', async () => {
    const first = deferred()
    transport.setHandler(req => {
      if (req.url === 'api/endpoints/page') {
        if (req.params.cursor === 'next') return page([5, 6, 7], 7)
        if (req.params.limit === 50) return page([1, 2, 3, 4, 5], 7, 'next')
        return page([1], 1, '', 7)
      }
      if (req.url === 'api/checkOutbound') return first.promise
      return ok({})
    })
    const view = await openPage()
    await view.findAll('button').find(btn => btn.text().includes('Test all'))!.trigger('click')
    await flushPromises()
    expect(requests('checkOutbound')).toHaveLength(4)
    expect(requests('endpoints/page').at(-1)?.params).toEqual({ limit: 50 })
    first.resolve(ok({ OK: true, Delay: 42 }))
    await flushPromises()
    expect(requests('checkOutbound').map(req => req.params.tag)).toEqual(Array.from({ length: 7 }, (_, i) => `endpoint-${i + 1}`))
    expect(requests('endpoints/page').at(-1)?.params).toEqual({ limit: 50, cursor: 'next' })
    expect(view.text()).toContain('42')
    await view.get('[aria-label="Test"]').trigger('click')
    await flushPromises()
    expect(requests('checkOutbound').at(-1)?.params.tag).toBe('endpoint-1')
    assertNoFullReads()
  })

  it('stops additional test requests when leaving the route with work in flight', async () => {
    const outstanding = deferred()
    transport.setHandler(req => {
      if (req.url === 'api/endpoints/page') return req.params.limit === 50 ? page([1, 2, 3, 4, 5], 6, 'later') : page([1], 6)
      if (req.url === 'api/checkOutbound') return outstanding.promise
      return fail('unexpected', null, 500)
    })
    const view = await openPage()
    await view.findAll('button').find(btn => btn.text().includes('Test all'))!.trigger('click')
    await flushPromises()
    expect(requests('checkOutbound')).toHaveLength(4)
    clearAuthenticated()
    await router.push('/login')
    await flushPromises()
    outstanding.resolve(ok({ OK: true, Delay: 42 }))
    await flushPromises()
    expect(requests('checkOutbound')).toHaveLength(4)
    expect(requests('endpoints/page')).toHaveLength(2)
    assertNoFullReads()
  })
})
