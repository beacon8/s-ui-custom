import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import Main from './Main.vue'
import { installTransport, ok, type TestTransport, type TransportReply } from '@/clients/testTransport'
import Data from '@/store/modules/data'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

const summary = (count = 100000, itemCount = Math.min(20, count)) => ({
  user: {
    count,
    items: Array.from({ length: itemCount }, (_, i) => `user-${i + 1}`),
  },
  inbound: { count: 2, items: ['in-1', 'in-2'] },
  outbound: { count: 0, items: [] },
})

const statusResponse = (maintenance = false) => ({
  sbd: {
    running: !maintenance,
    maintenance,
    stats: { Alloc: 1024, NumGoroutine: 7, Uptime: 90 },
  },
  sys: { appVersion: '1.9.0' },
})

let transport: TestTransport
let wrapper: ReturnType<typeof mount> | null = null

const settle = async () => {
  await flushPromises()
  await vi.advanceTimersByTimeAsync(0)
  await flushPromises()
}

beforeEach(() => {
  vi.useFakeTimers()
  setActivePinia(createPinia())
  localStorage.clear()
  localStorage.setItem('locale', 'en')
  localStorage.setItem('reloadItems', 'i-sbd')
  transport = installTransport((req) => {
    if (req.url === 'api/status') return ok(statusResponse())
    if (req.url === 'api/onlineSummary') return ok(summary())
    return ok({})
  })
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  vi.useRealTimers()
  transport.restore()
})

const mountMain = async () => {
  const w = mount(Main, {
    global: {
      plugins: [antd, i18n],
      stubs: {
        Gauge: true,
        History: true,
        LogVue: true,
        Backup: true,
        UsageStats: true,
      },
    },
  })
  await settle()
  return w
}

describe('Main.vue bounded homepage online summary', () => {
  it('shows accurate totals with at most 20 labels, preview-only tooltip on overflow, and no full load/onlines', async () => {
    Data().onlines = { user: ['legacy-user'], inbound: ['legacy-in'], outbound: ['legacy-out'] }
    transport.setHandler((req) => {
      if (req.url === 'api/status') return ok(statusResponse())
      if (req.url === 'api/onlineSummary') return ok(summary(100000, 25))
      return ok({})
    })
    wrapper = await mountMain()
    expect(transport.find('GET', 'api/onlineSummary')).toHaveLength(1)
    expect(transport.find('GET', 'api/status')).toHaveLength(1)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
    expect(Data().onlineSummaryStatus).toBe('ready')
    expect(Data().onlineSummary?.user.count).toBe(100000)
    expect(Data().onlineSummary?.user.items).toHaveLength(20)
    // Legacy store arrays stay intact for legacy pages; Main does not render them.
    expect(Data().onlines.user).toEqual(['legacy-user'])
    expect(wrapper.text()).not.toContain('legacy-user')

    const tags = wrapper.findAll('.ant-tag')
    const userTag = tags.find(tag => tag.text() === '100000')
    const inboundTag = tags.find(tag => tag.text() === '2')
    const outboundTag = tags.find(tag => tag.text() === '0')
    expect(userTag).toBeTruthy()
    expect(inboundTag).toBeTruthy()
    expect(outboundTag).toBeTruthy()

    const userTitle = userTag!.attributes('title') ?? ''
    expect(userTitle).toContain('user-1')
    expect(userTitle).toContain('user-20')
    expect(userTitle).not.toContain('user-21')
    expect(userTitle).toContain('Preview only')
    expect(userTitle).toContain(i18n.global.t('main.onlinePreviewOnly', { shown: 20, count: 100000 }))

    const inboundTitle = inboundTag!.attributes('title') ?? ''
    expect(inboundTitle).toContain('in-1')
    expect(inboundTitle).toContain('in-2')
    expect(inboundTitle).not.toContain('Preview only')

    const outboundTitle = outboundTag!.attributes('title') ?? ''
    expect(outboundTitle).toContain(i18n.global.t('pages.outbounds'))
    expect(outboundTitle).not.toContain('Preview only')

    await vi.advanceTimersByTimeAsync(10000)
    await settle()
    expect(transport.find('GET', 'api/onlineSummary')).toHaveLength(2)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
  })

  it('shows unavailable on failure/timeout instead of 0, never falls back to full data, and recovers on the next poll', async () => {
    let failSummary = true
    transport.setHandler((req) => {
      if (req.url === 'api/status') return ok(statusResponse())
      if (req.url === 'api/onlineSummary') {
        return failSummary
          ? { networkError: true, data: null, message: 'timeout secret' } as TransportReply
          : ok(summary(3))
      }
      return ok({})
    })
    wrapper = await mountMain()
    expect(Data().onlineSummary).toBeNull()
    expect(Data().onlineSummaryStatus).toBe('unavailable')
    const unavailableTag = wrapper.findAll('.ant-tag').find(tag => tag.text() === i18n.global.t('main.onlineUnavailable'))
    expect(unavailableTag).toBeTruthy()
    expect(wrapper.findAll('.ant-tag').some(tag => tag.text() === '0')).toBe(false)
    expect(wrapper.text()).not.toContain('timeout secret')
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)

    failSummary = false
    await vi.advanceTimersByTimeAsync(10000)
    await settle()
    expect(transport.find('GET', 'api/onlineSummary')).toHaveLength(2)
    expect(Data().onlineSummaryStatus).toBe('ready')
    expect(Data().onlineSummary?.user.count).toBe(3)
    expect(wrapper.findAll('.ant-tag').some(tag => tag.text() === '3')).toBe(true)
    expect(wrapper.text()).not.toContain(i18n.global.t('main.onlineUnavailable'))
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
  })

  it('keeps the latest successful summary when an older slow reply arrives late', async () => {
    const pending: Array<(reply: TransportReply) => void> = []
    let calls = 0
    transport.setHandler((req) => {
      if (req.url === 'api/status') return ok(statusResponse())
      if (req.url === 'api/onlineSummary') {
        calls++
        if (calls === 1) return new Promise<TransportReply>(resolve => { pending.push(resolve) })
        return ok(summary(7))
      }
      return ok({})
    })
    wrapper = await mountMain()
    expect(calls).toBe(1)
    await vi.advanceTimersByTimeAsync(10000)
    await settle()
    expect(calls).toBe(2)
    expect(Data().onlineSummary?.user.count).toBe(7)
    pending[0](ok(summary(999)))
    await settle()
    expect(Data().onlineSummary?.user.count).toBe(7)
    expect(wrapper.findAll('.ant-tag').some(tag => tag.text() === '999')).toBe(false)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
  })

  it('stops polling while hidden/unmounted, ignores hidden late replies, and resumes once on visible', async () => {
    const descriptor = Object.getOwnPropertyDescriptor(document, 'visibilityState')
    const setVisibility = (value: 'visible' | 'hidden') => {
      Object.defineProperty(document, 'visibilityState', { configurable: true, get: () => value })
      document.dispatchEvent(new Event('visibilitychange'))
    }
    const pending: Array<(reply: TransportReply) => void> = []
    let calls = 0
    transport.setHandler((req) => {
      if (req.url === 'api/status') return ok(statusResponse())
      if (req.url === 'api/onlineSummary') {
        calls++
        if (calls === 1) return new Promise<TransportReply>(resolve => { pending.push(resolve) })
        return ok(summary(5))
      }
      return ok({})
    })
    try {
      wrapper = await mountMain()
      expect(calls).toBe(1)
      setVisibility('hidden')
      await settle()
      pending[0](ok(summary(999)))
      await settle()
      expect(Data().onlineSummary).toBeNull()
      const statusBefore = transport.find('GET', 'api/status').length
      await vi.advanceTimersByTimeAsync(30000)
      await settle()
      expect(calls).toBe(1)
      expect(transport.find('GET', 'api/status')).toHaveLength(statusBefore)

      setVisibility('visible')
      await settle()
      expect(calls).toBe(2)
      expect(Data().onlineSummary?.user.count).toBe(5)
      await vi.advanceTimersByTimeAsync(10000)
      await settle()
      expect(calls).toBe(3)
      expect(transport.find('GET', 'api/load')).toHaveLength(0)
      expect(transport.find('GET', 'api/onlines')).toHaveLength(0)

      wrapper.unmount()
      wrapper = null
      await vi.advanceTimersByTimeAsync(30000)
      await settle()
      expect(calls).toBe(3)
    } finally {
      wrapper?.unmount()
      wrapper = null
      if (descriptor) Object.defineProperty(document, 'visibilityState', descriptor)
      else Reflect.deleteProperty(document, 'visibilityState')
    }
  })

  it('preserves status polling and maintenance tile rendering without full data requests', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/status') return ok(statusResponse(true))
      if (req.url === 'api/onlineSummary') return ok(summary(1))
      return ok({})
    })
    wrapper = await mountMain()
    expect(transport.find('GET', 'api/status')).toHaveLength(1)
    expect(transport.find('GET', 'api/status')[0].params).toEqual({ r: 'sbd' })
    expect(wrapper.text()).toContain(i18n.global.t('setting.maintenance'))
    expect(wrapper.text()).toContain(i18n.global.t('main.info.sbd'))
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
    await vi.advanceTimersByTimeAsync(2000)
    await settle()
    expect(transport.find('GET', 'api/status').length).toBeGreaterThanOrEqual(2)
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
  })
})
