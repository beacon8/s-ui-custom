import { expiryInfo } from '../utils/expiry'

export type CustomerExpiryKind = 'ok' | 'warn' | 'danger'

export interface CustomerExpiry {
  /** Colour bucket: plain text, reminder colour, or error colour. */
  kind: CustomerExpiryKind
  /** Compact status shown next to a client name: 剩 3 天 / 已到期 / 长期有效. */
  text: string
  /** Full timestamp on the page, used by the desktop table's date column. */
  full: string
}

function pad(value: number): string {
  return String(value).padStart(2, '0')
}

export function formatDate(seconds: number): string {
  if (!seconds || seconds <= 0) return '—'
  const d = new Date(seconds * 1000)
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}`
}

export function formatDateTime(seconds: number): string {
  if (!seconds || seconds <= 0) return '—'
  const d = new Date(seconds * 1000)
  return `${formatDate(seconds)} ${pad(d.getHours())}:${pad(d.getMinutes())}`
}

// Customer-facing expiry copy shares the admin rules in utils/expiry.ts:
// permanent, expired, under an hour, under a day, within seven days, later.
// Only the wording differs (剩 X 天 instead of 剩余 X 天).
export function customerExpiry(expiry: number, now: number = Date.now()): CustomerExpiry {
  const info = expiryInfo(expiry, now)
  const full = expiry > 0 ? formatDateTime(expiry) : '长期有效'
  switch (info.state) {
    case 'unlimited':
      return { kind: 'ok', text: '长期有效', full }
    case 'expired':
      return { kind: 'danger', text: '已到期', full }
    case 'lastHour':
      return { kind: 'warn', text: info.underHour ? '剩不足 1 小时' : '剩 1 小时', full }
    case 'lastDay':
      return { kind: 'warn', text: `剩 ${info.hours} 小时`, full }
    case 'withinWeek':
      return { kind: 'warn', text: `剩 ${info.days} 天`, full }
    default:
      return { kind: 'ok', text: `${formatDate(expiry)} 到期`, full }
  }
}

// The desktop column is titled 到期时间, so ordinary accounts keep the full
// timestamp while urgent states keep the shortened reminder.
export function desktopExpiryText(expiry: number, now: number = Date.now()): string {
  const status = customerExpiry(expiry, now)
  if (status.kind === 'ok' && expiry > 0) return status.full
  return status.text
}
