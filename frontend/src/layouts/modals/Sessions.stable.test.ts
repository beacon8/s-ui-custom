import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import Sessions from './Sessions.vue'
import { installTransport, ok, fail, type TestTransport, type TransportReply } from '@/clients/testTransport'
import { push } from 'notivue'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))
vi.mock('@/router', () => ({ default: { push: vi.fn() } }))

interface SessionFixture {
  id: string
  clientId: number
  inbound?: string
  user?: string
  outbound?: string
  network?: string
  source?: string
  client?: string
  destination: string
  domain?: string
  rule?: string
  createdAt: number
  up: number
  down: number
}

const session = (clientId: number, overrides: Partial<SessionFixture> = {}): SessionFixture => ({
  id: '9007199254740993123456789',
  clientId,
  inbound: 'in-1',
  user: `name-${clientId}`,
  outbound: 'out-1',
  network: 'tcp',
  source: '198.51.100.1:1234',
  client: '198.51.100.1:1234',
  destination: 'example.com:443',
  domain: 'example.com',
  createdAt: 1700000000,
  up: 1024,
  down: 2048,
  ...overrides,
})

const page = (clientId: number, items: SessionFixture[], extra: Record<string, unknown> = {}) => ({
  clientId,
  items,
  total: items.length,
  nextCursor: '',
  sampledAt: 1700000000123,
  ...extra,
})

interface Deferred {
  clientId: number
  params: Record<string, unknown>
  settled: boolean
  resolve: (reply: TransportReply) => void
}

const deferredHandler = () => {
  let active = 0
  let maxActive = 0
  const pending: Deferred[] = []
  transport.setHandler((req) => {
    if (req.url === 'api/logout') return ok(null)
    const match = /^api\/clients\/(\d+)\/sessions$/.exec(req.url)
    if (!match) return ok(null)
    const clientId = Number(match[1])
    active++
    maxActive = Math.max(maxActive, active)
    const params = { ...req.params }
    let settle: (reply: TransportReply) => void = () => {}
    const promise = new Promise<TransportReply>(resolve => { settle = resolve })
    const entry: Deferred = {
      clientId,
      params,
      settled: false,
      resolve: (reply) => {
        if (entry.settled) return
        entry.settled = true
        active--
        settle(reply)
      },
    }
    pending.push(entry)
    return promise
  })
  return { pending, getActive: () => active, getMaxActive: () => maxActive }
}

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
    return ok(page(101, []))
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

const mountSessions = async (props: Record<string, unknown> = {}) => {
  const w = mount(Sessions, {
    props: { visible: false, resource: 'user', tag: 'Alice', ...props },
    global: { plugins: [antd, i18n], stubs: { teleport: true } },
    attachTo: document.body,
  })
  await w.setProps({ visible: true })
  await flushPromises()
  return w
}

describe('Sessions stable client ID read-only pagination', () => {
  it('uses clients/:id/sessions only, keeps string IDs and one page at a time', async () => {
    const page1Item = session(101, { id: '9007199254740993123456789', source: '198.51.100.10:1000' })
    const page2Item = session(101, { id: '9007199254740993123456790', source: '198.51.100.11:2000' })
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/101/sessions') return ok(null)
      if (req.params.cursor === 'cursor-page-2') {
        return ok(page(101, [page2Item], { total: 2, nextCursor: '' }))
      }
      return ok(page(101, [page1Item], { total: 2, nextCursor: 'cursor-page-2' }))
    })
    wrapper = await mountSessions({ clientId: 101, tag: 'Alice' })
    const vm = wrapper.vm as unknown as { sessions: SessionFixture[]; stableState: string; headers: Array<Record<string, unknown>>; closeSessions?: () => Promise<void> }
    await vi.waitFor(() => expect(vm.sessions).toHaveLength(1))
    expect(wrapper!.text()).toContain('Alice')
    expect(wrapper!.text()).toContain('198.51.100.10:1000')
    expect(vm.sessions[0].id).toBe('9007199254740993123456789')
    expect(typeof vm.sessions[0].id).toBe('string')
    const calls = transport.find('GET', 'api/clients/101/sessions')
    expect(calls).toHaveLength(1)
    expect(calls[0].params).toEqual({ limit: 50 })
    expect('cursor' in calls[0].params).toBe(false)
    expect(transport.requests.some(r => r.url === 'api/sessions')).toBe(false)
    expect(transport.requests.some(r => r.method !== 'GET')).toBe(false)
    // Stable mode has no client-side global-looking sorter.
    const usageColumn = (vm.headers as Array<Record<string, unknown>>).find(col => col.key === 'up')
    expect(usageColumn?.sorter).toBeUndefined()

    const nextButton = wrapper.findAll('button').find(button => button.text().includes('Next page'))
    expect(nextButton).toBeTruthy()
    await nextButton!.trigger('click')
    await vi.waitFor(() => expect(vm.sessions[0]?.id).toBe('9007199254740993123456790'))
    const afterNext = transport.find('GET', 'api/clients/101/sessions')
    expect(afterNext).toHaveLength(2)
    expect(afterNext[1].params).toEqual({ limit: 50, cursor: 'cursor-page-2' })
    // Only the current page is kept (no previous-page cache).
    expect(vm.sessions).toHaveLength(1)
    expect(wrapper!.text()).toContain('198.51.100.11:2000')
    expect(wrapper.text()).not.toContain('198.51.100.10:1000')
    expect(wrapper!.text()).toContain('Total 2')

    const prevButton = wrapper.findAll('button').find(button => button.text().includes('Previous page'))
    expect(prevButton).toBeTruthy()
    await prevButton!.trigger('click')
    await vi.waitFor(() => expect(vm.sessions[0]?.id).toBe('9007199254740993123456789'))
    const afterPrev = transport.find('GET', 'api/clients/101/sessions')
    expect(afterPrev).toHaveLength(3)
    expect(afterPrev[2].params).toEqual({ limit: 50 })
    expect('cursor' in afterPrev[2].params).toBe(false)
    expect(transport.requests.some(r => r.url === 'api/sessions' || r.url === 'api/userIps' || r.url === 'api/closeSessions')).toBe(false)
  })

  it('reports cursor/error responses as unavailable, never fake empty/zero/raw, and recovers on first-page refresh', async () => {
    let failNext = true
    const sensitive = 'INVALID_CURSOR Bearer secret-token /api/clients/101/sessions'
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/101/sessions') return ok(null)
      if (req.params.cursor === 'cursor-page-2' && failNext) {
        return fail(sensitive, { code: sensitive, message: sensitive, raw: sensitive }, 409)
      }
      if (req.params.cursor === 'cursor-page-2') {
        return ok(page(101, [session(101, { id: '2', source: '198.51.100.22:2222' })], { total: 2, nextCursor: '' }))
      }
      return ok(page(101, [session(101, { id: '1', source: '198.51.100.11:1111' })], { total: 2, nextCursor: 'cursor-page-2' }))
    })
    wrapper = await mountSessions({ clientId: 101, tag: 'Alice' })
    const vm = wrapper.vm as unknown as { sessions: SessionFixture[]; stableState: string; headers: Array<Record<string, unknown>>; closeSessions?: () => Promise<void> }
    await vi.waitFor(() => expect(vm.sessions).toHaveLength(1))
    const nextButton = wrapper.findAll('button').find(button => button.text().includes('Next page'))
    await nextButton!.trigger('click')
    await vi.waitFor(() => expect(vm.stableState).toBe('unavailable'))
    expect(wrapper!.text()).toContain('Runtime unavailable')
    expect(vm.sessions).toEqual([])
    expect(wrapper!.text()).not.toContain('No live connection')
    expect(wrapper.text()).not.toContain('secret-token')
    expect(wrapper.text()).not.toContain('INVALID_CURSOR')
    expect(transport.find('GET', 'api/clients/101/sessions')).toHaveLength(2)
    // Failure is not retried automatically.
    await settle()
    expect(transport.find('GET', 'api/clients/101/sessions')).toHaveLength(2)

    // Refresh button retries only the first page (no cursor).
    failNext = false
    const refreshButton = wrapper.find(`button[aria-label="${i18n.global.t('actions.update')}"]`)
    expect(refreshButton.exists()).toBe(true)
    await refreshButton.trigger('click')
    await vi.waitFor(() => expect(vm.sessions[0]?.id).toBe('1'))
    expect(wrapper.text()).not.toContain('Runtime unavailable')
    const calls = transport.find('GET', 'api/clients/101/sessions')
    expect(calls).toHaveLength(3)
    expect(calls[2].params).toEqual({ limit: 50 })
    expect('cursor' in calls[2].params).toBe(false)
  })

  it.each([
    ['top-level clientId mismatch', { clientId: 999 }],
    ['item clientId mismatch', { items: [session(101, { clientId: 102 })] }],
    ['numeric session id', { items: [{ ...session(101), id: 12345 }] }],
    ['non-decimal session id', { items: [{ ...session(101), id: '12x' }] }],
    ['duplicate session id', { items: [session(101, { id: '7' }), session(101, { id: '7' })] }],
    ['invalid destination', { items: [{ ...session(101, { id: '8' }), destination: null }] }],
    ['negative total', { total: -1 }],
  ])('rejects invalid response: %s as unavailable without raw details', async (_name, overrides) => {
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/101/sessions') return ok(null)
      return ok({ ...page(101, [session(101)], { total: 1 }), ...overrides })
    })
    wrapper = await mountSessions({ clientId: 101, tag: 'Alice' })
    const vm = wrapper.vm as unknown as { sessions: SessionFixture[]; stableState: string; headers: Array<Record<string, unknown>>; closeSessions?: () => Promise<void> }
    await vi.waitFor(() => expect(vm.stableState).toBe('unavailable'))
    expect(wrapper!.text()).toContain('Runtime unavailable')
    expect(vm.sessions).toEqual([])
    expect(wrapper!.text()).not.toContain('No live connection')
    expect(wrapper!.text()).not.toContain('198.51.100.1')
  })

  it('keeps the existing 401 logout/auth path without showing raw auth details', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/logout') return ok(null)
      if (req.url === 'api/clients/101/sessions') {
        return fail('Invalid login Bearer secret-auth', { code: 'SECRET_AUTH', message: 'secret-auth' }, 401)
      }
      return ok(null)
    })
    wrapper = await mountSessions({ clientId: 101, tag: 'Alice' })
    const vm = wrapper.vm as unknown as { sessions: SessionFixture[]; stableState: string; headers: Array<Record<string, unknown>>; closeSessions?: () => Promise<void> }
    await vi.waitFor(() => expect(vm.stableState).toBe('unavailable'))
    expect(wrapper!.text()).toContain('Runtime unavailable')
    await vi.waitFor(() => expect(transport.requests.some(r => r.url === 'api/logout')).toBe(true), { timeout: 1000 })
    expect(vm.sessions).toEqual([])
    expect(wrapper.text()).not.toContain('secret-auth')
    expect(wrapper.text()).not.toContain('SECRET_AUTH')
    expect(JSON.stringify(vi.mocked(push.error).mock.calls)).not.toContain('secret-auth')
  })

  it('keeps the stable close button explicitly disabled and never calls closeSessions by name', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/101/sessions') return ok(page(101, [session(101)], { total: 1 }))
      return ok(null)
    })
    wrapper = await mountSessions({ clientId: 101, tag: 'Alice' })
    const vm = wrapper.vm as unknown as { sessions: SessionFixture[]; stableState: string; headers: Array<Record<string, unknown>>; closeSessions?: () => Promise<void> }
    await vi.waitFor(() => expect(vm.sessions).toHaveLength(1))
    const closeButton = wrapper.findAll('button').find(button => button.text().includes('Disconnect'))
    expect(closeButton).toBeTruthy()
    expect(closeButton!.attributes('disabled')).toBeDefined()
    expect(wrapper!.find(`[title="${i18n.global.t('client.runtimeUnavailable')}"]`).exists()).toBe(true)
    await closeButton!.trigger('click')
    if (typeof vm.closeSessions === 'function') await vm.closeSessions()
    await settle()
    expect(transport.find('POST', 'api/closeSessions')).toHaveLength(0)
    expect(transport.find('GET', 'api/sessions')).toHaveLength(0)
  })
})

describe('Sessions stable single in-flight, client switch, close/open and unmount', () => {
  it('keeps one real in-flight request on A->B switch and never applies A over B', async () => {
    const state = deferredHandler()
    wrapper = await mountSessions({ clientId: 101, tag: 'Alice' })
    const vm = wrapper.vm as unknown as { sessions: SessionFixture[]; stableState: string; headers: Array<Record<string, unknown>>; closeSessions?: () => Promise<void> }
    await vi.waitFor(() => expect(state.pending).toHaveLength(1))
    expect(state.pending[0].clientId).toBe(101)
    await wrapper.setProps({ clientId: 102, tag: 'Bob' })
    await settle()
    // B waits for A to settle: no concurrent request.
    expect(state.pending).toHaveLength(1)
    expect(state.getActive()).toBe(1)
    expect(wrapper!.text()).toContain('Bob')
    expect(vm.sessions).toEqual([])
    state.pending[0].resolve(ok(page(101, [session(101, { source: '198.51.100.101:1' })], { total: 1 })))
    await vi.waitFor(() => expect(state.pending).toHaveLength(2))
    expect(state.pending[1].clientId).toBe(102)
    expect(state.getMaxActive()).toBe(1)
    expect(vm.sessions).toEqual([])
    state.pending[1].resolve(ok(page(102, [session(102, { source: '198.51.100.102:2' })], { total: 1 })))
    await vi.waitFor(() => expect(vm.sessions).toHaveLength(1))
    expect(vm.sessions[0].clientId).toBe(102)
    expect(vm.sessions[0].source).toBe('198.51.100.102:2')
    expect(wrapper!.text()).toContain('198.51.100.102:2')
    expect(wrapper.text()).not.toContain('198.51.100.101:1')

    // Close/reopen with A again must start a fresh first-page request.
    await wrapper.setProps({ visible: false })
    await wrapper.setProps({ visible: true, clientId: 101, tag: 'Alice' })
    await vi.waitFor(() => expect(state.pending).toHaveLength(3))
    expect(state.pending[2].clientId).toBe(101)
    expect(state.pending[2].params).toEqual({ limit: 50 })
    state.pending[2].resolve(ok(page(101, [session(101, { id: '201', source: '198.51.100.201:3' })], { total: 1 })))
    await vi.waitFor(() => expect(vm.sessions[0]?.id).toBe('201'))
    expect(vm.sessions[0].source).toBe('198.51.100.201:3')
    expect(state.getMaxActive()).toBe(1)
  })

  it('a late old-client failure does not mark the new client unavailable; next refresh recovers', async () => {
    const state = deferredHandler()
    wrapper = await mountSessions({ clientId: 101, tag: 'Alice' })
    const vm = wrapper.vm as unknown as { sessions: SessionFixture[]; stableState: string; headers: Array<Record<string, unknown>>; closeSessions?: () => Promise<void> }
    await vi.waitFor(() => expect(state.pending).toHaveLength(1))
    await wrapper.setProps({ clientId: 102, tag: 'Bob' })
    state.pending[0].resolve(fail('old secret /api', { code: 'SECRET', message: 'secret' }, 503))
    await vi.waitFor(() => expect(state.pending).toHaveLength(2))
    expect(state.pending[1].clientId).toBe(102)
    expect(wrapper.text()).not.toContain('Runtime unavailable')
    state.pending[1].resolve(ok(page(102, [session(102, { source: '198.51.100.102:9' })], { total: 1 })))
    await vi.waitFor(() => expect(vm.sessions).toHaveLength(1))
    expect(vm.sessions[0].clientId).toBe(102)
    expect(wrapper.text()).not.toContain('Runtime unavailable')
    expect(wrapper.text()).not.toContain('secret')
    expect(state.getMaxActive()).toBe(1)
  })

  it('unmount while pending ignores the late reply and issues no further requests', async () => {
    const state = deferredHandler()
    wrapper = await mountSessions({ clientId: 101, tag: 'Alice' })
    await vi.waitFor(() => expect(state.pending).toHaveLength(1))
    const vm = wrapper.vm as unknown as { sessions: SessionFixture[]; stableState: string; headers: Array<Record<string, unknown>>; closeSessions?: () => Promise<void> }
    wrapper.unmount()
    wrapper = null
    state.pending[0].resolve(ok(page(101, [session(101, { source: '198.51.100.101:8' })], { total: 1 })))
    await settle()
    expect(vm.sessions).toEqual([])
    expect(state.pending).toHaveLength(1)
    expect(state.getActive()).toBe(0)
  })

  it('queues refresh while one request is pending and never overlaps', async () => {
    const state = deferredHandler()
    wrapper = await mountSessions({ clientId: 101, tag: 'Alice' })
    const vm = wrapper.vm as unknown as { sessions: SessionFixture[]; stableState: string; headers: Array<Record<string, unknown>>; closeSessions?: () => Promise<void> }
    await vi.waitFor(() => expect(state.pending).toHaveLength(1))
    const refreshButton = wrapper.find(`button[aria-label="${i18n.global.t('actions.update')}"]`)
    await refreshButton.trigger('click')
    await settle()
    expect(state.pending).toHaveLength(1)
    expect(state.getActive()).toBe(1)
    state.pending[0].resolve(ok(page(101, [session(101, { id: '203' })], { total: 1 })))
    await vi.waitFor(() => expect(state.pending).toHaveLength(2))
    expect(vm.sessions).toEqual([])
    expect(state.getMaxActive()).toBe(1)
    state.pending[1].resolve(ok(page(101, [session(101, { id: '202' })], { total: 1 })))
    await vi.waitFor(() => expect(vm.sessions[0]?.id).toBe('202'))
    expect(state.getMaxActive()).toBe(1)
  })
})

describe('Sessions stable auto refresh, deep page and hidden behavior', () => {
  const restoreVisibilityDescriptor = (descriptor: PropertyDescriptor | undefined): void => {
    if (descriptor) Object.defineProperty(document, 'visibilityState', descriptor)
    else Reflect.deleteProperty(document, 'visibilityState')
  }

  it('auto refresh only reloads first page, skips deep pages, stops hidden and never stacks', async () => {
    vi.useFakeTimers()
    let visibility: 'visible' | 'hidden' = 'visible'
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState')
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => visibility })
    localStorage.setItem('sessionsAutoRefresh', 'true')
    let active = 0
    let maxActive = 0
    const calls: Array<Record<string, unknown>> = []
    const deferred: Array<{ params: Record<string, unknown>; settled: boolean; resolve: (reply: TransportReply) => void }> = []
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/101/sessions') return ok(null)
      active++
      maxActive = Math.max(maxActive, active)
      const params = { ...req.params }
      calls.push(params)
      let settle: (reply: TransportReply) => void = () => {}
      const promise = new Promise<TransportReply>(resolve => { settle = resolve })
      const entry = {
        params,
        settled: false,
        resolve: (reply: TransportReply) => {
          if (entry.settled) return
          entry.settled = true
          active--
          settle(reply)
        },
      }
      deferred.push(entry)
      return promise
    })
    wrapper = await mountSessions({ clientId: 101, tag: 'Alice' })
    const vm = wrapper.vm as unknown as { sessions: SessionFixture[]; stableState: string; headers: Array<Record<string, unknown>>; closeSessions?: () => Promise<void> }
    try {
      await vi.waitFor(() => expect(deferred).toHaveLength(1))
      // While the first-page request is pending, ticks do not stack another request.
      await vi.advanceTimersByTimeAsync(5000)
      expect(deferred).toHaveLength(1)
      expect(maxActive).toBe(1)
      deferred[0].resolve(ok(page(101, [session(101, { id: '301' })], { total: 2, nextCursor: 'cursor-2' })))
      await vi.advanceTimersByTimeAsync(0)
      expect(vm.sessions[0]?.id).toBe('301')
      // Auto refresh on first page sends one fresh first-page request.
      await vi.advanceTimersByTimeAsync(5000)
      expect(deferred).toHaveLength(2)
      expect(deferred[1].params).toEqual({ limit: 50 })
      deferred[1].resolve(ok(page(101, [session(101, { id: '302' })], { total: 2, nextCursor: 'cursor-2' })))
      await vi.advanceTimersByTimeAsync(0)
      expect(vm.sessions[0]?.id).toBe('302')

      // Go to deep page; auto ticks must neither request with cursor nor jump back.
      const nextButton = wrapper.findAll('button').find(button => button.text().includes('Next page'))
      await nextButton!.trigger('click')
      await vi.advanceTimersByTimeAsync(0)
      expect(deferred).toHaveLength(3)
      expect(deferred[2].params).toEqual({ limit: 50, cursor: 'cursor-2' })
      deferred[2].resolve(ok(page(101, [session(101, { id: '303' })], { total: 2, nextCursor: '' })))
      await vi.advanceTimersByTimeAsync(0)
      expect(vm.sessions[0]?.id).toBe('303')
      await vi.advanceTimersByTimeAsync(15000)
      expect(deferred).toHaveLength(3)
      expect(vm.sessions[0]?.id).toBe('303')

      // Hidden stops auto refresh and does not turn a late reply into another request.
      visibility = 'hidden'
      document.dispatchEvent(new Event('visibilitychange'))
      await vi.advanceTimersByTimeAsync(15000)
      expect(deferred).toHaveLength(3)
      visibility = 'visible'
      document.dispatchEvent(new Event('visibilitychange'))
      await vi.advanceTimersByTimeAsync(5000)
      // Still on deep page after becoming visible; auto refresh must not jump back.
      expect(deferred).toHaveLength(3)
      expect(vm.sessions[0]?.id).toBe('303')
      expect(maxActive).toBe(1)
    } finally {
      wrapper?.unmount()
      wrapper = null
      for (const entry of deferred) {
        if (!entry.settled) entry.resolve(ok(page(101, [], { total: 0 })))
      }
      await vi.advanceTimersByTimeAsync(0)
      restoreVisibilityDescriptor(descriptor)
      vi.useRealTimers()
    }
  })

  it('does not auto-retry a failed stable request; manual first-page refresh recovers and resumes auto refresh', async () => {
    vi.useFakeTimers()
    localStorage.setItem('sessionsAutoRefresh', 'true')
    let failRequests = false
    const calls: Array<Record<string, unknown>> = []
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/101/sessions') return ok(null)
      calls.push({ ...req.params })
      if (failRequests) return fail('down secret', { code: 'DEPENDENCY_UNAVAILABLE' }, 503)
      return ok(page(101, [session(101, { id: '401' })], { total: 1 }))
    })
    wrapper = await mountSessions({ clientId: 101, tag: 'Alice' })
    const vm = wrapper.vm as unknown as { sessions: SessionFixture[]; stableState: string; headers: Array<Record<string, unknown>>; closeSessions?: () => Promise<void> }
    try {
      await vi.advanceTimersByTimeAsync(0)
      expect(vm.sessions[0]?.id).toBe('401')
      failRequests = true
      await vi.advanceTimersByTimeAsync(5000)
      expect(wrapper!.text()).toContain('Runtime unavailable')
      const afterFailure = calls.length
      expect(afterFailure).toBe(2)
      // No infinite background retry while unavailable.
      await vi.advanceTimersByTimeAsync(20000)
      expect(calls.length).toBe(afterFailure)
      failRequests = false
      const refreshButton = wrapper.find(`button[aria-label="${i18n.global.t('actions.update')}"]`)
      await refreshButton.trigger('click')
      await vi.advanceTimersByTimeAsync(0)
      expect(wrapper.text()).not.toContain('Runtime unavailable')
      expect(vm.sessions[0]?.id).toBe('401')
      const afterRecovery = calls.length
      await vi.advanceTimersByTimeAsync(5000)
      expect(calls.length).toBe(afterRecovery + 1)
    } finally {
      wrapper?.unmount()
      wrapper = null
      vi.useRealTimers()
    }
  })
})

describe('Sessions legacy entries remain unchanged', () => {
  it('keeps api/sessions + closeSessions for callers without clientId', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/sessions') {
        return ok([session(0, { id: 'legacy-1', inbound: 'in-1', user: 'legacy-user', source: '203.0.113.1:99' })])
      }
      if (req.url === 'api/closeSessions') return ok(null)
      return ok(null)
    })
    wrapper = mount(Sessions, {
      props: { visible: false, resource: 'inbound', tag: 'in-tag' },
      global: { plugins: [antd, i18n], stubs: { teleport: true } },
      attachTo: document.body,
    })
    await wrapper.setProps({ visible: true })
    await settle()
    const calls = transport.find('GET', 'api/sessions')
    expect(calls).toHaveLength(1)
    expect(calls[0].params).toEqual({ resource: 'inbound', tag: 'in-tag' })
    expect(transport.requests.some(r => r.url.startsWith('api/clients/'))).toBe(false)
    const closeButton = wrapper.findAll('button').find(button => button.text().includes('Disconnect'))
    // resource=inbound does not show legacy close; switch resource user legacy check separately below.
    expect(closeButton).toBeUndefined()

    // resource=user without clientId keeps the old closeSessions behavior.
    wrapper.unmount()
    wrapper = null
    transport.reset()
    transport.setHandler((req) => {
      if (req.url === 'api/sessions') return ok([session(0, { id: 'legacy-2', inbound: 'in-1', user: 'legacy-user' })])
      if (req.url === 'api/closeSessions') return ok(null)
      return ok(null)
    })
    wrapper = mount(Sessions, {
      props: { visible: false, resource: 'user', tag: 'legacy-user' },
      global: { plugins: [antd, i18n], stubs: { teleport: true } },
      attachTo: document.body,
    })
    await wrapper.setProps({ visible: true })
    await settle()
    const legacyClose = wrapper.findAll('button').find(button => button.text().includes('Disconnect'))
    expect(legacyClose).toBeTruthy()
    expect(legacyClose!.attributes('disabled')).toBeUndefined()
    await legacyClose!.trigger('click')
    await settle()
    const posts = transport.find('POST', 'api/closeSessions')
    expect(posts).toHaveLength(1)
    expect(posts[0].data).toBe('u=legacy-user')
    expect(transport.requests.some(r => r.url.startsWith('api/clients/'))).toBe(false)
  })
})


describe('Sessions stable rename/hidden/close cleanup', () => {
  const restoreVisibilityDescriptor = (descriptor: PropertyDescriptor | undefined): void => {
    if (descriptor) Object.defineProperty(document, 'visibilityState', descriptor)
    else Reflect.deleteProperty(document, 'visibilityState')
  }

  it('a client rename only updates the title and never refetches or uses the name as identity', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/clients/101/sessions') return ok(page(101, [session(101, { id: '501' })], { total: 1 }))
      return ok(null)
    })
    wrapper = await mountSessions({ clientId: 101, tag: 'Old Name' })
    const vm = wrapper.vm as unknown as { sessions: SessionFixture[] }
    await vi.waitFor(() => expect(vm.sessions).toHaveLength(1))
    expect(wrapper.text()).toContain('Old Name')
    await wrapper.setProps({ tag: 'New Name' })
    await settle()
    expect(wrapper.text()).toContain('New Name')
    expect(wrapper.text()).not.toContain('Old Name')
    expect(transport.find('GET', 'api/clients/101/sessions')).toHaveLength(1)
    expect(transport.find('GET', 'api/sessions')).toHaveLength(0)
  })

  it('hiding the document discards an in-flight reply without records/fake empty and allows manual recovery', async () => {
    let visibility: 'visible' | 'hidden' = 'visible'
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState')
    Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => visibility })
    let resolveFirst: ((reply: TransportReply) => void) | null = null
    let callCount = 0
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/101/sessions') return ok(null)
      callCount++
      if (callCount === 1) return new Promise(resolve => { resolveFirst = resolve })
      return ok(page(101, [session(101, { id: '602', source: '198.51.100.60:60' })], { total: 1 }))
    })
    wrapper = await mountSessions({ clientId: 101, tag: 'Alice' })
    const vm = wrapper.vm as unknown as { sessions: SessionFixture[]; stableState: string }
    try {
      await vi.waitFor(() => expect(resolveFirst).not.toBeNull())
      visibility = 'hidden'
      document.dispatchEvent(new Event('visibilitychange'))
      resolveFirst!(ok(page(101, [session(101, { id: '601', source: '198.51.100.61:61' })], { total: 1 })))
      await settle()
      expect(vm.sessions).toEqual([])
      expect(wrapper.text()).not.toContain('198.51.100.61:61')
      expect(wrapper.text()).not.toContain('No live connection')
      expect(wrapper.text()).toContain('Runtime unavailable')
      expect(callCount).toBe(1)

      visibility = 'visible'
      document.dispatchEvent(new Event('visibilitychange'))
      const refreshButton = wrapper.find(`button[aria-label="${i18n.global.t('actions.update')}"]`)
      await refreshButton.trigger('click')
      await vi.waitFor(() => expect(vm.sessions[0]?.id).toBe('602'))
      expect(callCount).toBe(2)
      expect(wrapper.text()).not.toContain('Runtime unavailable')
    } finally {
      restoreVisibilityDescriptor(descriptor)
    }
  })

  it('closing while a request is pending drops the late reply and reopening starts a fresh request', async () => {
    const state = deferredHandler()
    wrapper = await mountSessions({ clientId: 101, tag: 'Alice' })
    const vm = wrapper.vm as unknown as { sessions: SessionFixture[] }
    await vi.waitFor(() => expect(state.pending).toHaveLength(1))
    await wrapper.setProps({ visible: false })
    state.pending[0].resolve(ok(page(101, [session(101, { id: '701', source: '198.51.100.71:71' })], { total: 1 })))
    await settle()
    expect(vm.sessions).toEqual([])
    expect(wrapper.text()).not.toContain('198.51.100.71:71')
    await wrapper.setProps({ visible: true, clientId: 101, tag: 'Alice' })
    await vi.waitFor(() => expect(state.pending).toHaveLength(2))
    expect(state.pending[1].params).toEqual({ limit: 50 })
    state.pending[1].resolve(ok(page(101, [session(101, { id: '702', source: '198.51.100.72:72' })], { total: 1 })))
    await vi.waitFor(() => expect(vm.sessions[0]?.id).toBe('702'))
    expect(wrapper.text()).toContain('198.51.100.72:72')
    expect(wrapper.text()).not.toContain('198.51.100.71:71')
    expect(state.getMaxActive()).toBe(1)
  })

  it('closing or unmounting stops the existing auto refresh timer without further requests', async () => {
    vi.useFakeTimers()
    localStorage.setItem('sessionsAutoRefresh', 'true')
    let calls = 0
    transport.setHandler((req) => {
      if (req.url !== 'api/clients/101/sessions') return ok(null)
      calls++
      return ok(page(101, [session(101, { id: '801' })], { total: 1 }))
    })
    wrapper = await mountSessions({ clientId: 101, tag: 'Alice' })
    try {
      await vi.advanceTimersByTimeAsync(0)
      expect(calls).toBe(1)
      await wrapper.setProps({ visible: false })
      await vi.advanceTimersByTimeAsync(20000)
      expect(calls).toBe(1)
      await wrapper.setProps({ visible: true, clientId: 101, tag: 'Alice' })
      await vi.advanceTimersByTimeAsync(0)
      expect(calls).toBe(2)
      wrapper.unmount()
      wrapper = null
      await vi.advanceTimersByTimeAsync(20000)
      expect(calls).toBe(2)
    } finally {
      wrapper?.unmount()
      wrapper = null
      vi.useRealTimers()
    }
  })
})
