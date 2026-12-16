import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import UserIps from './UserIps.vue'
import { installTransport, ok, fail, type TestTransport, type TransportReply } from '@/clients/testTransport'
import { push } from 'notivue'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))
vi.mock('@/router', () => ({ default: { push: vi.fn() } }))

const ipItem = (ip: string, sessions = 1, since = 1700000000) => ({ ip, sessions, since })

const ipPage = (clientId: number, ips: ReturnType<typeof ipItem>[], extra: Record<string, unknown> = {}) => ({
  clientId,
  count: ips.length,
  limit: 5,
  ips,
  nextCursor: '',
  sampledAt: 1700000000123,
  ...extra,
})

let transport: TestTransport
let wrapper: ReturnType<typeof mount> | null = null

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  vi.mocked(push.error).mockClear()
  vi.mocked(push.success).mockClear()
  transport = installTransport((req) => {
    if (req.url === 'api/logout') return ok(null)
    return ok(null)
  })
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
  transport.restore()
})

const settle = async () => {
  await flushPromises()
  await new Promise(resolve => setTimeout(resolve, 0))
  await flushPromises()
}

const mountIps = async (props: Record<string, unknown> = {}) => {
  const w = mount(UserIps, {
    props: { visible: false, user: 'Alice', ...props },
    global: { plugins: [antd, i18n], stubs: { teleport: true } },
    attachTo: document.body,
  })
  if (props.visible !== true) await w.setProps({ visible: true })
  await flushPromises()
  return w
}

const buttonByText = (w: ReturnType<typeof mount>, text: string) =>
  w.findAll('button').find(button => button.text().trim() === text) ?? null

describe('UserIps stable client ID IP details', () => {
  it('loads clients/:id/ips first page with limit 50, preserving prefixes and second timestamps', async () => {
    const ipv4 = '203.0.113.10/32'
    const ipv6 = '2001:db8:abcd::/64'
    const since = 1700000000
    transport.setHandler((req) => {
      if (req.url === 'api/clients/101/ips') {
        return ok(ipPage(101, [ipItem(ipv6, 2, since), ipItem(ipv4, 1, since + 60)], { count: 3, limit: 6 }))
      }
      return ok({})
    })
    wrapper = await mountIps({ clientId: 101, user: 'same-name' })
    await vi.waitFor(() => expect(transport.find('GET', 'api/clients/101/ips')).toHaveLength(1))
    const call = transport.find('GET', 'api/clients/101/ips')[0]
    expect(call.params).toEqual({ limit: 50 })
    expect('cursor' in call.params).toBe(false)
    expect(wrapper!.text()).toContain(ipv4)
    expect(wrapper!.text()).toContain(ipv6)
    expect(wrapper!.text()).toContain(new Date(since * 1000).toLocaleString())
    expect(wrapper!.text()).toContain(new Date((since + 60) * 1000).toLocaleString())
    expect(wrapper!.text()).toContain('Total 3')
    expect(wrapper!.text()).toContain(i18n.global.t('client.ipListHint', { limit: '6' }))
    expect(transport.find('GET', 'api/userIps')).toHaveLength(0)
  })

  it('pages forward and backward with opaque cursors and keeps only one current page', async () => {
    const cursor2 = 'b3BhcXVlLWN1cnNvci0y'
    const cursor3 = 'b3BhcXVlLWN1cnNvci0z'
    const ip1 = '198.51.100.1/32'
    const ip2 = '2001:db8:1::/64'
    const ip3 = '2001:db8:2::/64'
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/101/ips') return ok({})
      if (req.params.cursor === cursor2) return ok(ipPage(101, [ipItem(ip2, 2, 1700000100)], { count: 3, limit: 0, nextCursor: cursor3 }))
      if (req.params.cursor === cursor3) return ok(ipPage(101, [ipItem(ip3, 3, 1700000200)], { count: 3, limit: 0, nextCursor: '' }))
      return ok(ipPage(101, [ipItem(ip1, 1, 1700000000)], { count: 3, limit: 0, nextCursor: cursor2 }))
    })
    wrapper = await mountIps({ clientId: 101, user: 'Alice' })
    await vi.waitFor(() => expect(wrapper!.text()).toContain(ip1))
    expect(wrapper!.text()).toContain('∞')

    const next = buttonByText(wrapper, i18n.global.t('client.exportNextPage'))
    expect(next).toBeTruthy()
    await next!.trigger('click')
    await vi.waitFor(() => expect(wrapper!.text()).toContain(ip2))
    expect(wrapper!.text()).not.toContain(ip1)
    expect(transport.find('GET', 'api/clients/101/ips')[1].params).toEqual({ limit: 50, cursor: cursor2 })

    await buttonByText(wrapper!, i18n.global.t('client.exportNextPage'))!.trigger('click')
    await vi.waitFor(() => expect(wrapper!.text()).toContain(ip3))
    expect(wrapper!.text()).not.toContain(ip2)
    expect(transport.find('GET', 'api/clients/101/ips')[2].params).toEqual({ limit: 50, cursor: cursor3 })
    expect(buttonByText(wrapper!, i18n.global.t('client.exportNextPage'))!.attributes('disabled')).toBeDefined()

    await buttonByText(wrapper, i18n.global.t('client.exportPrevPage'))!.trigger('click')
    await vi.waitFor(() => expect(wrapper!.text()).toContain(ip2))
    expect(wrapper!.text()).not.toContain(ip3)
    expect(transport.find('GET', 'api/clients/101/ips')[3].params).toEqual({ limit: 50, cursor: cursor2 })

    await buttonByText(wrapper!, i18n.global.t('client.exportPrevPage'))!.trigger('click')
    await vi.waitFor(() => expect(wrapper!.text()).toContain(ip1))
    expect(wrapper!.text()).not.toContain(ip2)
    const last = transport.find('GET', 'api/clients/101/ips')
    expect(last).toHaveLength(5)
    expect(last[4].params).toEqual({ limit: 50 })
    expect('cursor' in last[4].params).toBe(false)
    expect(buttonByText(wrapper!, i18n.global.t('client.exportPrevPage'))!.attributes('disabled')).toBeDefined()
  })

  it('distinguishes empty data, unauthorized and unavailable states without raw details', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/logout') return ok(null)
      if (req.url === 'api/clients/101/ips') {
        return ok(ipPage(101, [], { count: 0, limit: 0 }))
      }
      return ok({})
    })
    wrapper = await mountIps({ clientId: 101, user: 'Alice' })
    await vi.waitFor(() => expect(wrapper!.text()).toContain(i18n.global.t('client.ipEmpty')))
    expect(wrapper!.text()).not.toContain(i18n.global.t('client.ipUnauthorized'))
    expect(wrapper!.text()).not.toContain(i18n.global.t('client.ipUnavailable'))
    wrapper.unmount()
    wrapper = null
    transport.reset()

    transport.setHandler((req) => {
      if (req.url === 'api/logout') return ok(null)
      if (req.url === 'api/clients/101/ips') {
        return fail('Invalid login Bearer secret-auth', { code: 'SECRET_AUTH', message: 'secret-auth' }, 401)
      }
      return ok({})
    })
    wrapper = await mountIps({ clientId: 101, user: 'Alice' })
    await vi.waitFor(() => expect(wrapper!.text()).toContain(i18n.global.t('client.ipUnauthorized')))
    await vi.waitFor(() => expect(transport.requests.some(r => r.url === 'api/logout')).toBe(true), { timeout: 1000 })
    expect(vi.mocked(push.error)).toHaveBeenCalled()
    expect(wrapper!.text()).not.toContain(i18n.global.t('client.ipUnavailable'))
    expect(wrapper!.text()).not.toContain(i18n.global.t('client.ipEmpty'))
    expect(wrapper!.text()).not.toContain('secret-auth')
    expect(wrapper!.text()).not.toContain('Bearer')
    expect(transport.find('GET', 'api/clients/101/ips')).toHaveLength(1)
    await settle()
    expect(transport.find('GET', 'api/clients/101/ips')).toHaveLength(1)
    wrapper.unmount()
    wrapper = null
    transport.reset()

    transport.setHandler((req) => {
      if (req.url === 'api/logout') return ok(null)
      if (req.url === 'api/clients/101/ips') {
        return fail('secret dependency detail', { code: 'DEPENDENCY_UNAVAILABLE', message: 'secret dependency detail' }, 200)
      }
      return ok({})
    })
    wrapper = await mountIps({ clientId: 101, user: 'Alice' })
    await vi.waitFor(() => expect(wrapper!.text()).toContain(i18n.global.t('client.ipUnavailable')))
    expect(wrapper!.text()).not.toContain(i18n.global.t('client.ipUnauthorized'))
    expect(wrapper!.text()).not.toContain(i18n.global.t('client.ipEmpty'))
    expect(wrapper!.text()).not.toContain('secret dependency detail')
    expect(transport.find('GET', 'api/clients/101/ips')).toHaveLength(1)
    expect(transport.requests.some(r => r.url === 'api/logout')).toBe(false)
    await settle()
    expect(transport.find('GET', 'api/clients/101/ips')).toHaveLength(1)
  })

  it('shows unavailable on expired cursor, clears the page, and reloads first page from the native refresh control', async () => {
    let fresh = false
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/101/ips') return ok({})
      if (req.params.cursor === 'stale_cursor') {
        return fail('secret invalid cursor', { code: 'INVALID_CURSOR', message: 'secret invalid cursor' }, 200)
      }
      if (fresh) {
        return ok(ipPage(101, [ipItem('2001:db8:ff::/64', 1, 1700000500)], { count: 1, limit: 2 }))
      }
      return ok(ipPage(101, [ipItem('198.51.100.9/32', 1, 1700000000)], { count: 2, limit: 2, nextCursor: 'stale_cursor' }))
    })
    wrapper = await mountIps({ clientId: 101, user: 'Alice' })
    await vi.waitFor(() => expect(wrapper!.text()).toContain('198.51.100.9/32'))
    await buttonByText(wrapper, i18n.global.t('client.exportNextPage'))!.trigger('click')
    await vi.waitFor(() => expect(wrapper!.text()).toContain(i18n.global.t('client.ipUnavailable')))
    expect(wrapper!.text()).not.toContain('198.51.100.9/32')
    expect(wrapper!.text()).not.toContain('secret invalid cursor')
    expect(transport.find('GET', 'api/clients/101/ips')).toHaveLength(2)
    await settle()
    expect(transport.find('GET', 'api/clients/101/ips')).toHaveLength(2)

    fresh = true
    const refresh = wrapper.find(`button[aria-label="${i18n.global.t('actions.update')}"]`)
    expect(refresh.exists()).toBe(true)
    await refresh.trigger('click')
    await vi.waitFor(() => expect(wrapper!.text()).toContain('2001:db8:ff::/64'))
    const calls = transport.find('GET', 'api/clients/101/ips')
    expect(calls).toHaveLength(3)
    expect(calls[2].params).toEqual({ limit: 50 })
    expect('cursor' in calls[2].params).toBe(false)
    expect(wrapper!.text()).not.toContain(i18n.global.t('client.ipUnavailable'))
  })

  it.each([
    ['clientId mismatch', { clientId: 999 }],
    ['negative count', { count: -1 }],
    ['non-numeric limit', { limit: '5' }],
    ['ips not array', { ips: 'bad' }],
    ['ips more than count', { ips: [ipItem('198.51.100.1/32')], count: 0 }],
    ['invalid ip', { ips: [{ ip: '', sessions: 1, since: 1700000000 }] }],
    ['invalid sessions', { ips: [{ ip: '198.51.100.1/32', sessions: -1, since: 1700000000 }] }],
    ['invalid since', { ips: [{ ip: '198.51.100.1/32', sessions: 1, since: '1700000000' }] }],
    ['duplicate ip', { ips: [ipItem('198.51.100.1/32'), ipItem('198.51.100.1/32')] }],
    ['invalid nextCursor', { nextCursor: 12 }],
    ['invalid sampledAt', { sampledAt: 'now' }],
  ])('rejects invalid response as unavailable without fake data: %s', async (_name, overrides) => {
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/101/ips') return ok({})
      return ok({ ...ipPage(101, [ipItem('198.51.100.1/32')]), ...overrides })
    })
    wrapper = await mountIps({ clientId: 101, user: 'Alice' })
    await vi.waitFor(() => expect(wrapper!.text()).toContain(i18n.global.t('client.ipUnavailable')))
    expect(wrapper!.text()).not.toContain(i18n.global.t('client.ipEmpty'))
    expect(wrapper!.text()).not.toContain('198.51.100.1/32')
    expect(transport.find('GET', 'api/userIps')).toHaveLength(0)
  })

  it('drops late responses after switching clients and after closing, then loads fresh for the new open', async () => {
    const pending: Array<{ clientId: number; resolve: (reply: TransportReply) => void }> = []
    let stubResolve: ((reply: TransportReply) => void) | null = null
    transport.setHandler((req) => {
      if (req.url === 'api/logout') return ok(null)
      const match = /^api\/clients\/(\d+)\/ips$/.exec(req.url)
      if (match) {
        const clientId = Number(match[1])
        let resolve: (reply: TransportReply) => void = () => {}
        const promise = new Promise<TransportReply>(res => { resolve = res })
        if (clientId === 102) stubResolve = resolve
        pending.push({ clientId, resolve })
        return promise
      }
      return ok({})
    })
    wrapper = await mountIps({ clientId: 101, user: 'same-name' })
    await vi.waitFor(() => expect(pending).toHaveLength(1))
    await wrapper.setProps({ clientId: 102, user: 'same-name' })
    await vi.waitFor(() => expect(pending).toHaveLength(2))
    expect(pending[1].clientId).toBe(102)
    stubResolve!(ok(ipPage(102, [ipItem('2001:db8:102::/64', 1, 1700000100)], { count: 1, limit: 1 })))
    await vi.waitFor(() => expect(wrapper!.text()).toContain('2001:db8:102::/64'))
    pending[0].resolve(ok(ipPage(101, [ipItem('198.51.100.101/32', 9, 1700000000)], { count: 1, limit: 1 })))
    await settle()
    expect(wrapper!.text()).toContain('2001:db8:102::/64')
    expect(wrapper!.text()).not.toContain('198.51.100.101/32')

    await wrapper.setProps({ visible: false })
    await wrapper.setProps({ visible: true, clientId: 101, user: 'same-name' })
    await vi.waitFor(() => expect(pending).toHaveLength(3))
    expect(pending[2].clientId).toBe(101)
    await wrapper.setProps({ visible: false })
    pending[2].resolve(ok(ipPage(101, [ipItem('198.51.100.101/32', 9, 1700000000)], { count: 1, limit: 1 })))
    await settle()
    expect(wrapper!.text()).not.toContain('198.51.100.101/32')
    expect(transport.requests.some(r => r.url === 'api/userIps')).toBe(false)

    await wrapper.setProps({ visible: true, clientId: 101, user: 'same-name' })
    await vi.waitFor(() => expect(pending).toHaveLength(4))
    pending[3].resolve(ok(ipPage(101, [ipItem('198.51.100.201/32', 1, 1700000200)], { count: 1, limit: 1 })))
    await vi.waitFor(() => expect(wrapper!.text()).toContain('198.51.100.201/32'))
    expect(transport.find('GET', 'api/userIps')).toHaveLength(0)
  })

  it('keeps the original legacy userIps caller working without clientId', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/userIps') {
        return ok({ count: 1, limit: 7, ips: [ipItem('198.51.100.7', 1, 1700000000)] })
      }
      return ok({})
    })
    wrapper = await mountIps({ user: 'legacy-name' })
    await vi.waitFor(() => expect(wrapper!.text()).toContain('198.51.100.7'))
    const calls = transport.find('GET', 'api/userIps')
    expect(calls).toHaveLength(1)
    expect(calls[0].params).toEqual({ user: 'legacy-name' })
    expect(transport.requests.some(r => r.url.startsWith('api/clients/'))).toBe(false)
    expect(wrapper!.text()).toContain(i18n.global.t('client.ipListHint', { limit: '7' }))
  })
})
