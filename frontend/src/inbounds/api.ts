import HttpUtils from '@/plugins/httputil'
import type { ConfigSectionApply } from '@/clients/configSections'
import type { Inbound, ProxyProtocol } from '@/types/inbounds'

export interface InboundListRow {
  id: number
  type: string
  tag: string
  enable: boolean
  listen?: string
  listen_port?: number
  tls_id: number
  tlsName?: string
  proxyProtocol?: Partial<ProxyProtocol>
  userCount: number | null
  online: boolean
}

export interface InboundPageQuery {
  page: number
  limit: number
  q?: string
  type?: string
  state: 'all' | 'on' | 'off'
  order: 'asc' | 'desc'
}

interface InboundPageResponse {
  items: InboundListRow[]
  total: number
  totalAll: number
  types: string[]
}

export interface InboundMember {
  id: number
  name: string
}

interface InboundMembersResponse {
  items: InboundMember[]
  total: number
  userCapable: boolean
}

export function readInboundPage(query: InboundPageQuery, signal: AbortSignal) {
  return HttpUtils.get<InboundPageResponse>('api/inbounds/page', { ...query, sort: 'id' }, { signal })
}

export function readInboundMembers(inboundId: number, page: number, limit: number, signal: AbortSignal) {
  return HttpUtils.get<InboundMembersResponse>(`api/inbounds/${inboundId}/clients`, { page, limit }, { signal })
}

export function readInboundDetail(id: number) {
  return HttpUtils.get<{ inbounds: Inbound[] }>('api/inbounds', { id: String(id) })
}

export type InboundSaveAction = 'new' | 'edit' | 'del'

export function saveInbound(action: InboundSaveAction, data: Inbound | string) {
  return HttpUtils.post<{ saved: true; apply: ConfigSectionApply }>('api/save', {
    object: 'inbounds',
    action,
    data: JSON.stringify(data),
    response: 'inboundSaved',
  }, undefined, true)
}
