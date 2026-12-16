import type { HttpClient } from '@/types/httpClient'
import type { Config, Ntp } from '@/types/config'

export const BASICS_KEYS = ['log', 'ntp', 'experimental', 'http_clients'] as const
export type BasicsKey = typeof BASICS_KEYS[number]

export interface BasicsDraft {
  log: Config['log']
  ntp: Ntp
  experimental: Config['experimental']
  http_clients: HttpClient[]
}

export type BasicsPresent = Record<BasicsKey, boolean>
export type BasicsPatch = Partial<Record<BasicsKey, unknown | null>>

const emptyPresent = (): BasicsPresent => ({
  log: false,
  ntp: false,
  experimental: false,
  http_clients: false,
})

export function isPlainObject(value: unknown): value is Record<string, any> {
  return value !== null && typeof value === 'object' && !Array.isArray(value)
}

export function cloneJson<T>(value: T): T {
  if (value === undefined) return value
  return JSON.parse(JSON.stringify(value)) as T
}

export function emptyBasicsDraft(): BasicsDraft {
  return {
    log: {},
    ntp: <Ntp>{},
    experimental: {},
    http_clients: [],
  }
}

export function basicsPresentOf(value: unknown): BasicsPresent {
  const present = emptyPresent()
  if (!isPlainObject(value)) return present
  for (const key of BASICS_KEYS) {
    present[key] = Object.prototype.hasOwnProperty.call(value, key)
  }
  return present
}

export function normalizeBasicsSection(value: unknown): { draft: BasicsDraft; present: BasicsPresent } {
  const source = isPlainObject(value) ? value : {}
  return {
    draft: {
      log: isPlainObject(source.log) ? cloneJson(source.log) : {},
      ntp: isPlainObject(source.ntp) ? cloneJson(source.ntp) as Ntp : <Ntp>{},
      experimental: isPlainObject(source.experimental) ? cloneJson(source.experimental) : {},
      http_clients: Array.isArray(source.http_clients) ? cloneJson(source.http_clients) as HttpClient[] : [],
    },
    present: basicsPresentOf(source),
  }
}

export function cloneBasicsDraft(draft: BasicsDraft): BasicsDraft {
  return {
    log: cloneJson(draft.log ?? {}),
    ntp: cloneJson(draft.ntp ?? <Ntp>{}),
    experimental: cloneJson(draft.experimental ?? {}),
    http_clients: cloneJson(Array.isArray(draft.http_clients) ? draft.http_clients : []),
  }
}

function normalizedComparable(value: unknown): unknown {
  if (value === undefined) return undefined
  if (Array.isArray(value)) return value.map(item => normalizedComparable(item))
  if (isPlainObject(value)) {
    const out: Record<string, unknown> = {}
    for (const key of Object.keys(value).sort()) {
      const item = normalizedComparable(value[key])
      if (item !== undefined) out[key] = item
    }
    return out
  }
  return value
}

export function basicsJsonEqual(left: unknown, right: unknown): boolean {
  return JSON.stringify(normalizedComparable(left)) === JSON.stringify(normalizedComparable(right))
}

// Build the minimal ownership-scoped patch for a basics save:
// - omitted (unchanged) top-level keys are not sent;
// - explicit draft deletion sends null only for a key that existed on the server;
// - an edited owned key is sent whole so nested deletions are represented by absence.
export function buildBasicsPatch(baseline: BasicsDraft, draft: BasicsDraft, present: BasicsPresent): BasicsPatch {
  const patch: BasicsPatch = {}
  for (const key of BASICS_KEYS) {
    const next = (draft as unknown as Record<string, unknown>)[key]
    if (next === undefined) {
      if (present[key]) patch[key] = null
      continue
    }
    const prev = (baseline as unknown as Record<string, unknown>)[key]
    if (basicsJsonEqual(prev, next)) continue
    patch[key] = cloneJson(next)
  }
  return patch
}

export function hasBasicsChanges(baseline: BasicsDraft, draft: BasicsDraft, present: BasicsPresent): boolean {
  return Object.keys(buildBasicsPatch(baseline, draft, present)).length > 0
}
