import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import { installTransport, ok, type TestTransport, type TransportReply } from '@/clients/testTransport'
import Sessions from './Sessions.vue'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))
vi.mock('@/router', () => ({ default: { push: vi.fn() } }))

const legacyRow = (tag: string) => ({ id: '1', destination: `${tag}.invalid:443`, createdAt: 1700000000, up: 1, down: 2 })
const sessions = (tag: string) => ok([legacyRow(tag)])
let transport: TestTransport
let wrapper: ReturnType<typeof mount<typeof Sessions>> | undefined
let visibility: 'visible' | 'hidden'
let visibilityDescriptor: PropertyDescriptor | undefined

function setVisibility(value: 'visible' | 'hidden') {
  visibility = value
  document.dispatchEvent(new Event('visibilitychange'))
}

beforeEach(() => {
  vi.useFakeTimers()
  localStorage.clear()
  setActivePinia(createPinia())
  i18n.global.locale.value = 'en'
  visibility = 'visible'
  visibilityDescriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState')
  Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => visibility })
  transport = installTransport(req => {
    throw new Error(`unexpected request ${req.method} ${req.url}`)
  })
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = undefined
  document.body.innerHTML = ''
  transport.restore()
  if (visibilityDescriptor) Object.defineProperty(document, 'visibilityState', visibilityDescriptor)
  else Reflect.deleteProperty(document, 'visibilityState')
  vi.useRealTimers()
})

function deferReads() {
  const reads: Array<{ params: Record<string, unknown>; resolve: (reply: TransportReply) => void }> = []
  transport.setHandler(req => {
    expect(req.method).toBe('GET')
    expect(req.url).toBe('api/sessions')
    return new Promise(resolve => reads.push({ params: req.params, resolve }))
  })
  return reads
}

async function openLegacy(auto = false, props: Partial<InstanceType<typeof Sessions>['$props']> = {}) {
  if (auto) localStorage.setItem('sessionsAutoRefresh', 'true')
  wrapper = mount(Sessions, {
    props: { visible: false, resource: 'inbound', tag: 'old', ...props },
    global: { plugins: [antd, i18n], stubs: { teleport: true, AppIcon: true } },
    attachTo: document.body,
  })
  await wrapper.setProps({ visible: true })
  await flushPromises()
  return wrapper
}

function manual(view: Awaited<ReturnType<typeof openLegacy>>) {
  void (view.vm as unknown as { loadData: () => Promise<void> }).loadData()
}

describe('legacy session request ownership', () => {
  it('drops old rows and coalesces tag and resource changes into the latest request', async () => {
    const reads = deferReads()
    const view = await openLegacy()
    expect(reads.map(read => read.params)).toEqual([{ resource: 'inbound', tag: 'old' }])
    await view.setProps({ tag: 'new' })
    await view.setProps({ resource: 'endpoint' })
    manual(view)
    await flushPromises()
    expect(reads).toHaveLength(1)
    reads[0].resolve(sessions('old'))
    await flushPromises()
    expect(view.text()).not.toContain('old.invalid')
    expect(reads.map(read => read.params)).toEqual([
      { resource: 'inbound', tag: 'old' }, { resource: 'endpoint', tag: 'new' },
    ])
    reads[1].resolve(sessions('current'))
    await flushPromises()
    expect(view.text()).toContain('current.invalid')
    await view.setProps({ resource: 'outbound' })
    await flushPromises()
    expect(view.text()).not.toContain('current.invalid')
    expect(reads[2].params).toEqual({ resource: 'outbound', tag: 'new' })
    reads[2].resolve(sessions('outbound'))
    await flushPromises()
    expect(view.text()).toContain('outbound.invalid')
  })

  it('invalidates a closed visit even when the same resource and tag immediately reopen', async () => {
    const reads = deferReads()
    const view = await openLegacy()
    await view.setProps({ visible: false })
    await view.setProps({ visible: true })
    await flushPromises()
    expect(reads).toHaveLength(1)
    reads[0].resolve(sessions('closed-visit'))
    await flushPromises()
    expect(reads.map(read => read.params)).toEqual([
      { resource: 'inbound', tag: 'old' }, { resource: 'inbound', tag: 'old' },
    ])
    expect(view.text()).not.toContain('closed-visit.invalid')
    reads[1].resolve(sessions('reopened'))
    await flushPromises()
    expect(view.text()).toContain('reopened.invalid')
  })

  it('discards a hidden response, stops ticks and resumes once without overlapping requests', async () => {
    const reads = deferReads()
    const view = await openLegacy(true)
    reads[0].resolve(sessions('first'))
    await flushPromises()
    await vi.advanceTimersByTimeAsync(5000)
    expect(reads).toHaveLength(2)
    setVisibility('hidden')
    await vi.advanceTimersByTimeAsync(15_000)
    expect(reads).toHaveLength(2)
    reads[1].resolve(sessions('hidden'))
    await flushPromises()
    expect(view.text()).not.toContain('hidden.invalid')
    setVisibility('visible')
    setVisibility('visible')
    await flushPromises()
    expect(reads).toHaveLength(3)
    expect(reads[2].params).toEqual({ resource: 'inbound', tag: 'old' })
    manual(view)
    await vi.advanceTimersByTimeAsync(10_000)
    expect(reads).toHaveLength(3)
    reads[2].resolve(sessions('resumed'))
    await flushPromises()
    expect(view.text()).toContain('resumed.invalid')
    await vi.advanceTimersByTimeAsync(5000)
    expect(reads).toHaveLength(4)
    reads[3].resolve(sessions('tick'))
    await flushPromises()
    expect(localStorage.getItem('sessionsAutoRefresh')).toBe('true')
  })

  it('keeps the latest legacy list when a previous user disconnect finishes late', async () => {
    let finishClose: ((result: TransportReply) => void) | undefined
    transport.setHandler(req => {
      if (req.url === 'api/closeSessions') return new Promise(resolve => { finishClose = resolve })
      expect(req.url).toBe('api/sessions')
      return sessions(String(req.params.tag))
    })
    const view = await openLegacy(false, { resource: 'user' })
    const close = view.findAll('button').find(button => button.text().includes('Disconnect'))!
    await close.trigger('click')
    await flushPromises()
    await view.setProps({ tag: 'current-user' })
    await flushPromises()
    expect(view.text()).toContain('current-user.invalid')
    expect(transport.find('POST', 'api/closeSessions').map(req => req.data)).toEqual(['u=old'])
    finishClose?.(ok(null))
    await flushPromises()
    expect(view.text()).toContain('current-user.invalid')
    expect(transport.requests.every(req => req.url === 'api/sessions' || req.url === 'api/closeSessions')).toBe(true)
  })

  it('when auto refresh is off, resumes only a load deferred by opening or switching while hidden', async () => {
    const reads = deferReads()
    setVisibility('hidden')
    const view = await openLegacy()
    expect(reads).toHaveLength(0)
    await view.setProps({ tag: 'visible-next' })
    manual(view)
    await flushPromises()
    expect(reads).toHaveLength(0)
    setVisibility('visible')
    await flushPromises()
    expect(reads.map(read => read.params)).toEqual([{ resource: 'inbound', tag: 'visible-next' }])
    reads[0].resolve(sessions('visible-next'))
    await flushPromises()
    expect(view.text()).toContain('visible-next.invalid')
    setVisibility('hidden')
    setVisibility('visible')
    await vi.advanceTimersByTimeAsync(15_000)
    expect(reads).toHaveLength(1)
    expect(localStorage.getItem('sessionsAutoRefresh')).toBeNull()
  })
})
