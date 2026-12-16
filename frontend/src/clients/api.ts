import HttpUtils, { logout, type Msg } from '@/plugins/httputil'
import api from '@/plugins/api'
import axios from 'axios'
import { push } from 'notivue'
import { i18n } from '@/locales'
import type {
  Client,
  ClientBatchRequest,
  ClientBatchResult,
  ClientBootstrap,
  ClientExportResponse,
  ClientFilter,
  ClientIPPage,
  ClientIPsErrorCode,
  ClientIPsOutcome,
  ClientIPsQuery,
  ClientOption,
  ClientOptionsResponse,
  ClientPageResponse,
  ClientRuntimeResponse,
  ClientSelection,
  ClientSessionCloseCode,
  ClientSessionCloseOutcome,
  ClientSessionCloseResult,
  ClientSessionsPage,
  ClientSessionsQuery,
  ClientSortKey,
  ClientSortOrder,
  ClientTarget,
  ClientWriteResult,
} from '@/types/clients'

export const CLIENT_PAGE_LIMITS = [10, 25, 50, 100] as const
export const DEFAULT_CLIENT_PAGE_LIMIT = 50
const JSON_HEADERS = { 'Content-Type': 'application/json' }
const CLIENT_SESSION_REF_PATTERN = /^[A-Za-z0-9_-]{1,512}$/

export function isClientSessionRef(value: unknown): value is string {
  return typeof value === 'string' && CLIENT_SESSION_REF_PATTERN.test(value)
}

export function isCanonicalSessionId(value: unknown): value is string {
  return typeof value === 'string' && /^[1-9][0-9]*$/.test(value)
}

export const RUNTIME_CLIENT_SORT_KEYS = ['online', 'connections', 'ips', 'speed'] as const
const RUNTIME_SNAPSHOT_PATTERN = /^[A-Za-z0-9._~-]+$/

export function isRuntimeClientQuery(state?: string | null, sort?: string | null): boolean {
  return state === 'online' || (RUNTIME_CLIENT_SORT_KEYS as readonly string[]).includes(sort ?? '')
}

export function isRuntimeSnapshot(value: unknown): value is string {
  return typeof value === 'string' && RUNTIME_SNAPSHOT_PATTERN.test(value)
}

export function normalizePageLimit(value: unknown): number {
  const n = Number(value)
  return (CLIENT_PAGE_LIMITS as readonly number[]).includes(n) ? n : DEFAULT_CLIENT_PAGE_LIMIT
}

export class ClientFilterValidationError extends Error {
  code = 'INVALID_FILTER'
}

// Only active conditions are sent. Match defaults to contains and is omitted
// while it stays the default. Group scope is presence-sensitive: absent means
// all groups, '' is the ungrouped bucket, and '-' is the literal group name.
// Selection-only `groups` is validated strictly so an invalid value can never
// silently degrade into an all-groups read.
export function buildClientFilter(filter: ClientFilter): Record<string, unknown> {
  const out: Record<string, unknown> = {}
  const q = (filter.q ?? '').trim()
  if (q) {
    out.q = q
    if (filter.match && filter.match !== 'contains') out.match = filter.match
  }
  const text = (filter.text ?? '').trim()
  if (text) out.text = text

  const hasGroup = Object.hasOwn(filter, 'group') && filter.group !== undefined && filter.group !== null
  if (hasGroup) {
    if (typeof filter.group !== 'string') {
      throw new ClientFilterValidationError('group must be a string when present')
    }
    out.group = filter.group
  }
  const hasGroups = Object.hasOwn(filter, 'groups') && filter.groups !== undefined
  if (hasGroups) {
    const groups = filter.groups
    if (!Array.isArray(groups) || groups.length === 0) {
      throw new ClientFilterValidationError('groups must be a non-empty string array')
    }
    if (!groups.every(value => typeof value === 'string')) {
      throw new ClientFilterValidationError('groups must contain only strings')
    }
    if (new Set(groups).size !== groups.length) {
      throw new ClientFilterValidationError('groups must not contain duplicates')
    }
    if (hasGroup) {
      throw new ClientFilterValidationError('group and groups are mutually exclusive')
    }
    out.groups = [...groups]
  }

  if (filter.state && filter.state !== 'all') out.state = filter.state
  if (filter.usage && filter.usage !== 'all') out.usage = filter.usage
  return out
}

export interface ClientPageQuery extends ClientFilter {
  limit: number
  cursor?: string
  page?: number
  sort?: ClientSortKey
  order?: ClientSortOrder
  runtimeSnapshot?: string
}

export function buildClientPageParams(query: ClientPageQuery): Record<string, unknown> {
  if (Object.hasOwn(query, 'groups') && query.groups !== undefined) {
    throw new ClientFilterValidationError('groups is only supported by clients/selection')
  }
  const params: Record<string, unknown> = {
    limit: normalizePageLimit(query.limit),
    sort: query.sort ?? 'id',
    order: query.order ?? 'asc',
  }
  // cursor and page are mutually exclusive on the server.
  if (query.cursor) params.cursor = query.cursor
  else if (query.page && query.page > 1) params.page = query.page
  Object.assign(params, buildClientFilter(query))
  if (typeof query.runtimeSnapshot === 'string' && query.runtimeSnapshot !== '') {
    params.runtimeSnapshot = query.runtimeSnapshot
  }
  return params
}

export function stableStringify(value: unknown): string {
  if (value === null || typeof value !== 'object') return JSON.stringify(value)
  if (Array.isArray(value)) return `[${value.map(stableStringify).join(',')}]`
  const record = value as Record<string, unknown>
  const keys = Object.keys(record).filter(key => record[key] !== undefined).sort()
  return `{${keys.map(key => `${JSON.stringify(key)}:${stableStringify(record[key])}`).join(',')}}`
}

export function newIdempotencyKey(): string {
  if (typeof crypto !== 'undefined' && typeof crypto.randomUUID === 'function') {
    return crypto.randomUUID()
  }
  return `client-${Date.now()}-${Math.random().toString(16).slice(2)}`
}

// One key per logical payload. Retrying the same payload after a lost
// response reuses the key; editing the form changes the fingerprint and gets
// a fresh key, so a stale key is never reused for different work.
export class IdempotencyGuard {
  private fingerprint = ''
  private currentKey = ''

  keyFor(payload: unknown): string {
    const next = stableStringify(payload)
    if (!this.currentKey || next !== this.fingerprint) {
      this.fingerprint = next
      this.currentKey = newIdempotencyKey()
    }
    return this.currentKey
  }

  reset(): void {
    this.fingerprint = ''
    this.currentKey = ''
  }
}

export interface ClientErrorDetail {
  code: string
  message: string
  ids: number[]
  fields: string[]
  raw: unknown
}

export function clientError(msg: Msg<unknown>, fallback = ''): ClientErrorDetail {
  const obj = (msg?.obj && typeof msg.obj === 'object' ? msg.obj : null) as Record<string, unknown> | null
  const code = typeof obj?.code === 'string' ? obj.code : ''
  const objMessage = typeof obj?.message === 'string' ? obj.message
    : typeof obj?.msg === 'string' ? obj.msg : ''
  const idsSource = obj?.ids ?? obj?.failedIds ?? obj?.failed_ids
  const ids = Array.isArray(idsSource)
    ? idsSource.map(Number).filter((id): id is number => Number.isInteger(id) && id > 0)
    : []
  const fieldsSource = obj?.fields ?? obj?.invalidFields ?? obj?.failedFields
  const fields = Array.isArray(fieldsSource)
    ? fieldsSource.map(String)
    : typeof obj?.field === 'string' ? [obj.field] : []
  return {
    code,
    message: msg?.msg || objMessage || code || fallback,
    ids,
    fields,
    raw: msg?.obj,
  }
}

export const CLIENT_DEPENDENCY_UNAVAILABLE = 'DEPENDENCY_UNAVAILABLE'

// A committed write whose response was lost (network error/cancel, or a 5xx
// gateway/server error) may have been applied. Only this case may be replayed
// with the exact same payload and Idempotency-Key even after local snapshot
// expiry; known 4xx business answers are not unknown outcomes.
export function isUnknownOutcome(msg: Msg<unknown>): boolean {
  return msg.status === undefined || msg.status >= 500 || msg.status === 408 || msg.status === 429
}

export function isDependencyUnavailable(msg: Msg<unknown>): boolean {
  return clientError(msg).code === CLIENT_DEPENDENCY_UNAVAILABLE
}

// Selection faults all require the operator to pick/confirm again; the UI
// never silently recomputes a frozen set from its old filter.
export function isSelectionUnavailable(msg: Msg<unknown>): boolean {
  const detail = clientError(msg)
  const code = detail.code.toUpperCase()
  if (code === 'RUNTIME_SNAPSHOT_STALE' || code === 'RUNTIME_SNAPSHOT_LIMIT') return false
  return code.includes('SELECTION') || code.includes('SNAPSHOT') || code === 'EXPIRED'
}

export function optionsQuery(kind: 'inbound' | 'outbound' | 'group', q = '', ids: (number | string)[] = [], cursor = '', limit = 50) {
  const params: Record<string, unknown> = { kind, limit: Math.min(100, Math.max(1, limit)) }
  if (q.trim()) params.q = q.trim()
  if (ids.length) params.ids = ids.join(',')
  if (cursor) params.cursor = cursor
  return params
}

const clientApi = {
  bootstrap(): Promise<Msg<ClientBootstrap>> {
    return HttpUtils.get<ClientBootstrap>('api/clients/bootstrap')
  },
  page(query: ClientPageQuery): Promise<Msg<ClientPageResponse>> {
    return HttpUtils.get<ClientPageResponse>('api/clients/page', buildClientPageParams(query))
  },
  runtime(ids: number[]): Promise<Msg<ClientRuntimeResponse>> {
    return HttpUtils.post<ClientRuntimeResponse>('api/clients/runtime', { ids }, {
      headers: JSON_HEADERS,
      // Bounded per-request timeout: this POST has no global default and a
      // single stuck poll must release the single-flight slot.
      timeout: 10_000,
    }, true)
  },
  // Stable-ID read-only session page. Uses a direct silent GET so raw server
  // error text/codes are never toasted or forwarded; auth expiry keeps the
  // existing logout path. Callers validate the response identity/shape.
  async clientSessions(clientId: number, query: ClientSessionsQuery = {}): Promise<Msg<ClientSessionsPage>> {
    const failure = (status?: number): Msg<ClientSessionsPage> => {
      const msg: Msg<ClientSessionsPage> = {
        success: false,
        msg: '',
        obj: null as unknown as ClientSessionsPage,
      }
      if (status !== undefined) msg.status = status
      return msg
    }
    const rawLimit = query.limit ?? 50
    const limit = Number.isFinite(rawLimit) ? Math.min(100, Math.max(1, Math.floor(rawLimit))) : 50
    const params: Record<string, unknown> = { limit }
    if (typeof query.cursor === 'string' && query.cursor !== '') params.cursor = query.cursor
    const handleExpired = (status?: number): Msg<ClientSessionsPage> => {
      push.error({ title: i18n.global.t('invalidLogin') })
      void logout()
      return failure(status)
    }
    try {
      const resp = await api.get<unknown>(`api/clients/${clientId}/sessions`, { params })
      const data = resp.data
      if (data && typeof data === 'object' && (data as { success?: unknown }).success === true) {
        return {
          success: true,
          msg: '',
          obj: (data as { obj: ClientSessionsPage }).obj,
          status: resp.status,
        }
      }
      const rawMsg = data && typeof data === 'object' ? (data as { msg?: unknown }).msg : undefined
      if (resp.status === 401 || resp.status === 403 || rawMsg === 'Invalid login') {
        return handleExpired(resp.status)
      }
      return failure(resp.status)
    } catch (e: unknown) {
      if (axios.isCancel(e)) return failure()
      const err = e as { response?: { status?: number; data?: { msg?: unknown } } }
      const status = err.response?.status
      const rawMsg = err.response?.data?.msg
      if (status === 401 || status === 403 || rawMsg === 'Invalid login') {
        return handleExpired(status)
      }
      return failure(status)
    }
  },
  // Stable-ID active IP detail page. Direct silent GET so raw server
  // messages/codes never escape; auth expiry keeps the existing logout path.
  // First page omits cursor; callers validate the response identity/shape.
  async clientIps(clientId: number, query: ClientIPsQuery = {}): Promise<ClientIPsOutcome> {
    const failure = (code: ClientIPsErrorCode): ClientIPsOutcome => ({ ok: false, code })
    if (!Number.isSafeInteger(clientId) || clientId <= 0) return failure('UNAVAILABLE')
    const rawLimit = query.limit ?? 50
    const limit = Number.isFinite(rawLimit) ? Math.min(100, Math.max(1, Math.floor(rawLimit))) : 50
    const params: Record<string, unknown> = { limit }
    if (typeof query.cursor === 'string' && query.cursor !== '') params.cursor = query.cursor
    const rawMsg = (data: unknown): string => {
      if (!data || typeof data !== 'object') return ''
      const msg = (data as { msg?: unknown }).msg
      return typeof msg === 'string' ? msg : ''
    }
    const rawCode = (data: unknown): string => {
      if (!data || typeof data !== 'object') return ''
      const obj = (data as { obj?: unknown }).obj
      if (!obj || typeof obj !== 'object') return ''
      const code = (obj as { code?: unknown }).code
      return typeof code === 'string' ? code : ''
    }
    const handleExpired = (): ClientIPsOutcome => {
      push.error({ title: i18n.global.t('invalidLogin') })
      void logout()
      return failure('UNAUTHORIZED')
    }
    const mapFailure = (status: number | undefined, data: unknown): ClientIPsOutcome => {
      if (status === 401 || status === 403 || rawMsg(data) === 'Invalid login') return handleExpired()
      const code = rawCode(data).toUpperCase()
      if (code === 'UNAUTHORIZED' || code === 'FORBIDDEN' || code === 'NOT_AUTHORIZED') return failure('UNAUTHORIZED')
      return failure('UNAVAILABLE')
    }
    try {
      const resp = await api.get<unknown>(`api/clients/${clientId}/ips`, { params })
      const data = resp.data
      if (data && typeof data === 'object' && (data as { success?: unknown }).success === true) {
        return { ok: true, page: (data as { obj?: unknown }).obj as ClientIPPage }
      }
      return mapFailure(resp.status, data)
    } catch (e: unknown) {
      if (axios.isCancel(e)) return failure('UNAVAILABLE')
      const err = e as { response?: { status?: number; data?: unknown } }
      return mapFailure(err.response?.status, err.response?.data)
    }
  },
  // Single-session close for the stable-ID session panel. Uses a direct
  // silent POST so raw server messages/codes never escape; auth expiry keeps
  // the existing logout path. The decimal session id stays a string in the
  // path (never Number() converted). No automatic retry.
  async closeClientSession(clientId: number, sessionId: string, sessionRef: string): Promise<ClientSessionCloseOutcome> {
    const failure = (code: ClientSessionCloseCode): ClientSessionCloseOutcome => ({ ok: false, code })
    if (!Number.isSafeInteger(clientId) || clientId <= 0 || !isCanonicalSessionId(sessionId) || !isClientSessionRef(sessionRef)) {
      return failure('UNAVAILABLE')
    }
    const errorCode = (data: unknown): string => {
      if (!data || typeof data !== 'object') return ''
      const obj = (data as { obj?: unknown }).obj
      if (!obj || typeof obj !== 'object') return ''
      const code = (obj as { code?: unknown }).code
      return typeof code === 'string' ? code : ''
    }
    const rawMsg = (data: unknown): string => {
      if (!data || typeof data !== 'object') return ''
      const msg = (data as { msg?: unknown }).msg
      return typeof msg === 'string' ? msg : ''
    }
    const handleExpired = (): ClientSessionCloseOutcome => {
      push.error({ title: i18n.global.t('invalidLogin') })
      void logout()
      return failure('AUTH')
    }
    const mapFailure = (status: number | undefined, data: unknown): ClientSessionCloseOutcome => {
      if (status === 401 || status === 403 || rawMsg(data) === 'Invalid login') return handleExpired()
      return failure(errorCode(data) === 'SESSION_STALE' ? 'SESSION_STALE' : 'UNAVAILABLE')
    }
    try {
      const resp = await api.post<unknown>(
        `api/clients/${clientId}/sessions/${sessionId}/close`,
        { sessionRef },
        { headers: JSON_HEADERS },
      )
      const data = resp.data
      if (data && typeof data === 'object' && (data as { success?: unknown }).success === true) {
        return {
          ok: true,
          result: (data as { obj?: unknown }).obj as ClientSessionCloseResult,
        }
      }
      return mapFailure(resp.status, data)
    } catch (e: unknown) {
      if (axios.isCancel(e)) return failure('UNAVAILABLE')
      const err = e as { response?: { status?: number; data?: unknown } }
      return mapFailure(err.response?.status, err.response?.data)
    }
  },
  options(kind: 'inbound' | 'outbound' | 'group', q = '', ids: (number | string)[] = [], cursor = '', limit = 50): Promise<Msg<ClientOptionsResponse>> {
    return HttpUtils.get<ClientOptionsResponse>('api/clients/options', optionsQuery(kind, q, ids, cursor, limit))
  },
  detail(id: number): Promise<Msg<Client>> {
    return HttpUtils.get<Client>(`api/clients/${id}`)
  },
  create(payload: Record<string, unknown>): Promise<Msg<ClientWriteResult>> {
    return HttpUtils.post<ClientWriteResult>('api/clients', payload, { headers: JSON_HEADERS }, true)
  },
  patch(id: number, patch: Record<string, unknown>): Promise<Msg<ClientWriteResult>> {
    return HttpUtils.patch<ClientWriteResult>(`api/clients/${id}`, patch, { headers: JSON_HEADERS }, true)
  },
  remove(id: number): Promise<Msg<ClientWriteResult>> {
    return HttpUtils.delete<ClientWriteResult>(`api/clients/${id}`, { headers: JSON_HEADERS }, true)
  },
  action(id: number, action: string, params: Record<string, unknown>, idempotencyKey: string): Promise<Msg<ClientWriteResult>> {
    return HttpUtils.post<ClientWriteResult>(`api/clients/${id}/actions`, { action, params }, {
      headers: { ...JSON_HEADERS, 'Idempotency-Key': idempotencyKey },
    }, true)
  },
  selection(filter: ClientFilter | Record<string, unknown>, runtimeSnapshot?: string): Promise<Msg<ClientSelection>> {
    const body: Record<string, unknown> = { filter }
    if (typeof runtimeSnapshot === 'string' && runtimeSnapshot !== '') body.runtimeSnapshot = runtimeSnapshot
    return HttpUtils.post<ClientSelection>('api/clients/selection', body, { headers: JSON_HEADERS }, true)
  },
  batch(request: ClientBatchRequest, idempotencyKey: string): Promise<Msg<ClientBatchResult>> {
    return HttpUtils.post<ClientBatchResult>('api/clients/batch', request, {
      headers: { ...JSON_HEADERS, 'Idempotency-Key': idempotencyKey },
    }, true)
  },
  exportPage(body: { target: ClientTarget, cursor?: string, limit?: number }): Promise<Msg<ClientExportResponse>> {
    return HttpUtils.post<ClientExportResponse>('api/clients/export', body, { headers: JSON_HEADERS }, true)
  },
}

export default clientApi
export type { ClientOption }
