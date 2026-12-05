export const HOUR_MS = 3600_000
export const DAY_MS = 24 * HOUR_MS
export const WEEK_MS = 7 * DAY_MS

export type ExpiryState = 'unlimited' | 'expired' | 'lastHour' | 'lastDay' | 'withinWeek' | 'later'

export interface ExpiryInfo {
  state: ExpiryState
  color?: 'green' | 'red' | 'orange'
  /** Days left, rounded up. Present only inside the last seven days. */
  days?: number
  /** Hours left, rounded up. Present only inside the last 24 hours. */
  hours?: number
  /** Fewer than 60 minutes left. */
  underHour: boolean
}

// Status comes from the raw timestamp; days and hours are only rounded for
// display. Exactly 168 hours left still counts as "within a week", matching the
// list filter that uses expiresWithinWeek.
export function expiryInfo(expiry: number, now: number = Date.now()): ExpiryInfo {
  if (!expiry || expiry <= 0) {
    return { state: 'unlimited', color: 'green', underHour: false }
  }
  const left = expiry * 1000 - now
  if (left <= 0) {
    return { state: 'expired', color: 'red', underHour: false }
  }
  if (left <= HOUR_MS) {
    return { state: 'lastHour', color: 'orange', hours: 1, underHour: left < HOUR_MS }
  }
  if (left <= DAY_MS) {
    return { state: 'lastDay', color: 'orange', hours: Math.ceil(left / HOUR_MS), underHour: false }
  }
  if (left <= WEEK_MS) {
    return { state: 'withinWeek', color: 'orange', days: Math.ceil(left / DAY_MS), underHour: false }
  }
  return { state: 'later', underHour: false }
}

export function expiresWithinWeek(expiry: number, now: number = Date.now()): boolean {
  const state = expiryInfo(expiry, now).state
  return state === 'lastHour' || state === 'lastDay' || state === 'withinWeek'
}

// Nearest expiry first; permanent clients sort last because their timestamp is
// not a real deadline. Used only by the "7 days" filter view.
export function sortByExpiryAsc<T extends { expiry: number }>(list: T[]): T[] {
  return [...list].sort((a, b) => {
    const left = a.expiry > 0 ? a.expiry : Number.MAX_SAFE_INTEGER
    const right = b.expiry > 0 ? b.expiry : Number.MAX_SAFE_INTEGER
    return left - right
  })
}
