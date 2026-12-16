import { push } from 'notivue'
import { i18n } from '@/locales'
import HttpUtils from '@/plugins/httputil'
import type { Srv } from '@/types/services'

export interface ServiceRow {
  id: number
  type: string
  tag: string
  listen?: string
  listen_port?: number | null
  tls_id?: number
}

interface ServicePage {
  items: ServiceRow[]
  total: number
  totalAll: number
  nextCursor: string
}

interface TagPage {
  items: { id: number; tag: string }[]
  nextCursor: string
}

export const readServices = (page: number, limit: number, q: string, cursor = '') =>
  HttpUtils.get<ServicePage>('api/services/page', { limit, q, ...(cursor ? { cursor } : { page }) })

export const readService = (id: number) => HttpUtils.get<Srv>(`api/services/${id}/detail`)

// A nonempty tags array requests an exact lookup. List and cursor requests omit it.
export const readServiceTags = (kind: 'tailscale' | 'ss', q: string, cursor: string) =>
  HttpUtils.post<TagPage>(kind === 'tailscale' ? 'api/dns/options' : 'api/services/ss-options', {
    ...(kind === 'tailscale' ? { kind } : {}), q, cursor, limit: 25,
  }, { headers: { 'Content-Type': 'application/json' } }, true)

export async function saveService(action: 'new' | 'edit' | 'del', data: unknown): Promise<boolean> {
  const result = await HttpUtils.post<{ saved: boolean }>('api/save', {
    object: 'services', action, data: JSON.stringify(data), response: 'serviceSaved',
  })
  if (!result.success) return false
  if (result.obj?.saved !== true) {
    push.error({ title: i18n.global.t('failed'), message: i18n.global.t('servicePage.saveUnconfirmed') })
    return false
  }
  push.success({ title: i18n.global.t('success'), message: i18n.global.t('objects.service') })
  return true
}
