import HttpUtils from '@/plugins/httputil'
import type { Endpoint } from '@/types/endpoints'

export interface EndpointRow {
  id: number
  type: string
  tag: string
  listen_port?: number | null
  firstAddress?: string | null
  peerCount: number | null
  online: boolean
}

interface EndpointPage {
  items: EndpointRow[]
  total: number
  totalAll: number
  nextCursor: string
}

export function getEndpointPage(params: { page?: number, limit: number, q?: string, cursor?: string }, signal: AbortSignal) {
  return HttpUtils.get<EndpointPage>('api/endpoints/page', params, { signal })
}

export function getEndpointDetail(id: number, signal: AbortSignal) {
  return HttpUtils.get<Endpoint>(`api/endpoints/${id}/detail`, {}, { signal })
}

export async function saveEndpoint(action: 'new' | 'edit' | 'del', data: Endpoint | string): Promise<boolean> {
  const reply = await HttpUtils.post<{ saved: boolean }>('api/save', {
    object: 'endpoints', action, data: JSON.stringify(data), response: 'endpointSaved',
  })
  return reply.success && reply.obj?.saved === true
}
