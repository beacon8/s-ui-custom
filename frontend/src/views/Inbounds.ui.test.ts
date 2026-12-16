import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { Pagination, Popconfirm, Select, Switch, Table } from 'ant-design-vue'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import Data from '@/store/modules/data'
import ListToolbar from '@/components/ListToolbar.vue'
import { push } from 'notivue'
import InboundVue from '@/layouts/modals/Inbound.vue'
import InboundClientSelection from '@/layouts/modals/InboundClientSelection.vue'
import InboundMembers from '@/inbounds/InboundMembers.vue'
import RandomUtil from '@/plugins/randomUtil'
import { createInbound } from '@/types/inbounds'
import type { InboundListRow } from '@/inbounds/api'
import { fail, installTransport, ok, type TestTransport, type TransportHandler, type TransportReply } from '@/clients/testTransport'
import Inbounds from './Inbounds.vue'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn(), warning: vi.fn() } }))

const pagePath = 'api/inbounds/page'
const row = (id: number, extra: Partial<InboundListRow> = {}): InboundListRow => ({
  id, tag: `input-${id}`, type: 'socks', enable: true, tls_id: 0, userCount: 0, online: false, ...extra,
})
const page = (items: InboundListRow[], total = 53) => ok({ items, total, totalAll: 53, types: ['direct', 'socks', 'vless'] })
const memberPage = (names: string[], total = 22) => ok({
  items: names.map((name, i) => ({ id: i + 1, name })), total, userCapable: true,
})
const deferred = () => {
  let resolve!: (reply: TransportReply) => void
  const promise = new Promise<TransportReply>((done) => { resolve = done })
  return { promise, resolve }
}

let transport: TestTransport
let view: ReturnType<typeof mount> | undefined
let hidden: boolean
let originalHidden: PropertyDescriptor | undefined

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  hidden = false
  originalHidden = Object.getOwnPropertyDescriptor(document, 'hidden')
  Object.defineProperty(document, 'hidden', { configurable: true, get: () => hidden })
})

afterEach(() => {
  view?.unmount()
  view = undefined
  transport?.restore()
  if (originalHidden) Object.defineProperty(document, 'hidden', originalHidden)
  else Reflect.deleteProperty(document, 'hidden')
  vi.restoreAllMocks()
  vi.useRealTimers()
})

const mountPage = async (handler: TransportHandler, useRealEditor = false) => {
  transport = installTransport(handler)
  view = mount(Inbounds, {
    attachTo: document.body,
    global: {
      plugins: [antd, i18n],
      stubs: {
        Teleport: true, AppIcon: true, Stats: true, Sessions: true,
        InboundVue: useRealEditor ? false : {
          name: 'InboundVue',
          props: ['id', 'visible', 'inTags', 'tlsConfigs'],
          emits: ['saved', 'close'],
          template: '<div />',
        },
      },
    },
  })
  await flushPromises()
  return view
}

const pageGets = () => transport.find('GET', pagePath)
const tableChange = async (current: number, pageSize = 10) => {
  view!.getComponent(Table).vm.$emit('change', { current, pageSize })
  await flushPromises()
}
const getRow = (id: number) => view!.get(`tr[data-row-key="${id}"]`)
const openMembers = async (id: number) => {
  await getRow(id).get(`button[aria-label="${i18n.global.t('pages.clients')} · input-${id}"]`).trigger('click')
  await flushPromises()
  return view!.getComponent(InboundMembers)
}
const setHidden = async (value: boolean) => {
  hidden = value
  document.dispatchEvent(new Event('visibilitychange'))
  await flushPromises()
}

const assertBoundedReads = () => {
  const bad = transport.requests.filter(req => req.url === 'api/load' || req.url === 'api/onlines' || req.url === 'api/clients' ||
    (req.url === 'api/inbounds' && !req.params.id))
  expect(bad).toEqual([])
}

describe('Inbounds server page and member reads', () => {
  it('renders server totals, global types, TLS, online and user capability and sends filters and sizes to the page endpoint', async () => {
    Data().enableTraffic = true
    const latePage = deferred()
    const wrapper = await mountPage((req) => {
      if (req.url !== pagePath) return fail('unexpected request')
      if (req.params.page === 2) return latePage.promise
      if (req.params.q) return page([row(34, { tag: 'filtered' })], 1)
      return page([row(1, { userCount: 22, online: true, tls_id: 2, tlsName: 'certificate', proxyProtocol: { mode: 'strict' } }), row(2), row(3, { userCount: null })])
    })
    expect(pageGets()[0].params).toMatchObject({ page: 1, limit: 10, order: 'asc', sort: 'id', state: 'all' })
    expect(wrapper.getComponent(ListToolbar).props('count')).toBe('53 / 53')
    expect(wrapper.findAllComponents(Select)[0].props('options')).toEqual(['direct', 'socks', 'vless'].map(type => ({ label: type, value: type })))
    expect(getRow(1).get('[title="certificate"]').attributes('title')).toBe('certificate')
    expect(getRow(1).text()).toContain(i18n.global.t('online'))
    expect(getRow(1).text()).toContain(i18n.global.t('in.proxyProtocolModeStrict'))
    expect(getRow(1).get(`button[aria-label="${i18n.global.t('pages.clients')} · input-1"]`).text()).toBe('22')
    expect(getRow(2).findAll('td')[7].text()).toBe('0')
    expect(getRow(3).findAll('td')[7].text()).toBe('-')
    expect(transport.requests).toHaveLength(1)
    await getRow(1).get(`button[aria-label="${i18n.global.t('stats.graphTitle')}"]`).trigger('click')
    expect(wrapper.findComponent({ name: 'Stats' }).props()).toMatchObject({ visible: true, resource: 'inbound', tag: 'input-1' })

    await tableChange(2)
    expect(pageGets().at(-1)?.params.page).toBe(2)
    wrapper.getComponent(ListToolbar).vm.$emit('update:modelValue', '127')
    await vi.waitFor(() => expect(pageGets().at(-1)?.params.q).toBe('127'))
    await flushPromises()
    latePage.resolve(page([row(11, { tag: 'stale-page' })]))
    await flushPromises()
    expect(wrapper.text()).toContain('filtered')
    expect(wrapper.text()).not.toContain('stale-page')
    const [type, enabled, sort] = wrapper.findAllComponents(Select)
    type.vm.$emit('update:value', 'vless')
    enabled.vm.$emit('update:value', 'off')
    sort.vm.$emit('update:value', 'desc')
    await flushPromises()
    expect(pageGets().at(-1)?.params).toMatchObject({ page: 1, q: '127', type: 'vless', state: 'off', order: 'desc' })
    await tableChange(2, 20)
    expect(pageGets().at(-1)?.params).toMatchObject({ page: 1, limit: 20 })
    await tableChange(2, 50)
    expect(pageGets().at(-1)?.params).toMatchObject({ page: 1, limit: 50 })
    assertBoundedReads()
  })

  it('reads members on demand, retries the same page, and discards responses after close and row change', async () => {
    const stale = deferred()
    let memberPage2Requests = 0
    const wrapper = await mountPage((req) => {
      if (req.url === pagePath) return page([row(1, { userCount: 22 }), row(2, { userCount: 1 })])
      if (req.url === 'api/inbounds/2/clients') return memberPage(['another-inbound'], 1)
      if (req.url !== 'api/inbounds/1/clients') return fail('unexpected request')
      if (req.params.page === 1) return memberPage(['first-name'])
      memberPage2Requests++
      if (memberPage2Requests === 1) return fail('member outage', null, 503)
      return stale.promise
    })
    expect(transport.find('GET', 'api/inbounds/1/clients')).toHaveLength(0)
    const dialog = await openMembers(1)
    expect(dialog.text()).toContain('first-name')
    dialog.getComponent(Pagination).vm.$emit('change', 2)
    await flushPromises()
    expect(dialog.text()).toContain('member outage')
    const refresh = dialog.findAll('button').find(button => button.text() === i18n.global.t('ui.dbAdmin.refresh'))!
    await refresh.trigger('click')
    await flushPromises()
    expect(transport.find('GET', 'api/inbounds/1/clients').map(req => req.params)).toEqual([
      { page: 1, limit: 20 }, { page: 2, limit: 20 }, { page: 2, limit: 20 },
    ])
    dialog.vm.$emit('close')
    await flushPromises()
    await openMembers(2)
    stale.resolve(memberPage(['stale-member']))
    await flushPromises()
    expect(wrapper.text()).toContain('another-inbound')
    expect(wrapper.text()).not.toContain('stale-member')
    assertBoundedReads()
  })

  it('pauses reads while hidden, retries failures, and refreshes safely in maintenance and on resume', async () => {
    vi.useFakeTimers()
    let reads = 0
    const stalePoll = deferred()
    const staleMembers = deferred()
    let memberReads = 0
    const wrapper = await mountPage((req) => {
      if (req.url === 'api/inbounds/1/clients') {
        memberReads++
        return memberReads === 1 ? staleMembers.promise : memberPage(['refreshed-member'], 1)
      }
      if (req.url !== pagePath) return fail('unexpected request')
      reads++
      if (reads === 1) return fail('list outage', null, 503)
      if (reads === 3) return stalePoll.promise
      return page([row(1, { userCount: 1, online: true })])
    })
    expect(wrapper.text()).toContain('list outage')
    const refresh = wrapper.findAll('button').find(button => button.text() === i18n.global.t('ui.dbAdmin.refresh'))!
    await refresh.trigger('click')
    await flushPromises()
    await openMembers(1)
    await vi.advanceTimersByTimeAsync(10000)
    expect(reads).toBe(3)
    await setHidden(true)
    await vi.advanceTimersByTimeAsync(20000)
    expect(reads).toBe(3)
    expect(memberReads).toBe(1)
    stalePoll.resolve(page([row(2, { tag: 'stale-online' })]))
    staleMembers.resolve(memberPage(['stale-hidden-name'], 1))
    await flushPromises()
    expect(wrapper.text()).not.toContain('stale-online')
    expect(wrapper.text()).not.toContain('stale-hidden-name')
    Data().maintenance = true
    await flushPromises()
    expect(reads).toBe(3)
    await setHidden(false)
    expect(reads).toBe(4)
    expect(memberReads).toBe(2)
    expect(wrapper.text()).toContain('refreshed-member')
    expect(getRow(1).text()).not.toContain(i18n.global.t('online'))
    wrapper.unmount()
    view = undefined
    await vi.advanceTimersByTimeAsync(20000)
    expect(reads).toBe(4)
    assertBoundedReads()
  })
})

describe('Inbounds writes with a paged table', () => {
  it('passes the editor only its identity and refreshes the current page on a saved payload', async () => {
    const wrapper = await mountPage(req => req.url === pagePath ? page([row(req.params.page === 2 ? 11 : 1)]) : fail('unexpected request'))
    await tableChange(2)
    const editor = wrapper.getComponent(InboundVue)
    await wrapper.findAll('button').find(button => button.text() === i18n.global.t('actions.add'))!.trigger('click')
    expect(editor.props()).toMatchObject({ id: 0, visible: true })
    expect(editor.props('inTags')).toBeUndefined()
    expect(editor.props('tlsConfigs')).toBeUndefined()
    editor.vm.$emit('close')
    await flushPromises()
    expect(pageGets()).toHaveLength(2)
    await getRow(11).get(`button[aria-label="${i18n.global.t('actions.edit')}"]`).trigger('click')
    expect(editor.props()).toMatchObject({ id: 11, visible: true })
    editor.vm.$emit('saved', { saved: true, apply: { state: 'pending' } })
    editor.vm.$emit('close')
    await flushPromises()
    expect(pageGets().map(req => req.params.page)).toEqual([1, 2, 2])
    assertBoundedReads()
  })

  it('keeps detail-based toggle/clone and falls back after deleting the last row', async () => {
    vi.spyOn(RandomUtil, 'randomSeq').mockReturnValue('abc12345')
    let removed = false
    const writes: { action: string; data: unknown; response: string | null }[] = []
    const editing = createInbound('socks', { id: 11, tag: 'input-11', listen: '::', listen_port: 1234, tls_id: 0, enable: true })
    await mountPage((req) => {
      if (req.url === pagePath) return page(req.params.page === 2 ? removed ? [] : [row(11)] : [row(1)], removed ? 10 : 11)
      if (req.url === 'api/inbounds' && req.params.id === '11') return ok({ inbounds: [editing] })
      if (req.url === 'api/save') {
        const fields = new URLSearchParams(String(req.data))
        expect(fields.get('object')).toBe('inbounds')
        const action = fields.get('action')!
        writes.push({ action, data: JSON.parse(fields.get('data')!), response: fields.get('response') })
        if (action === 'del') removed = true
        return ok({ saved: true, apply: { state: action === 'edit' ? 'pending' : action === 'new' ? 'failed' : 'applied', version: '42' } })
      }
      return fail('unexpected request')
    })
    await tableChange(2)

    getRow(11).getComponent(Switch).vm.$emit('change', false)
    await flushPromises()
    expect(writes[0]).toMatchObject({ action: 'edit', response: 'inboundSaved', data: { id: 11, enable: false, listen_port: 1234 } })
    expect(view!.text()).toContain(i18n.global.t('client.applyPendingSaved'))
    await getRow(11).get(`button[aria-label="${i18n.global.t('actions.clone')}"]`).trigger('click')
    await flushPromises()
    expect(writes[1]).toMatchObject({ action: 'new', response: 'inboundSaved', data: { id: 0, tag: 'socks-abc12345' } })
    expect(view!.text()).toContain(i18n.global.t('client.applyFailed'))
    expect(transport.find('GET', 'api/inbounds').map(req => req.params.id)).toEqual(['11', '11'])

    getRow(11).getComponent(Popconfirm).vm.$emit('confirm')
    await flushPromises()
    expect(writes[2]).toEqual({ action: 'del', data: 'input-11', response: 'inboundSaved' })
    expect(pageGets().slice(-2).map(req => req.params.page)).toEqual([2, 1])
    expect(getRow(1).text()).toContain('input-1')
    expect(Data().inbounds).toEqual([])
    expect(Data().clients).toEqual([])
    assertBoundedReads()
  })

  it('keeps the row and does not refresh or retry a rejected or unconfirmed write', async () => {
    let attempts = 0
    const wrapper = await mountPage(req => {
      if (req.url === pagePath) return page([row(1)], 1)
      if (req.url === 'api/inbounds' && req.params.id === '1') {
        return ok({ inbounds: [createInbound('socks', { id: 1, tag: 'input-1', enable: true })] })
      }
      if (req.url !== 'api/save') return fail('unexpected request')
      attempts++
      if (attempts === 1) return fail('save rejected', null, 409)
      return ok({ inbounds: [row(1, { enable: false })], clients: [{ id: 24 }] })
    })
    const toggle = getRow(1).getComponent(Switch)
    toggle.vm.$emit('change', false)
    await flushPromises()
    expect(wrapper.text()).toContain('save rejected')
    expect(toggle.props('checked')).toBe(true)
    expect(pageGets()).toHaveLength(1)
    expect(attempts).toBe(1)
    toggle.vm.$emit('change', false)
    await flushPromises()
    expect(wrapper.text()).toContain(i18n.global.t('failed'))
    expect(toggle.props('checked')).toBe(true)
    expect(pageGets()).toHaveLength(1)
    expect(attempts).toBe(2)
    expect(Data().inbounds).toEqual([])
    expect(Data().clients).toEqual([])
    assertBoundedReads()
  })
})


describe('Inbounds and the real inbound editor', () => {
  it('keeps a cross-page draft after a missing client and refreshes the same page once on a pending save', async () => {
    const posted: Record<string, string>[] = []
    const wrapper = await mountPage(req => {
      if (req.url === pagePath) return page([row(req.params.page === 2 ? 11 : 1)])
      if (req.url === 'api/clients/page') {
        if (req.params.q === 'replacement') return ok({ items: [{ id: 42, name: 'replacement', enable: true }] })
        if (req.params.cursor === 'next-clients') return ok({ items: [{ id: 23, name: 'removed-client', enable: true }] })
        return ok({ items: [{ id: 17, name: 'disabled-first', enable: false }], nextCursor: 'next-clients' })
      }
      if (req.url === 'api/save') {
        posted.push(Object.fromEntries(new URLSearchParams(String(req.data))))
        if (posted.length === 1) return fail('save: some selected clients no longer exist; reselect clients and try again')
        return ok({ saved: true, apply: { state: 'pending', version: '92' } })
      }
      return fail('unexpected request')
    }, true)
    await tableChange(2)
    await wrapper.findAll('button').find(button => button.text() === i18n.global.t('actions.add'))!.trigger('click')
    await flushPromises()
    const editor = wrapper.getComponent(InboundVue)
    expect(editor.props()).toMatchObject({ id: 0, visible: true })
    editor.vm.inbound.type = 'vless'
    editor.vm.changeType()
    editor.vm.inbound.tag = 'retained-draft'
    const fields = () => editor.getComponent(InboundClientSelection).findAllComponents(Select)
    await flushPromises()
    fields()[0].vm.$emit('update:value', 'client')
    await flushPromises()
    expect(transport.find('GET', 'api/clients/page')).toHaveLength(0)
    fields()[1].vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    fields()[1].vm.$emit('update:value', [17])
    await flushPromises()
    fields()[1].vm.$emit('popupScroll', { target: { scrollTop: 85, clientHeight: 40, scrollHeight: 110 } })
    await flushPromises()
    fields()[1].vm.$emit('update:value', [17, 23])
    await flushPromises()
    expect(transport.find('GET', 'api/clients/page').map(req => req.params.cursor)).toEqual([undefined, 'next-clients'])

    await editor.vm.saveChanges()
    await flushPromises()
    expect(posted[0]).toMatchObject({
      object: 'inbounds', action: 'new', response: 'inboundSaved', clientSelection: '{"mode":"client","ids":[17,23]}',
    })
    expect(posted[0]).not.toHaveProperty('initUsers')
    expect(pageGets().map(req => req.params.page)).toEqual([1, 2])
    expect(editor.props('visible')).toBe(true)
    expect(editor.text()).toContain('some selected clients no longer exist; reselect clients and try again')
    expect(editor.vm.inbound.tag).toBe('retained-draft')
    expect(editor.vm.clientScope).toEqual({ mode: 'client', ids: [17, 23] })
    expect(editor.emitted('saved')).toBeUndefined()
    expect(editor.emitted('close')).toBeUndefined()

    fields()[1].vm.$emit('search', 'replacement')
    await vi.waitFor(() => expect(fields()[1].props('options')).toEqual(expect.arrayContaining([
      { value: 42, label: 'replacement' }, { value: 17, label: 'disabled-first (Disabled)' },
    ])))
    fields()[1].vm.$emit('update:value', [17, 42])
    await flushPromises()
    await editor.vm.saveChanges()
    await flushPromises()
    expect(posted).toHaveLength(2)
    expect(posted[1].data).toBe(posted[0].data)
    expect(posted[1].clientSelection).toBe('{"mode":"client","ids":[17,42]}')
    expect(push.warning).toHaveBeenCalledWith({ message: i18n.global.t('client.applyPendingSaved') })
    expect(editor.emitted('saved')).toEqual([[{ saved: true, apply: { state: 'pending', version: '92' } }]])
    expect(editor.emitted('close')).toHaveLength(1)
    expect(editor.props('visible')).toBe(false)
    expect(pageGets().map(req => req.params.page)).toEqual([1, 2, 2])
    expect(Data().clients).toEqual([])
    expect(Data().inbounds).toEqual([])
    assertBoundedReads()
  })

  it('ignores detail replies from a previous ID and a closed editor when reopening from the table', async () => {
    const oldId = deferred()
    const oldDialog = deferred()
    let firstIdReads = 0
    const wrapper = await mountPage(req => {
      if (req.url === pagePath) return page([row(1), row(2)])
      if (req.url !== 'api/inbounds') return fail('unexpected request')
      if (req.params.id === '2') return oldDialog.promise
      firstIdReads++
      if (firstIdReads === 1) return oldId.promise
      return ok({ inbounds: [createInbound('direct', { id: 1, tag: 'current-detail', listen_port: 3003 })] })
    }, true)
    const openEditor = async (id: number) => {
      await getRow(id).get(`button[aria-label="${i18n.global.t('actions.edit')}"]`).trigger('click')
      await flushPromises()
    }
    const editor = wrapper.getComponent(InboundVue)
    await openEditor(1)
    await openEditor(2)
    oldId.resolve(ok({ inbounds: [createInbound('direct', { id: 1, tag: 'stale-id' })] }))
    await flushPromises()
    expect(editor.props('id')).toBe(2)
    expect(editor.vm.ready).toBe(false)
    expect(editor.vm.inbound.tag).not.toBe('stale-id')

    editor.vm.closeModal()
    await flushPromises()
    expect(editor.props('visible')).toBe(false)
    await openEditor(1)
    expect(editor.vm.inbound).toMatchObject({ id: 1, tag: 'current-detail', listen_port: 3003 })
    oldDialog.resolve(ok({ inbounds: [createInbound('direct', { id: 2, tag: 'stale-closed' })] }))
    await flushPromises()
    expect(editor.vm.inbound).toMatchObject({ id: 1, tag: 'current-detail', listen_port: 3003 })
    expect(editor.props('visible')).toBe(true)
    expect(transport.find('GET', 'api/inbounds').map(req => req.params.id)).toEqual(['1', '2', '1'])
    expect(pageGets()).toHaveLength(1)
    assertBoundedReads()
  })
})
