import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import Data from '@/store/modules/data'
import { installTransport, ok, fail, type TestTransport } from '@/clients/testTransport'
import { useOutboundOptions } from './useOutboundOptions'
import Selector from '@/components/protocols/Selector.vue'
import UrlTest from '@/components/protocols/UrlTest.vue'
import Dial from '@/components/Dial.vue'
import ShadowTls from '@/components/protocols/ShadowTls.vue'
import type { Inbound } from '@/types/inbounds'
import { nextTick, reactive } from 'vue'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

let transport: TestTransport

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  transport = installTransport((req) => {
    if (req.url === 'api/outbounds/options') return ok({ items: [], nextCursor: '' })
    return ok({})
  })
})

afterEach(() => {
  transport.restore()
})

const settle = async () => {
  await flushPromises()
  await new Promise(resolve => setTimeout(resolve, 0))
  await flushPromises()
}

const optionRow = (id: number, kind: 'outbound' | 'endpoint', tag: string, type = 'socks') => ({ id, kind, type, tag })

describe('bounded outbound options search, paging and selected backfill', () => {
  it('backfills selected tags in one bounded request and pages search results', async () => {
    transport.setHandler((req) => {
      if (req.url !== 'api/outbounds/options') return ok({})
      const body = req.data as { kind: string, q?: string, cursor?: string, tags?: string[], limit?: number }
      if (body.tags) {
        return ok({
          items: [optionRow(7, 'endpoint', 'ep-selected', 'wireguard')],
          nextCursor: '',
        })
      }
      if (body.q === 'hk') {
        if (body.cursor) return ok({ items: [optionRow(12, 'outbound', 'hk-2')], nextCursor: '' })
        return ok({ items: [optionRow(11, 'outbound', 'hk-1')], nextCursor: 'cursor-2' })
      }
      return ok({ items: [], nextCursor: '' })
    })
    const remote = useOutboundOptions('all', 0, 2)
    await remote.backfill(['ep-selected', 'missing'])
    let calls = transport.find('POST', 'api/outbounds/options')
    expect(calls).toHaveLength(1)
    expect(calls[0].data).toEqual({ kind: 'all', tags: ['ep-selected', 'missing'], limit: 2 })
    expect(remote.options.value.map(o => o.value)).toEqual(['ep-selected', 'missing'])
    expect(remote.options.value[0]).toMatchObject({ kind: 'endpoint', type: 'wireguard' })

    await remote.searchNow('hk')
    calls = transport.find('POST', 'api/outbounds/options')
    expect(calls).toHaveLength(2)
    expect(calls[1].data).toEqual({ kind: 'all', q: 'hk', limit: 2 })
    expect(remote.hasMore.value).toBe(true)
    expect(remote.options.value.map(o => o.value)).toEqual(['ep-selected', 'missing', 'hk-1'])

    expect(await remote.loadMore()).toBe(true)
    calls = transport.find('POST', 'api/outbounds/options')
    expect(calls).toHaveLength(3)
    expect(calls[2].data).toEqual({ kind: 'all', q: 'hk', cursor: 'cursor-2', limit: 2 })
    expect(remote.options.value.map(o => o.value)).toEqual(['ep-selected', 'missing', 'hk-1', 'hk-2'])
    expect(remote.hasMore.value).toBe(false)
    expect(transport.requests.some(r => r.url === 'api/load' || r.url === 'api/clients/options')).toBe(false)
    remote.reset()
  })

  it('does not let a late search overwrite a newer one and surfaces bounded failures', async () => {
    const resolvers: Array<(value: ReturnType<typeof ok>) => void> = []
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/options') return new Promise(resolve => { resolvers.push(resolve) })
      return ok({})
    })
    const remote = useOutboundOptions('all', 0, 50)
    const first = remote.searchNow('old')
    const second = remote.searchNow('new')
    await vi.waitFor(() => expect(resolvers).toHaveLength(2))
    resolvers[1](ok({ items: [optionRow(2, 'outbound', 'new-1')], nextCursor: '' }))
    await second
    expect(remote.options.value.map(o => o.value)).toEqual(['new-1'])
    resolvers[0](ok({ items: [optionRow(1, 'outbound', 'old-1')], nextCursor: '' }))
    await first
    expect(remote.options.value.map(o => o.value)).toEqual(['new-1'])
    remote.reset()

    transport.setHandler(() => fail('options unavailable', { code: 'INTERNAL' }))
    const failed = useOutboundOptions('all', 0, 50)
    await failed.searchNow('x')
    expect(failed.error.value).toBeTruthy()
    expect(failed.hasMore.value).toBe(false)
    failed.reset()
  })
})

describe('remote outbound selectors keep other routes unchanged', () => {
  it('Selector and UrlTest backfill selected tags and never call the full outbound API', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/options') {
        const body = req.data as { tags?: string[] }
        if (body.tags) {
          return ok({ items: [optionRow(4, 'endpoint', 'ep-old', 'wireguard')], nextCursor: '' })
        }
        return ok({ items: [optionRow(1, 'outbound', 'out-1')], nextCursor: '' })
      }
      return ok({})
    })
    const selectorData = { type: 'selector', outbounds: ['ep-old'], default: 'ep-old' }
    const selector = mount(Selector, {
      props: { data: selectorData, remote: true },
      global: { plugins: [antd, i18n] },
    })
    await settle()
    expect(transport.find('POST', 'api/outbounds/options')[0].data).toMatchObject({ kind: 'all', tags: ['ep-old'] })
    expect(transport.requests.some(r => r.url === 'api/outbounds' || r.url === 'api/clients/options')).toBe(false)
    selector.unmount()

    transport.reset()
    const urlTestData = { type: 'urltest', outbounds: ['ep-old'] }
    const urlTest = mount(UrlTest, {
      props: { data: urlTestData, remote: true },
      global: { plugins: [antd, i18n] },
    })
    await settle()
    expect(transport.find('POST', 'api/outbounds/options')[0].data).toMatchObject({ kind: 'all', tags: ['ep-old'] })
    urlTest.unmount()
  })

  it('prunes a selected tag the server no longer knows without trusting local state', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/options') {
        const body = req.data as { tags?: string[] }
        if (body.tags) {
          return ok({ items: [optionRow(4, 'endpoint', 'ep-old', 'wireguard')], nextCursor: '' })
        }
      }
      return ok({})
    })
    const data = { type: 'selector', outbounds: ['ep-old', 'deleted-tag'], default: 'deleted-tag' }
    const selector = mount(Selector, {
      props: { data, remote: true },
      global: { plugins: [antd, i18n] },
    })
    await settle()
    expect(data.outbounds).toEqual(['ep-old'])
    expect('default' in data).toBe(false)
    selector.unmount()
  })

  it('keeps the cached selection when an older detour lookup returns no match', async () => {
    let resolveOld: ((response: ReturnType<typeof ok>) => void) | undefined
    transport.setHandler(req => {
      const body = req.data as { tags?: string[] }
      if (body.tags?.[0] === 'old-a') return new Promise(resolve => { resolveOld = resolve })
      return ok({ items: [optionRow(2, 'endpoint', 'cached-b')], nextCursor: '' })
    })
    const dial = reactive({ detour: 'cached-b' })
    const wrapper = mount(Dial, { props: { dial, mode: 'outbound' }, global: { plugins: [antd, i18n] } })
    await settle()
    dial.detour = 'old-a'
    await vi.waitFor(() => expect(resolveOld).toBeDefined())
    dial.detour = 'cached-b'
    await nextTick()
    resolveOld?.(ok({ items: [], nextCursor: '' }))
    await settle()
    expect(dial.detour).toBe('cached-b')
    expect(transport.find('POST', 'api/outbounds/options')).toHaveLength(2)
    wrapper.unmount()
  })

  it('invalidates the old detour lookup when the editor closes and reopens on another draft', async () => {
    let resolveClosed: ((response: ReturnType<typeof ok>) => void) | undefined
    transport.setHandler(req => {
      const body = req.data as { tags?: string[] }
      if (body.tags?.[0] === 'closed-a') return new Promise(resolve => { resolveClosed = resolve })
      return ok({ items: [optionRow(2, 'outbound', 'reopened-b')], nextCursor: '' })
    })
    const first = reactive({ detour: 'closed-a' })
    const second = reactive({ detour: 'reopened-b' })
    const wrapper = mount(Dial, { props: { dial: first, mode: 'outbound' }, global: { plugins: [antd, i18n] } })
    await vi.waitFor(() => expect(resolveClosed).toBeDefined())
    await wrapper.setProps({ optionsActive: false, dial: second })
    await settle()
    expect(transport.find('POST', 'api/outbounds/options')).toHaveLength(1)
    await wrapper.setProps({ optionsActive: true })
    await settle()
    resolveClosed?.(ok({ items: [], nextCursor: '' }))
    await settle()
    expect(first.detour).toBe('closed-a')
    expect(second.detour).toBe('reopened-b')
    expect(transport.find('POST', 'api/outbounds/options')).toHaveLength(2)
    wrapper.unmount()
  })

  it('retains the draft on a failed lookup and only clears a confirmed missing detour on retry', async () => {
    let selectedCalls = 0
    transport.setHandler(req => {
      const { tags } = req.data as { tags?: string[] }
      if (tags && ++selectedCalls === 1) return fail('temporary lookup failure')
      const replacement = optionRow(3, 'outbound', 'replacement')
      return ok({ items: !tags || tags.includes('replacement') ? [replacement] : [], nextCursor: '' })
    })
    const dial = reactive<{ detour?: string }>({ detour: 'actually-missing' })
    const wrapper = mount(Dial, { props: { dial, mode: 'outbound' }, global: { plugins: [antd, i18n] } })
    await settle()
    const select = wrapper.findComponent({ name: 'ASelect' })
    expect(dial.detour).toBe('actually-missing')
    expect(select.props('notFoundContent')).toBe('temporary lookup failure')
    select.vm.$emit('dropdownVisibleChange', true)
    await settle()
    expect(selectedCalls).toBe(2)
    expect(dial.detour).toBeUndefined()
    expect(wrapper.text()).toContain('actually-missing')
    select.vm.$emit('update:value', 'replacement')
    await settle()
    expect(dial.detour).toBe('replacement')
    expect(wrapper.text()).not.toContain('actually-missing')
    select.vm.$emit('update:value', undefined)
    await nextTick()
    expect(dial.detour).toBeUndefined()
    wrapper.unmount()
  })

  it('reads the outbound Dial DNS section on open and retries without changing its draft', async () => {
    let requests = 0
    transport.setHandler(() => ++requests === 1
      ? fail('temporary DNS failure')
      : ok({ value: { servers: [{ tag: 'section-dns' }] } }))
    const dial = reactive({ domain_resolver: { server: 'saved-dns', strategy: 'ipv4_only' } })
    const wrapper = mount(Dial, { props: { dial, mode: 'outbound' }, global: { plugins: [antd, i18n] } })
    expect(transport.requests).toHaveLength(0)
    const select = wrapper.findComponent({ name: 'ASelect' })
    select.vm.$emit('dropdownVisibleChange', true)
    await settle()
    expect(transport.find('GET', 'api/config/sections/dns')).toHaveLength(1)
    expect(select.props('notFoundContent')).toBe('temporary DNS failure')
    expect(dial.domain_resolver.server).toBe('saved-dns')
    select.vm.$emit('dropdownVisibleChange', false)
    select.vm.$emit('dropdownVisibleChange', true)
    await settle()
    expect(transport.find('GET', 'api/config/sections/dns')).toHaveLength(2)
    expect(select.props('options')).toEqual([{ label: 'saved-dns', value: 'saved-dns' }, { label: 'section-dns', value: 'section-dns' }])
    select.vm.$emit('update:value', 'section-dns')
    await nextTick()
    expect(dial.domain_resolver).toEqual({ server: 'section-dns', strategy: 'ipv4_only' })
    select.vm.$emit('update:value', undefined)
    await nextTick()
    expect(dial.domain_resolver).toBeUndefined()
    wrapper.unmount()
  })

  it('enabling bounded choices keeps a blank draft out of the save model', async () => {
    const dial = reactive({})
    const wrapper = mount(Dial, {
      props: { dial, mode: 'outbound' },
      global: { plugins: [antd, i18n], stubs: { APopover: { template: '<div><slot /><slot name="content" /></div>' } } },
    })
    const switches = wrapper.findAllComponents({ name: 'ASwitch' })
    switches[0].vm.$emit('update:checked', true)
    switches[switches.length - 1].vm.$emit('update:checked', true)
    await settle()
    expect(wrapper.findAllComponents({ name: 'ASelect' })).toHaveLength(2)
    expect(JSON.stringify(dial)).toBe('{}')
    expect(transport.requests).toHaveLength(0)
    wrapper.unmount()
  })

  it('loads bounded detour and DNS options in both nested ShadowTLS Dials', async () => {
    transport.setHandler(req => req.url === 'api/config/sections/dns'
      ? ok({ value: { servers: [{ tag: 'section-dns' }] } })
      : ok({ items: [optionRow(1, 'outbound', 'saved-detour')], nextCursor: 'more' }))
    const handshake = () => ({ server: 'example.test', server_port: 443, detour: 'saved-detour', domain_resolver: 'saved-dns' })
    const data = { version: 3, handshake: handshake(), handshake_for_server_name: { 'sni.test': handshake() } } as unknown as Inbound
    const wrapper = mount(ShadowTls, { props: { data }, global: { plugins: [antd, i18n] } })
    const dials = wrapper.findAllComponents(Dial)
    expect(dials).toHaveLength(2)
    for (const dial of dials) {
      const controls = dial.findAllComponents({ name: 'ASelect' })
      expect(controls).toHaveLength(2)
      for (const control of controls) control.vm.$emit('dropdownVisibleChange', true)
      await settle()
    }
    expect(transport.find('GET', 'api/config/sections/dns')).toHaveLength(2)
    expect(transport.find('POST', 'api/outbounds/options').map(req => req.data)).toEqual([
      { kind: 'all', limit: 25 }, { kind: 'all', tags: ['saved-detour'], limit: 1 },
      { kind: 'all', limit: 25 }, { kind: 'all', tags: ['saved-detour'], limit: 1 },
    ])
    expect(transport.requests).toHaveLength(6)
    const nestedDetour = dials[1].findAllComponents({ name: 'ASelect' })[0]
    nestedDetour.vm.$emit('popupScroll', { target: { scrollTop: 20, clientHeight: 80, scrollHeight: 100 } })
    await settle()
    expect(transport.find('POST', 'api/outbounds/options').at(-1)?.data).toEqual({ kind: 'all', cursor: 'more', limit: 25 })
    expect(transport.requests).toHaveLength(7)
    wrapper.unmount()
  })

  it('Dial uses bounded options only in outbound mode', async () => {
    const dial = { detour: 'ep-old' }
    const remote = mount(Dial, {
      props: { dial, mode: 'outbound' },
      global: { plugins: [antd, i18n] },
    })
    await settle()
    expect(transport.find('POST', 'api/outbounds/options')).toHaveLength(1)
    expect(transport.find('POST', 'api/outbounds/options')[0].data).toMatchObject({ kind: 'all', tags: ['ep-old'] })
    remote.unmount()

    transport.reset()
    Data().outbounds = [{ id: 1, type: 'direct', tag: 'legacy-out' } as never]
    Data().endpoints = [{ id: 2, type: 'wireguard', tag: 'legacy-ep' } as never]
    const legacy = mount(Dial, {
      props: { dial: { detour: 'legacy-out' } },
      global: { plugins: [antd, i18n] },
    })
    await settle()
    expect(transport.find('POST', 'api/outbounds/options')).toHaveLength(0)
    expect(transport.requests).toHaveLength(0)
    legacy.unmount()
  })
})
