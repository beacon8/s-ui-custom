import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { Select } from 'ant-design-vue'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import { fail, installTransport, ok, type TestTransport, type TransportReply } from '@/clients/testTransport'
import Listen from '@/components/Listen.vue'
import InTLS from '@/components/tls/InTLS.vue'
import Dial from '@/components/Dial.vue'
import Inbound from './Inbound.vue'
import InboundClientSelection from './InboundClientSelection.vue'

const { warning } = vi.hoisted(() => ({ warning: vi.fn() }))
vi.mock('notivue', () => ({ push: { success: vi.fn(), error: vi.fn(), warning } }))

let transport: TestTransport
let dialog: ReturnType<typeof mount<typeof Inbound>> | undefined
const resolved = (state = 'applied') => ok({ saved: true, apply: { state, version: '92' } })
const detail = (id: number, extra = {}) => ({ id, type: 'direct', tag: `inbound-${id}`, listen: '::', listen_port: 1443, ...extra })
const page = (items: unknown[], nextCursor = '') => ok({ items, nextCursor, total: items.length })
const defer = () => {
  let resolve!: (reply: TransportReply) => void
  const promise = new Promise<TransportReply>(done => { resolve = done })
  return { resolve, promise }
}
const load = async (id = 0, visible = true) => {
  dialog = mount(Inbound, {
    props: { visible, id },
    global: { plugins: [antd, i18n], stubs: { Teleport: true, AppIcon: true } },
  })
  await flushPromises()
  return dialog
}
const chooseType = async (type: 'vless' | 'shadowtls' | 'shadowsocks' | 'direct') => {
  dialog!.vm.inbound.type = type
  dialog!.vm.changeType()
  await flushPromises()
}
const scopeMode = async (mode: string) => {
  dialog!.getComponent(InboundClientSelection).findAllComponents(Select)[0].vm.$emit('update:value', mode)
  await flushPromises()
}
const scopeValues = () => dialog!.getComponent(InboundClientSelection).findAllComponents(Select)[1]
const sent = () => transport.find('POST', 'api/save')
const form = (index = 0) => Object.fromEntries(new URLSearchParams(String(sent()[index].data)))

beforeEach(() => {
  setActivePinia(createPinia())
  i18n.global.locale.value = 'en'
  vi.clearAllMocks()
  transport = installTransport(req => req.url === 'api/save' ? resolved() : ok({}))
})
afterEach(() => {
  dialog?.unmount()
  dialog = undefined
  expect(transport.requests.some(req => req.url === 'api/load')).toBe(false)
  transport.restore()
})

describe('inbound modal reads only requested options', () => {
  it('keeps selected client IDs across cursor pages and search, including disabled clients', async () => {
    transport.setHandler(req => {
      if (req.url === 'api/save') return resolved('pending')
      if (req.url === 'api/clients/page') {
        if (req.params.q) return page([{ id: 90, name: 'searched', enable: true }])
        if (req.params.cursor) return page([{ id: 23, name: 'second', enable: true }])
        return page([{ id: 17, name: 'disabled-alpha', enable: false }], 'cursor-next')
      }
      return fail('unexpected request')
    })
    const view = await load()
    await chooseType('vless')
    await scopeMode('client')
    expect(transport.requests).toHaveLength(0)
    scopeValues().vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(scopeValues().props('options')).toEqual([{ value: 17, label: 'disabled-alpha (Disabled)' }])
    scopeValues().vm.$emit('update:value', [17])
    await flushPromises()
    scopeValues().vm.$emit('popupScroll', { target: { scrollTop: 85, clientHeight: 40, scrollHeight: 110 } })
    await flushPromises()
    scopeValues().vm.$emit('update:value', [17, 23])
    await flushPromises()
    scopeValues().vm.$emit('search', 'searched')
    await vi.waitFor(() => expect(scopeValues().props('options')).toEqual(expect.arrayContaining([
      { value: 90, label: 'searched' }, { value: 17, label: 'disabled-alpha (Disabled)' }, { value: 23, label: 'second' },
    ])))
    const pages = transport.find('GET', 'api/clients/page')
    expect(pages).toHaveLength(3)
    expect(pages[0].params).toEqual({ limit: 25, sort: 'name', order: 'asc' })
    expect(pages[1].params.cursor).toBe('cursor-next')
    await view.vm.saveChanges()
    expect(sent()).toHaveLength(1)
    expect(form()).toMatchObject({
      object: 'inbounds', action: 'new', response: 'inboundSaved', clientSelection: '{"mode":"client","ids":[17,23]}',
    })
    expect(form()).not.toHaveProperty('initUsers')
    expect(warning).toHaveBeenCalledWith({ message: i18n.global.t('client.applyPendingSaved') })
    expect(view.emitted('saved')).toEqual([[{ saved: true, apply: { state: 'pending', version: '92' } }]])
    expect(view.emitted('close')).toHaveLength(1)
  })

  it('keeps the empty group name and drops a late client page on a scope switch', async () => {
    const late = defer()
    transport.setHandler(req => req.url === 'api/clients/page' ? late.promise
      : req.url === 'api/clients/options' ? page([{ value: '', label: '' }, { value: 'ops', label: 'ops' }]) : resolved())
    const view = await load()
    await chooseType('vless')
    await scopeMode('client')
    scopeValues().vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    await scopeMode('group')
    scopeValues().vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    late.resolve(page([{ id: 47, name: 'wrong scope' }]))
    await flushPromises()
    expect(scopeValues().props('options')).toEqual([{ value: '', label: 'None' }, { value: 'ops', label: 'ops' }])
    scopeValues().vm.$emit('update:value', ['', 'ops'])
    await flushPromises()
    await view.vm.saveChanges()
    expect(transport.find('GET', 'api/clients/options')[0].params).toMatchObject({ kind: 'group', limit: 25 })
    expect(form()).toMatchObject({ clientSelection: '{"mode":"group","groups":["","ops"]}' })
  })

  it.each(['all', 'none'] as const)('uses %s without reading the client table', async mode => {
    const view = await load()
    await chooseType('vless')
    await scopeMode(mode)
    await view.vm.saveChanges()
    expect(transport.requests).toHaveLength(1)
    if (mode === 'all') expect(form()).toMatchObject({ clientSelection: '{"mode":"all"}' })
    else expect(form()).not.toHaveProperty('clientSelection')
    expect(form()).not.toHaveProperty('initUsers')
  })

  it('preserves ShadowTLS version and managed capability restrictions on new inbounds', async () => {
    const view = await load()
    await chooseType('shadowtls')
    expect(view.findComponent(InboundClientSelection).exists()).toBe(true)
    await scopeMode('all')
    Object.assign(view.vm.inbound, { version: 2 })
    await flushPromises()
    expect(view.findComponent(InboundClientSelection).exists()).toBe(false)
    await view.vm.saveChanges()
    expect(form()).not.toHaveProperty('clientSelection')
    await view.setProps({ visible: false })
    await view.setProps({ visible: true })
    await chooseType('shadowsocks')
    Object.assign(view.vm.inbound, { managed: true })
    await flushPromises()
    expect(view.findComponent(InboundClientSelection).exists()).toBe(false)
    await view.vm.saveChanges()
    expect(form(1)).not.toHaveProperty('clientSelection')
  })

  it('keeps current listen and TLS references and uses bounded remote configuration options in edit', async () => {
    transport.setHandler(req => {
      if (req.url === 'api/inbounds') return ok({ inbounds: [detail(14, {
        type: 'vless', tls_id: 900, detour: 'stored-inbound', out_json: { detour: 'stored-outbound' },
      })] })
      if (req.url === 'api/tls/page') return req.params.q === '900'
        ? page([{ id: 1900, name: 'partial match' }, { id: 900, name: 'selected TLS' }])
        : page([{ id: 7, name: 'another TLS' }])
      if (req.url === 'api/clients/options') return page([{ value: 1, label: 'inbound-choice' }])
      if (req.url === 'api/outbounds/options') return page([{ tag: 'endpoint-choice' }])
      return resolved()
    })
    const view = await load(14)
    expect(view.findComponent(InboundClientSelection).exists()).toBe(false)
    const listen = view.getComponent(Listen).getComponent(Select)
    expect(listen.props('options')).toContainEqual({ label: 'stored-inbound', value: 'stored-inbound' })
    expect(transport.find('GET', 'api/clients/options')).toHaveLength(0)
    listen.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(listen.props('options')).toEqual(expect.arrayContaining([
      { label: 'stored-inbound', value: 'stored-inbound' }, { label: 'inbound-choice', value: 'inbound-choice' }, { label: 'endpoint-choice', value: 'endpoint-choice' },
    ]))
    expect(transport.find('POST', 'api/outbounds/options')[0].data).toMatchObject({ kind: 'endpoint', listening: true })
    const tls = view.getComponent(InTLS).getComponent(Select)
    expect(tls.props('options')).toContainEqual({ label: 'selected TLS', value: 900 })
    expect(tls.props('options')).not.toContainEqual({ label: 'partial match', value: 1900 })
    tls.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(tls.props('options')).toEqual(expect.arrayContaining([{ label: 'selected TLS', value: 900 }, { label: 'another TLS', value: 7 }]))
    const dial = view.getComponent(Dial)
    expect(dial.props('mode')).toBe('basics')
    view.vm.side = 'c'
    await flushPromises()
    const detour = dial.getComponent(Select)
    detour.vm.$emit('dropdownVisibleChange', true)
    await flushPromises()
    expect(detour.props('options')).toContainEqual({ label: 'stored-outbound', value: 'stored-outbound' })
    expect(transport.find('POST', 'api/outbounds/options').some(req =>
      (req.data as { kind?: string }).kind === 'all')).toBe(true)
    view.vm.inbound.tag = 'edited'
    await view.vm.saveChanges()
    expect(form()).toMatchObject({ action: 'edit', response: 'inboundSaved' })
    expect(form()).not.toHaveProperty('clientSelection')
  })

  it('keeps unresolved TLS IDs and ignores an older selected-template lookup', async () => {
    const stale = defer()
    transport.setHandler(req => {
      if (req.url === 'api/inbounds') {
        const id = Number(req.params.id)
        return ok({ inbounds: [detail(id, { type: 'vless', tls_id: id + 800 })] })
      }
      if (req.params.q === '815') return stale.promise
      if (req.params.q === '816') return page([{ id: 1816, name: 'substring only' }])
      return fail('unexpected request')
    })
    const view = await load(15)
    await view.setProps({ id: 16 })
    await flushPromises()
    stale.resolve(page([{ id: 815, name: 'old template' }]))
    await flushPromises()
    expect(view.vm.inbound.tls_id).toBe(816)
    const tls = view.getComponent(InTLS).getComponent(Select)
    expect(tls.props('options')).toEqual([{ value: 0, label: 'None' }, { value: 816, label: '#816' }])
    expect(transport.find('GET', 'api/tls/page')).toHaveLength(2)
  })
})

describe('inbound modal draft and request identity', () => {
  it('isolates stale details across ID switches and close/reopen, and retries a failed detail explicitly', async () => {
    const first = defer()
    const closed = defer()
    let thirdLoads = 0
    transport.setHandler(req => {
      if (req.url === 'api/save') return resolved()
      if (req.params.id === '10') return first.promise
      if (req.params.id === '20') return closed.promise
      thirdLoads++
      return thirdLoads === 1 ? fail('detail refused') : ok({ inbounds: [detail(30)] })
    })
    const view = await load(10)
    await view.setProps({ id: 20 })
    first.resolve(ok({ inbounds: [detail(10)] }))
    await flushPromises()
    expect(view.vm.ready).toBe(false)
    await view.setProps({ visible: false })
    await view.setProps({ visible: true, id: 30 })
    await flushPromises()
    expect(view.text()).toContain('detail refused')
    expect(view.findComponent(Listen).exists()).toBe(false)
    await view.vm.saveChanges()
    expect(sent()).toHaveLength(0)
    const refresh = view.findAll('button').find(button => button.text() === 'Refresh')
    expect(refresh).toBeDefined()
    await refresh!.trigger('click')
    await flushPromises()
    expect(view.vm.inbound.tag).toBe('inbound-30')
    closed.resolve(ok({ inbounds: [detail(20)] }))
    await flushPromises()
    expect(view.vm.inbound.tag).toBe('inbound-30')
    expect(thirdLoads).toBe(2)
  })

  it('preserves the failed draft, never repeats a save, and ignores a prior save after reopening', async () => {
    const oldSave = defer()
    let posts = 0
    transport.setHandler(req => {
      if (req.url !== 'api/save') return fail('unexpected request')
      posts++
      return posts === 1 ? fail('duplicate tag') : oldSave.promise
    })
    const view = await load()
    await chooseType('vless')
    await scopeMode('all')
    view.vm.inbound.tag = 'draft'
    await view.vm.saveChanges()
    expect(view.text()).toContain('duplicate tag')
    expect(view.vm.inbound.tag).toBe('draft')
    expect(view.vm.clientScope).toEqual({ mode: 'all' })
    expect(posts).toBe(1)
    const request = view.vm.saveChanges()
    await view.vm.saveChanges()
    await flushPromises()
    expect(posts).toBe(2)
    await view.setProps({ visible: false })
    await view.setProps({ visible: true })
    view.vm.inbound.tag = 'new dialog'
    oldSave.resolve(resolved('pending'))
    await request
    expect(view.vm.inbound.tag).toBe('new dialog')
    expect(view.emitted('saved')).toBeUndefined()
    expect(view.emitted('close')).toBeUndefined()
    expect(posts).toBe(2)
  })
})
