import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import HttpUtils from '@/plugins/httputil'
import LegacyStatsReconcilePanel from './LegacyStatsReconcilePanel.vue'

vi.mock('@/plugins/httputil', () => ({
  default: {
    get: vi.fn(),
    post: vi.fn(),
  },
}))

const getMock = vi.mocked(HttpUtils.get)
const postMock = vi.mocked(HttpUtils.post)

const pendingView = {
  targetHint: 'db-0123456789ab',
  pendingCount: 1,
  blocked: true,
  records: [
    {
      id: 'RECORDONE',
      capturedAt: '2026-12-17T04:00:00Z',
      reason: 'unconfirmed legacy traffic requires reconciliation',
      targetHint: 'db-0123456789ab',
      targetMatches: true,
      generation: 0,
      persisted: true,
      status: 'pending',
      enableTraffic: true,
      bucketSeconds: 60,
      usage: { up: 12, down: 34 },
      attributions: [
        { kind: 'user', clientId: 7, nameMasked: 'a***', up: 12, down: 34 },
      ],
      attributionCount: 1,
      truncated: false,
    },
  ],
}

const emptyView = { targetHint: 'db-0123456789ab', pendingCount: 0, blocked: false, records: [] }

beforeEach(() => {
  vi.clearAllMocks()
  i18n.global.locale.value = 'en'
  getMock.mockResolvedValue({ success: true, msg: '', obj: pendingView })
  postMock.mockResolvedValue({
    success: true,
    msg: '',
    obj: { record: { ...pendingView.records[0], status: 'acknowledged' }, alreadyAcknowledged: false, pendingCount: 0, blocked: false, originalEvidenceKept: true },
  })
})

async function mountPanel() {
  const wrapper = mount(LegacyStatsReconcilePanel, {
    global: { plugins: [antd, i18n] },
  })
  await flushPromises()
  return wrapper
}

describe('LegacyStatsReconcilePanel', () => {
  it('shows redacted records and requires selection plus explicit manual verification before confirm', async () => {
    const wrapper = await mountPanel()
    const text = wrapper.text()
    expect(getMock).toHaveBeenCalledWith('api/rejectedTraffic')
    expect(text).toContain('RECORDONE')
    expect(text).toContain('a***')
    expect(text).toContain('db-0123456789ab')
    expect(text).toContain('12 / 34')
    expect(text).toContain(i18n.global.t('ui.rejectedTraffic.recoveryBlocked'))

    // No confirm controls until a specific pending record is selected.
    expect(wrapper.find('.rejected-traffic-confirm-button').exists()).toBe(false)

    await wrapper.find('.rejected-traffic-select').setValue(true)
    await flushPromises()
    const confirmButton = wrapper.find('.rejected-traffic-confirm-button')
    expect(confirmButton.exists()).toBe(true)
    expect((confirmButton.element as HTMLButtonElement).disabled).toBe(true)

    await wrapper.find('.rejected-traffic-manual-confirm').setValue(true)
    await flushPromises()
    expect((confirmButton.element as HTMLButtonElement).disabled).toBe(false)
    expect(postMock).not.toHaveBeenCalled()

    getMock.mockResolvedValue({ success: true, msg: '', obj: emptyView })
    await confirmButton.trigger('click')
    await flushPromises()
    expect(postMock).toHaveBeenCalledWith('api/reconcileRejectedTraffic', {
      recordId: 'RECORDONE',
      confirmed: true,
      confirmation: 'manually-verified',
    })
    expect(wrapper.text()).toContain(i18n.global.t('ui.rejectedTraffic.confirmSuccess'))
    expect(wrapper.text()).toContain(i18n.global.t('ui.rejectedTraffic.recoveryClear'))
    expect(getMock).toHaveBeenCalledTimes(2)
  })

  it('keeps confirmed records visible but not selectable and shows load failures', async () => {
    getMock.mockResolvedValueOnce({
      success: true,
      msg: '',
      obj: {
        ...pendingView,
        pendingCount: 0,
        blocked: false,
        records: [{ ...pendingView.records[0], status: 'acknowledged' }],
      },
    })
    const wrapper = await mountPanel()
    const radio = wrapper.find('.rejected-traffic-select')
    expect((radio.element as HTMLInputElement).disabled).toBe(true)
    expect(wrapper.text()).toContain(i18n.global.t('ui.rejectedTraffic.statusAcknowledged'))
    expect(wrapper.find('.rejected-traffic-confirm-button').exists()).toBe(false)
  })
})
