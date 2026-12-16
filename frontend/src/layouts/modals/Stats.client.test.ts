import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import Stats from './Stats.vue'
import { installTransport, ok, fail, type TestTransport, type TransportReply } from '@/clients/testTransport'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

const statsReply = (up: number, down: number) => ok({
  stats: { 0: [up, down] },
  startTime: 1700000000,
  bucketSpan: 60,
  numBuckets: 1,
})

let transport: TestTransport
let wrapper: ReturnType<typeof mount> | null = null

beforeEach(() => {
  vi.useRealTimers()
  localStorage.clear()
  i18n.global.locale.value = 'en'
  transport = installTransport((req) => {
    if (req.url === 'api/stats') return statsReply(111, 222)
    return ok({})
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

const mountStats = async (props: Record<string, unknown> = {}) => {
  const w = mount(Stats, {
    props: { visible: false, resource: 'client', tag: '42', displayName: 'Alice', ...props },
    global: { plugins: [antd, i18n], stubs: { teleport: true, LineChart: true, DatePick: true } },
    attachTo: document.body,
  })
  await w.setProps({ visible: true })
  await settle()
  return w
}

const pickScope = async (w: ReturnType<typeof mount>, value: 'id' | 'legacy') => {
  const input = w.find(`input[type="radio"][value="${value}"]`)
  expect(input.exists()).toBe(true)
  await input.setValue()
  await settle()
}

describe('Stats client history scope', () => {
  it('queries the new client ID scope by canonical ID and never auto-reads legacy name history', async () => {
    const calls: Record<string, unknown>[] = []
    transport.setHandler((req) => {
      if (req.url !== 'api/stats') return ok({})
      calls.push({ ...req.params })
      return statsReply(111, 222)
    })
    wrapper = await mountStats()
    expect(calls).toEqual([{ resource: 'client', tag: '42', limit: 1 }])
    expect(transport.requests.some(r => r.url === 'api/stats' && r.params.resource === 'user')).toBe(false)
    const text = wrapper.text()
    expect(text).toContain('Alice')
    expect(text).toContain('Client ID: 42')
    expect(text).toContain('By client ID')
    expect(text).toContain('Legacy by name')
    expect(text).toContain('Only history written by client ID')
    expect(text).toContain('111 B')
    expect(text).toContain('222 B')
    expect(text).toContain('333 B')
  })

  it('keeps same-name clients on separate IDs without slowly summing them', async () => {
    transport.setHandler((req) => {
      if (req.url !== 'api/stats') return ok({})
      return req.params.tag === '42' ? statsReply(111, 0) : statsReply(222, 0)
    })
    wrapper = await mountStats({ tag: '42', displayName: 'Alice' })
    expect(wrapper.text()).toContain('111 B')
    expect(wrapper.text()).not.toContain('222 B')
    wrapper.unmount()
    wrapper = await mountStats({ tag: '43', displayName: 'Alice' })
    expect(wrapper.text()).toContain('222 B')
    expect(wrapper.text()).not.toContain('111 B')
    expect(wrapper.text()).not.toContain('333 B')
    const calls = transport.find('GET', 'api/stats')
    expect(calls.map(r => r.params)).toEqual([
      { resource: 'client', tag: '42', limit: 1 },
      { resource: 'client', tag: '43', limit: 1 },
    ])
  })

  it('rename keeps ID history and only switches to by-name records on explicit selection', async () => {
    transport.setHandler((req) => {
      if (req.url !== 'api/stats') return ok({})
      return req.params.resource === 'client' ? statsReply(111, 0) : statsReply(222, 0)
    })
    wrapper = await mountStats()
    expect(transport.find('GET', 'api/stats')).toHaveLength(1)
    await wrapper.setProps({ displayName: 'AliceRenamed' })
    await settle()
    expect(wrapper.text()).toContain('AliceRenamed')
    expect(wrapper.text()).toContain('Client ID: 42')
    expect(transport.find('GET', 'api/stats')).toHaveLength(1)
    expect(transport.requests.some(r => r.url === 'api/stats' && r.params.resource === 'user')).toBe(false)

    await pickScope(wrapper, 'legacy')
    const calls = transport.find('GET', 'api/stats')
    expect(calls).toHaveLength(2)
    expect(calls[1].params).toEqual({ resource: 'user', tag: 'AliceRenamed', limit: 1 })
    expect(wrapper.text()).toContain('Legacy history saved by name')
    expect(wrapper.text()).toContain('AliceRenamed')
    expect(wrapper.text()).toContain('222 B')
    expect(wrapper.text()).not.toContain('111 B')
    expect(wrapper.text()).not.toContain('333 B')
  })

  it('keeps scopes independent and ignores delayed responses from the previous scope', async () => {
    const pending: Array<{ params: Record<string, unknown>; resolve: (r: TransportReply) => void }> = []
    transport.setHandler((req) => {
      if (req.url !== 'api/stats') return ok({})
      return new Promise<TransportReply>(resolve => {
        pending.push({ params: { ...req.params }, resolve })
      })
    })
    wrapper = await mountStats()
    await vi.waitFor(() => expect(pending).toHaveLength(1))
    expect(pending[0].params).toEqual({ resource: 'client', tag: '42', limit: 1 })

    await pickScope(wrapper, 'legacy')
    await vi.waitFor(() => expect(pending).toHaveLength(2))
    expect(pending[1].params).toEqual({ resource: 'user', tag: 'Alice', limit: 1 })
    pending[1].resolve(statsReply(222, 0))
    await settle()
    expect(wrapper.text()).toContain('222 B')

    // The old client-ID request arrives late and must not overwrite the legacy view.
    pending[0].resolve(statsReply(111, 0))
    await settle()
    expect(wrapper.text()).toContain('222 B')
    expect(wrapper.text()).not.toContain('111 B')

    await pickScope(wrapper, 'id')
    await vi.waitFor(() => expect(pending).toHaveLength(3))
    expect(pending[2].params).toEqual({ resource: 'client', tag: '42', limit: 1 })
    pending[2].resolve(statsReply(111, 0))
    await settle()
    expect(wrapper.text()).toContain('111 B')
    expect(wrapper.text()).not.toContain('222 B')
    expect(wrapper.text()).not.toContain('333 B')
  })

  it('manual refresh re-reads only the selected scope with the current window', async () => {
    const calls: Record<string, unknown>[] = []
    let n = 0
    transport.setHandler((req) => {
      if (req.url !== 'api/stats') return ok({})
      calls.push({ ...req.params })
      n++
      return statsReply(n === 1 ? 111 : n === 2 ? 222 : 333, 0)
    })
    wrapper = await mountStats()
    expect(wrapper.text()).toContain('111 B')
    await pickScope(wrapper, 'legacy')
    expect(calls).toHaveLength(2)
    expect(calls[1]).toEqual({ resource: 'user', tag: 'Alice', limit: 1 })
    expect(wrapper.text()).toContain('222 B')

    const refresh = wrapper.find('button[aria-label="Update"]')
    expect(refresh.exists()).toBe(true)
    await refresh.trigger('click')
    await settle()
    expect(calls).toHaveLength(3)
    expect(calls[2]).toEqual({ resource: 'user', tag: 'Alice', limit: 1 })
    expect(wrapper.text()).toContain('333 B')
    expect(wrapper.text()).not.toContain('111 B')
    expect(wrapper.text()).not.toContain('222 B')
  })

  it('auto refresh stays on the selected scope and stops when the modal closes', async () => {
    const calls: Record<string, unknown>[] = []
    transport.setHandler((req) => {
      if (req.url !== 'api/stats') return ok({})
      calls.push({ ...req.params })
      return statsReply(111, 0)
    })
    wrapper = await mountStats()
    expect(calls).toEqual([{ resource: 'client', tag: '42', limit: 1 }])
    vi.useFakeTimers()
    const vm = wrapper.vm as unknown as { autoRefresh: boolean }
    vm.autoRefresh = true
    await flushPromises()
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(calls).toHaveLength(2)
    expect(calls[1]).toEqual({ resource: 'client', tag: '42', limit: 1 })

    const legacy = wrapper.find('input[type="radio"][value="legacy"]')
    await legacy.setValue()
    await vi.advanceTimersByTimeAsync(0)
    await flushPromises()
    expect(calls[calls.length - 1]).toEqual({ resource: 'user', tag: 'Alice', limit: 1 })
    const beforeTick = calls.length
    await vi.advanceTimersByTimeAsync(10000)
    await flushPromises()
    expect(calls.length).toBe(beforeTick + 1)
    expect(calls[calls.length - 1]).toEqual({ resource: 'user', tag: 'Alice', limit: 1 })

    await wrapper.setProps({ visible: false })
    const closed = calls.length
    await vi.advanceTimersByTimeAsync(20000)
    await flushPromises()
    expect(calls).toHaveLength(closed)
    vi.useRealTimers()
  })

  it('failed or empty ID history never falls back to by-name records', async () => {
    transport.setHandler((req) => {
      if (req.url !== 'api/stats') return ok({})
      return fail('stats unavailable')
    })
    wrapper = await mountStats()
    expect(transport.find('GET', 'api/stats')).toHaveLength(1)
    expect(transport.find('GET', 'api/stats')[0].params).toEqual({ resource: 'client', tag: '42', limit: 1 })
    expect(transport.requests.some(r => r.url === 'api/stats' && r.params.resource === 'user')).toBe(false)
    expect(wrapper.text()).toContain('No data')
    wrapper.unmount()
    wrapper = null

    transport.setHandler((req) => {
      if (req.url !== 'api/stats') return ok({})
      return ok({ stats: {}, startTime: 1700000000, bucketSpan: 60, numBuckets: 1 })
    })
    wrapper = await mountStats({ tag: '43', displayName: 'Alice' })
    expect(transport.requests.filter(r => r.url === 'api/stats' && r.params.resource === 'user')).toHaveLength(0)
    expect(wrapper.text()).not.toContain('Alice (legacy)')
    expect(wrapper.text()).not.toContain('By client ID\nAlice')
  })

  it('missing or non-canonical client ID never pretends to be a stable identity', async () => {
    const calls: Record<string, unknown>[] = []
    transport.setHandler((req) => {
      if (req.url !== 'api/stats') return ok({})
      calls.push({ ...req.params })
      return statsReply(111, 0)
    })
    // Missing ID is passed as legacy user resource plus the display name.
    wrapper = await mountStats({ resource: 'user', tag: 'Alice', displayName: 'Alice' })
    expect(calls).toEqual([])
    expect(transport.find('GET', 'api/stats')).toHaveLength(0)
    expect(wrapper.text()).toContain('No stable client ID for this entry')
    expect(wrapper.find('input[type="radio"][value="id"]').exists()).toBe(false)
    await pickScope(wrapper, 'legacy')
    expect(calls).toEqual([{ resource: 'user', tag: 'Alice', limit: 1 }])
    expect(wrapper.text()).toContain('111 B')
    wrapper.unmount()
    wrapper = null

    transport.reset()
    transport.setHandler((req) => {
      if (req.url !== 'api/stats') return ok({})
      calls.push({ ...req.params })
      return statsReply(222, 0)
    })
    // Non-canonical tags must not be sent as resource=client.
    wrapper = await mountStats({ resource: 'client', tag: '042', displayName: 'Alice' })
    expect(transport.find('GET', 'api/stats')).toHaveLength(0)
    expect(wrapper.text()).toContain('No stable client ID for this entry')
    await pickScope(wrapper, 'legacy')
    expect(transport.find('GET', 'api/stats').map(r => r.params)).toEqual([
      { resource: 'user', tag: 'Alice', limit: 1 },
    ])
  })

  it('preserves non-client resources, existing time windows and legacy direct callers', async () => {
    const calls: Record<string, unknown>[] = []
    transport.setHandler((req) => {
      if (req.url !== 'api/stats') return ok({})
      calls.push({ ...req.params })
      return statsReply(111, 0)
    })
    wrapper = await mountStats({ resource: 'inbound', tag: 'in-1', displayName: '' })
    expect(calls).toEqual([{ resource: 'inbound', tag: 'in-1', limit: 1 }])
    expect(wrapper.text()).toContain('Inbound : in-1')
    expect(wrapper.text()).not.toContain('By client ID')
    expect(wrapper.text()).not.toContain('Legacy by name')
    expect(wrapper.text()).not.toContain('No stable client ID')

    const preset = wrapper.find('input[type="radio"][value="6"]')
    expect(preset.exists()).toBe(true)
    await preset.setValue()
    await settle()
    expect(calls[calls.length - 1]).toEqual({ resource: 'inbound', tag: 'in-1', limit: 6 })

    const vm = wrapper.vm as unknown as {
      limit: number
      rangeStart: number
      rangeEnd: number
      selectPreset: (v: number) => Promise<void>
    }
    vm.limit = 0
    vm.rangeStart = 1700000000
    vm.rangeEnd = 1700003600
    await vm.selectPreset(0)
    await settle()
    expect(calls[calls.length - 1]).toEqual({
      resource: 'inbound',
      tag: 'in-1',
      start: 1700000000,
      end: 1700003600,
    })
    wrapper.unmount()
    wrapper = null

    transport.setHandler((req) => {
      if (req.url !== 'api/stats') return ok({})
      calls.push({ ...req.params })
      return statsReply(111, 0)
    })
    wrapper = await mountStats({ resource: 'user', tag: 'old-name', displayName: '' })
    expect(calls[calls.length - 1]).toEqual({ resource: 'user', tag: 'old-name', limit: 1 })
    expect(wrapper.text()).not.toContain('By client ID')
  })
})
