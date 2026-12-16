import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { Select } from 'ant-design-vue'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import Data from '@/store/modules/data'
import { fail, installTransport, ok, type TestTransport, type TransportReply } from '@/clients/testTransport'
import RelaySettings from './RelaySettings.vue'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

const optionsPath = 'api/relayInboundOptions'
const first = { id: 11, tag: 'first-inbound' }
const second = { id: 22, tag: 'second-inbound' }
const other = { id: 33, tag: 'other-group-inbound' }
const plan = {
  id: 9, name: 'Existing plan', updatedAt: 0, usedBy: [],
  entries: [{ name: 'Plan edge', server: 'plan.example', server_port: 443 }],
}

const details = (id: number) => ok({ inbounds: [{
  id,
  addrs: [{ remark: `Default ${id}`, server: `edge-${id}.example`, server_port: 8443, tls: { enabled: true } }],
}] })

const deferred = () => {
  let resolve!: (reply: TransportReply) => void
  const promise = new Promise<TransportReply>((done) => { resolve = done })
  return { promise, resolve }
}

let transport: TestTransport
let view: ReturnType<typeof mount> | undefined

const mountRelay = (props = {}) => {
  view = mount(RelaySettings, {
    props: {
      visible: true,
      groupId: 1,
      groupName: 'One',
      members: [{ id: 7, clientId: 70, clientName: 'visible member' }],
      ...props,
    },
    global: { plugins: [antd, i18n], stubs: { Teleport: true, AppIcon: true } },
  })
  return view
}

const selects = () => view!.findAllComponents(Select)
const labels = (selector = 0) => (selects()[selector].props('options') as { label: string }[]).map(row => row.label)
const choose = async (selector: number, id: number) => {
  const select = selects()[selector]
  select.vm.$emit('update:value', id)
  select.vm.$emit('change', id)
  await flushPromises()
}
const button = (text: string) => view!.findAll('button').find(button => button.text().trim() === text)!
const posted = (url: string) => transport.find('POST', url).map(request => Object.fromEntries(new URLSearchParams(String(request.data))))

beforeEach(() => {
  setActivePinia(createPinia())
  i18n.global.locale.value = 'en'
})

afterEach(() => {
  view?.unmount()
  view = undefined
  transport.restore()
  vi.restoreAllMocks()
  vi.unstubAllGlobals()
})

describe('RelaySettings group inbound options', () => {
  it('uses paged group options and server member order with empty cache and keeps plan and default actions', async () => {
    let boundPlanId = 9
    transport = installTransport((req) => {
      if (req.url === 'api/relayPlans') return ok([plan])
      if (req.url === 'api/relayBindings') return ok(boundPlanId > 0 ? [{ groupId: 1, inboundId: 22, planId: boundPlanId }] : [])
      if (req.url === 'api/inbounds') return details(Number(req.params.id))
      if (req.url === 'api/assignRelayPlan') {
        boundPlanId = Number(new URLSearchParams(String(req.data)).get('planId'))
        return ok(null)
      }
      if (req.url === 'api/saveInboundRelay' || req.url === 'api/saveRelayPlan') return ok({ id: 9 })
      if (req.url !== optionsPath) return fail('unexpected request')
      if (req.params.inboundId === 11) return ok({ items: [first], memberNames: ['visible member'] })
      if (req.params.inboundId === 22) return ok({ items: [second], memberNames: ['later-page member', 'visible member'] })
      if (req.params.after === 11 || req.params.q === 'second') return ok({ items: [second] })
      return ok({ items: [first], nextAfter: 11 })
    })
    const wrapper = mountRelay()
    await flushPromises()
    expect(Data().clients).toEqual([])
    expect(Data().inbounds).toEqual([])
    expect(labels()).toEqual([first.tag])
    expect(transport.find('GET', 'api/inbounds').map(request => request.params)).toEqual([{ id: 11 }])
    expect(wrapper.get('.preview-members').text()).toContain('visible member')

    selects()[1].vm.$emit('popupScroll', { target: { scrollHeight: 90, clientHeight: 50, scrollTop: 38 } })
    await flushPromises()
    expect(transport.find('GET', optionsPath).at(-1)?.params.after).toBe(11)
    expect(labels(1)).toEqual([first.tag, second.tag])
    await choose(1, 22)
    expect(wrapper.get('.preview-members').text()).toContain('later-page member、visible member')
    expect(wrapper.get('.preview-list').text()).toContain('Plan edge')
    expect(transport.find('GET', 'api/inbounds').map(request => request.params.id)).toEqual([11, 22])

    selects()[1].vm.$emit('search', 'second')
    await vi.waitFor(() => expect(transport.find('GET', optionsPath).at(-1)?.params.q).toBe('second'))
    await flushPromises()
    expect(labels(1)).toEqual([second.tag, first.tag])
    await button(i18n.global.t('relay.applyToGroup', { name: 'One' })).trigger('click')
    await flushPromises()
    expect(posted('api/assignRelayPlan')).toEqual([{ groupId: '1', inboundId: '22', planId: '9' }])
    await button(i18n.global.t('relay.unbind')).trigger('click')
    await flushPromises()
    expect(posted('api/assignRelayPlan').at(-1)).toEqual({ groupId: '1', inboundId: '22', planId: '0' })
    expect(wrapper.get('.preview-list').text()).toContain('edge-22.example')

    await button(i18n.global.t('relay.saveInboundDefault')).trigger('click')
    await flushPromises()
    const [savedDefault] = posted('api/saveInboundRelay')
    expect(savedDefault.inboundId).toBe('11')
    expect(JSON.parse(savedDefault.addrs)).toEqual([{ remark: 'Default 11', server: 'edge-11.example', server_port: 8443, tls: { enabled: true } }])
    vi.stubGlobal('prompt', vi.fn(() => 'New plan'))
    await button(i18n.global.t('relay.savePlanOnly')).trigger('click')
    await flushPromises()
    expect(posted('api/saveRelayPlan')[0].name).toBe('New plan')
    expect(transport.requests.some(request => request.url === 'api/load' || request.url.startsWith('api/clients'))).toBe(false)
  })

  it('keeps selected details and member preview isolated from failed or late selections and group replies', async () => {
    const oldSelection = deferred()
    const oldGroup = deferred()
    const oldDetail = deferred()
    let group2Opens = 0
    transport = installTransport((req) => {
      if (req.url === 'api/relayPlans' || req.url === 'api/relayBindings') return ok([])
      if (req.url === 'api/inbounds') {
        if (group2Opens === 1 && req.params.id === 33) return oldDetail.promise
        return details(Number(req.params.id))
      }
      if (req.url !== optionsPath) return fail('unexpected request')
      if (req.params.groupId === 1) {
        if (req.params.inboundId === 22) return oldSelection.promise
        if (req.params.inboundId === 11) return ok({ items: [first], memberNames: ['First only'] })
        return ok({ items: [first, second] })
      }
      if (req.params.groupId === 3) return oldGroup.promise
      if (req.params.inboundId === 33) return ok({ items: [other], memberNames: ['Other only'] })
      group2Opens++
      return ok({ items: [other] })
    })
    const wrapper = mountRelay()
    await flushPromises()
    await choose(1, 22)
    await choose(1, 11)
    oldSelection.resolve(fail('old selection failed'))
    await flushPromises()
    expect(wrapper.get('.preview-members').text()).toContain('First only')
    expect(wrapper.find('[role="alert"]').exists()).toBe(false)

    await wrapper.setProps({ groupId: 3 })
    await flushPromises()
    await wrapper.setProps({ groupId: 2 })
    await flushPromises()
    await wrapper.setProps({ visible: false })
    await wrapper.setProps({ visible: true })
    await flushPromises()
    oldGroup.resolve(fail('old group failed'))
    oldDetail.resolve(ok({ inbounds: [{ id: 33, addrs: [{ remark: 'old', server: 'old.example', server_port: 443 }] }] }))
    await flushPromises()
    expect(labels()).toEqual([other.tag])
    expect(wrapper.get('.preview-members').text()).toContain('Other only')
    expect(wrapper.get('.preview-list').text()).toContain('edge-33.example')
    expect(wrapper.get('.preview-list').text()).not.toContain('old.example')
    expect(wrapper.find('[role="alert"]').exists()).toBe(false)
  })

  it('keeps loaded members on failure, retries the same cursor and applies to the whole group relation', async () => {
    let failSecondPage = true
    transport = installTransport((req) => {
      if (req.url === 'api/relayPlans' || req.url === 'api/relayBindings') return ok([])
      if (req.url === 'api/inbounds') return details(11)
      if (req.url === 'api/assignRelayPlan') return ok(null)
      if (req.url !== optionsPath) return fail('unexpected request')
      if (req.params.memberAfter === 20) {
        if (failSecondPage) return fail('preview unavailable', null, 503)
        return ok({ items: [first], memberNames: ['second page member'], nextMemberAfter: 40 })
      }
      if (req.params.memberAfter === 40) return ok({ items: [first], memberNames: ['last page member'] })
      if (req.params.inboundId === 11) return ok({ items: [first], memberNames: ['first page member'], nextMemberAfter: 20 })
      return ok({ items: [first] })
    })
    const wrapper = mountRelay()
    await flushPromises()
    expect(Data().clients).toEqual([])
    const preview = wrapper.get('.preview-members')
    const more = i18n.global.t('relay.loadMoreMembers')
    const readMore = () => button(more).trigger('click')
    expect(preview.text()).toContain('first page member')

    await readMore()
    await flushPromises()
    expect(preview.text()).toContain('first page member')
    expect(preview.get('[role="alert"]').text()).toBe(i18n.global.t('failed'))
    await button(i18n.global.t('relay.applyToGroup', { name: 'One' })).trigger('click')
    await flushPromises()
    expect(posted('api/assignRelayPlan')).toEqual([{ groupId: '1', inboundId: '11', planId: '0' }])

    failSecondPage = false
    await readMore()
    await flushPromises()
    expect(preview.text()).toContain('first page member、second page member')
    expect(preview.find('[role="alert"]').exists()).toBe(false)
    await readMore()
    await flushPromises()
    expect(preview.text()).toContain('first page member、second page member、last page member')
    expect(button(more)).toBeUndefined()
    expect(transport.find('GET', optionsPath).flatMap(req => req.params.memberAfter ? [req.params.memberAfter] : [])).toEqual([20, 20, 40])
    expect(transport.find('GET', 'api/inbounds')).toHaveLength(1)
    expect(transport.requests.some(req => req.url === 'api/load' || req.url.startsWith('api/clients'))).toBe(false)
  })

  it('discards delayed member pages on inbound or group change and when closing and reopening', async () => {
    const pending = [deferred(), deferred(), deferred()]
    let nextRequest = 0
    transport = installTransport((req) => {
      if (req.url === 'api/relayPlans' || req.url === 'api/relayBindings') return ok([])
      if (req.url === 'api/inbounds') return details(Number(req.params.id))
      if (req.url !== optionsPath) return fail('unexpected request')
      if (req.params.memberAfter) return pending[nextRequest++].promise
      if (req.params.inboundId === 11) return ok({ items: [first], memberNames: ['first current'], nextMemberAfter: 20 })
      if (req.params.inboundId === 22) return ok({ items: [second], memberNames: ['second current'] })
      if (req.params.inboundId === 33) return ok({ items: [other], memberNames: ['other current'], nextMemberAfter: 30 })
      return ok({ items: req.params.groupId === 1 ? [first, second] : [other] })
    })
    const wrapper = mountRelay()
    const readMore = async () => {
      await button(i18n.global.t('relay.loadMoreMembers')).trigger('click')
      await flushPromises()
    }
    const members = () => wrapper.get('.preview-members').text()
    await flushPromises()
    await readMore()
    await choose(1, 22)
    pending[0].resolve(ok({ items: [first], memberNames: ['late inbound name'] }))
    await flushPromises()
    expect(members()).toContain('second current')
    expect(members()).not.toContain('late inbound name')

    await choose(1, 11)
    await readMore()
    await wrapper.setProps({ groupId: 2 })
    await flushPromises()
    pending[1].resolve(fail('late group failure'))
    await flushPromises()
    expect(members()).toContain('other current')
    expect(wrapper.find('.preview-members [role="alert"]').exists()).toBe(false)

    await readMore()
    await wrapper.setProps({ visible: false })
    await wrapper.setProps({ visible: true })
    await flushPromises()
    pending[2].resolve(ok({ items: [other], memberNames: ['late closed name'], nextMemberAfter: 60 }))
    await flushPromises()
    expect(members()).toContain('other current')
    expect(members()).not.toContain('late closed name')
    expect(nextRequest).toBe(3)
  })

  it('distinguishes an options failure from an unbound group and retries explicitly', async () => {
    let down = true
    transport = installTransport((req) => {
      if (req.url === 'api/relayPlans' || req.url === 'api/relayBindings') return ok([])
      if (req.url === 'api/inbounds') return details(Number(req.params.id))
      if (req.url === optionsPath) {
        if (down) return fail('unavailable', null, 503)
        return ok({ items: [other], unbound: true })
      }
      return fail('unexpected request')
    })
    const wrapper = mountRelay()
    await flushPromises()
    expect(wrapper.find('[role="alert"]').exists()).toBe(true)
    expect(wrapper.find('.preview-members').exists()).toBe(false)
    expect(transport.find('GET', 'api/inbounds')).toHaveLength(0)

    down = false
    await button(i18n.global.t('ui.dbAdmin.refresh')).trigger('click')
    await flushPromises()
    expect(wrapper.get('.preview-members').text()).toContain(i18n.global.t('relay.noBoundMembers'))
    expect(labels()).toEqual([other.tag])
  })
})
