import { describe, expect, it } from 'vitest'
import { DAY_MS, HOUR_MS, WEEK_MS, expiresWithinWeek, expiryInfo, sortByExpiryAsc } from './expiry'

describe('expiry info', () => {
  const now = 1_800_000_000_000
  const at = (msLeft: number) => (now + msLeft) / 1000

  it('treats 0 and negative expiry as unlimited, green', () => {
    expect(expiryInfo(0, now)).toMatchObject({ state: 'unlimited', color: 'green' })
    expect(expiryInfo(-5, now)).toMatchObject({ state: 'unlimited', color: 'green' })
  })

  it('marks the exact expiry moment as expired', () => {
    expect(expiryInfo(at(0), now)).toMatchObject({ state: 'expired', color: 'red' })
    expect(expiryInfo(at(-1), now)).toMatchObject({ state: 'expired', color: 'red' })
  })

  it('uses hours inside the last day and rounds up', () => {
    expect(expiryInfo(at(HOUR_MS + 1), now)).toMatchObject({ state: 'lastDay', color: 'orange', hours: 2 })
    expect(expiryInfo(at(HOUR_MS), now)).toMatchObject({ state: 'lastHour', hours: 1, underHour: false })
    expect(expiryInfo(at(DAY_MS), now)).toMatchObject({ state: 'lastDay', hours: 24 })
  })

  it('shows under one hour below 60 minutes', () => {
    expect(expiryInfo(at(59 * 60_000), now)).toMatchObject({ state: 'lastHour', underHour: true })
    expect(expiryInfo(at(1), now)).toMatchObject({ state: 'lastHour', underHour: true })
  })

  it('uses days from 24 hours up to exactly seven days', () => {
    expect(expiryInfo(at(DAY_MS + 1), now)).toMatchObject({ state: 'withinWeek', days: 2 })
    expect(expiryInfo(at(WEEK_MS - 1), now)).toMatchObject({ state: 'withinWeek', days: 7 })
    expect(expiryInfo(at(WEEK_MS), now)).toMatchObject({ state: 'withinWeek', days: 7, color: 'orange' })
    expect(expiryInfo(at(WEEK_MS + 1), now).state).toBe('later')
    expect(expiryInfo(at(WEEK_MS + 1), now).color).toBeUndefined()
  })

  it('shares the seven-day boundary with the filter', () => {
    expect(expiresWithinWeek(at(WEEK_MS), now)).toBe(true)
    expect(expiresWithinWeek(at(5 * DAY_MS), now)).toBe(true)
    expect(expiresWithinWeek(at(WEEK_MS + 1), now)).toBe(false)
    expect(expiresWithinWeek(at(0), now)).toBe(false)
    expect(expiresWithinWeek(0, now)).toBe(false)
  })

  it('stays neutral beyond the last week', () => {
    expect(expiryInfo(at(30 * DAY_MS), now).color).toBeUndefined()
  })
})

describe('expiry sorting', () => {
  it('puts the nearest deadline first and permanent clients last', () => {
    const rows = [{ expiry: 0 }, { expiry: 300 }, { expiry: 100 }, { expiry: 200 }]
    expect(sortByExpiryAsc(rows).map(r => r.expiry)).toEqual([100, 200, 300, 0])
  })
})
