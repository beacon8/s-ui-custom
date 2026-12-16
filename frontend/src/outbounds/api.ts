import HttpUtils, { type Msg } from '@/plugins/httputil'

export const OUTBOUND_PAGE_LIMITS = [10, 25, 50, 100] as const
export const DEFAULT_OUTBOUND_PAGE_LIMIT = 10
const JSON_HEADERS = { 'Content-Type': 'application/json' }

export type OutboundSortKey = 'id' | 'tag' | 'type' | 'server' | 'server_port'
export type OutboundSortOrder = 'asc' | 'desc'

export interface OutboundListRow {
  id: number
  type: string
  tag: string
  server?: string
  server_port?: number | string
  tls?: boolean
}

export interface OutboundPageCounts {
  total: number
  testable: number
  selectable: number
  filteredTestable: number
  filteredSelectable: number
}

export interface OutboundPageResponse {
  items: OutboundListRow[]
  total: number
  nextCursor: string
  counts: OutboundPageCounts
  revision: string
  unchanged?: boolean
}

export interface OutboundPageQuery {
  limit?: number
  page?: number
  cursor?: string
  sort?: OutboundSortKey
  order?: OutboundSortOrder
  rev?: string
  q?: string
  batch?: string
}

export interface OutboundSelectionRequest {
  scope: 'selectable' | 'testable'
  q?: string
  batch?: string
}

export interface OutboundSelectionResponse {
  scope: 'selectable' | 'testable'
  items: OutboundListRow[]
  total: number
  revision: string
}

export interface OutboundDetail extends Record<string, unknown> {
  id: number
  type: string
  tag: string
}

export type OutboundOptionKind = 'all' | 'outbound' | 'endpoint'

export interface OutboundOptionRow {
  id: number
  kind: 'outbound' | 'endpoint'
  type: string
  tag: string
}

export interface OutboundOptionsQuery {
  kind?: OutboundOptionKind
  q?: string
  limit?: number
  cursor?: string
  ids?: number[]
  tags?: string[]
  listening?: boolean
}

export interface OutboundOptionsResponse {
  items: OutboundOptionRow[]
  nextCursor: string
}

export interface OutboundOnlineResponse {
  online: number[]
}

export function normalizeOutboundPageLimit(value: unknown): number {
  const n = Number(value)
  return (OUTBOUND_PAGE_LIMITS as readonly number[]).includes(n) ? n : DEFAULT_OUTBOUND_PAGE_LIMIT
}

export function buildOutboundPageParams(query: OutboundPageQuery): Record<string, unknown> {
  const params: Record<string, unknown> = {
    limit: normalizeOutboundPageLimit(query.limit),
    sort: query.sort ?? 'id',
    order: query.order ?? 'asc',
  }
  // cursor and page are mutually exclusive on the server.
  if (query.cursor) params.cursor = query.cursor
  else if (query.page && query.page > 1) params.page = query.page
  const batch = (query.batch ?? '').trim()
  const q = (query.q ?? '').trim()
  // Applied batch mode owns the query; search input is disabled in that mode.
  if (batch) params.batch = query.batch
  else if (q) params.q = q
  if (query.rev) params.rev = query.rev
  return params
}

export function outboundSelectionBody(
  scope: OutboundSelectionRequest['scope'],
  query: Pick<OutboundPageQuery, 'q' | 'batch'>,
): OutboundSelectionRequest {
  const body: OutboundSelectionRequest = { scope }
  const batch = (query.batch ?? '').trim()
  const q = (query.q ?? '').trim()
  if (batch) body.batch = query.batch
  else if (q) body.q = q
  return body
}

const outboundApi = {
  page(query: OutboundPageQuery): Promise<Msg<OutboundPageResponse>> {
    return HttpUtils.get<OutboundPageResponse>('api/outbounds/page', buildOutboundPageParams(query))
  },
  selection(body: OutboundSelectionRequest): Promise<Msg<OutboundSelectionResponse>> {
    return HttpUtils.post<OutboundSelectionResponse>('api/outbounds/selection', body, { headers: JSON_HEADERS }, true)
  },
  onlines(ids: number[]): Promise<Msg<OutboundOnlineResponse>> {
    return HttpUtils.post<OutboundOnlineResponse>('api/outbounds/onlines', { ids }, { headers: JSON_HEADERS }, true)
  },
  options(query: OutboundOptionsQuery): Promise<Msg<OutboundOptionsResponse>> {
    const body: Record<string, unknown> = { kind: query.kind ?? 'all' }
    if (query.q?.trim()) body.q = query.q.trim()
    if (query.limit) body.limit = query.limit
    if (query.cursor) body.cursor = query.cursor
    if (query.ids?.length) body.ids = query.ids
    if (query.tags?.length) body.tags = query.tags
    if (query.listening) body.listening = true
    return HttpUtils.post<OutboundOptionsResponse>('api/outbounds/options', body, { headers: JSON_HEADERS }, true)
  },
  detail(id: number): Promise<Msg<OutboundDetail>> {
    return HttpUtils.get<OutboundDetail>(`api/outbounds/${id}`)
  },
}

export default outboundApi
