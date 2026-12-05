import { describe, expect, it } from 'vitest'
import { DAY_MS, HOUR_MS, WEEK_MS } from '../utils/expiry'
import { customerExpiry, desktopExpiryText, formatDate, formatDateTime } from './format'

describe('customer expiry copy', () => {
  const now = 1_800_000_000_000
  const at = (msLeft: number) => (now + msLeft) / 1000

  it('shows permanent clients as 长期有效', () => {
    expect(customerExpiry(0, now)).toMatchObject({ kind: 'ok', text: '长期有效' })
    expect(customerExpiry(-10, now)).toMatchObject({ kind: 'ok', text: '长期有效' })
    expect(desktopExpiryText(0, now)).toBe('长期有效')
  })

  it('marks the expiry moment and later as 已到期 with the error colour', () => {
    expect(customerExpiry(at(0), now)).toMatchObject({ kind: 'danger', text: '已到期' })
    expect(customerExpiry(at(-DAY_MS), now)).toMatchObject({ kind: 'danger', text: '已到期' })
  })

  it('counts down hours inside the last day', () => {
    expect(customerExpiry(at(59 * 60_000), now)).toMatchObject({ kind: 'warn', text: '剩不足 1 小时' })
    expect(customerExpiry(at(HOUR_MS), now)).toMatchObject({ kind: 'warn', text: '剩 1 小时' })
    expect(customerExpiry(at(HOUR_MS + 1), now)).toMatchObject({ kind: 'warn', text: '剩 2 小时' })
    expect(customerExpiry(at(DAY_MS), now)).toMatchObject({ kind: 'warn', text: '剩 24 小时' })
  })

  it('counts down days up to exactly seven days', () => {
    expect(customerExpiry(at(3 * DAY_MS), now)).toMatchObject({ kind: 'warn', text: '剩 3 天' })
    expect(customerExpiry(at(WEEK_MS), now)).toMatchObject({ kind: 'warn', text: '剩 7 天' })
  })

  it('keeps ordinary accounts plain with their expiry date', () => {
    const expiry = at(WEEK_MS + 1)
    const status = customerExpiry(expiry, now)
    expect(status.kind).toBe('ok')
    expect(status.text).toBe(`${formatDate(expiry)} 到期`)
    expect(desktopExpiryText(expiry, now)).toBe(formatDateTime(expiry))
  })

  it('formats dates without relying on the locale', () => {
    expect(formatDate(0)).toBe('—')
    expect(formatDateTime(0)).toBe('—')
    const seconds = Math.floor(now / 1000)
    expect(formatDate(seconds)).toMatch(/^\d{4}-\d{2}-\d{2}$/)
    expect(formatDateTime(seconds)).toMatch(/^\d{4}-\d{2}-\d{2} \d{2}:\d{2}$/)
  })
})
