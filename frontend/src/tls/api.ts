import HttpUtils from '@/plugins/httputil'
import type { tls } from '@/types/tls'

export interface TlsInboundRef { id: number; tls_id: number; tag: string }
interface TlsPage { items: tls[]; inbounds: TlsInboundRef[]; total: number }
export type TlsSaveAction = 'new' | 'edit' | 'del'

export const readTlsPage = (page: number, q: string) => HttpUtils.get<TlsPage>('api/tls/page', { page, limit: 20, q })
export const readTlsName = (name: string) => HttpUtils.get<TlsPage>('api/tls/page', { name, limit: 1 })
export const readTlsProviderUsage = (tags: string[]) =>
  HttpUtils.get<Record<string, number>>('api/tls/providerUsage', { tag: tags })
export const saveTls = (action: TlsSaveAction, data: tls | number) =>
  HttpUtils.post<{ saved: boolean }>('api/save', { object: 'tls', action, data: JSON.stringify(data), response: 'tlsSaved' })
