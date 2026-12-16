import { push } from 'notivue'
import { i18n } from '@/locales'
import HttpUtils from '@/plugins/httputil'

export type OutboundSaveAction = 'new' | 'edit' | 'del'

interface OutboundSaveAck {
  saved?: boolean
}

// Independent outbound-page save helper: it opts into the small api/save
// acknowledgement so the server does not serialize the whole outbound table
// (including credentials) back to this page. It never touches the global
// Data store; callers refresh the bounded current page themselves.
export async function saveOutbound(action: OutboundSaveAction, data: unknown): Promise<boolean> {
  const postData = {
    object: 'outbounds',
    action,
    data: JSON.stringify(data, null, 2),
    response: 'saved',
  }
  const msg = await HttpUtils.post<OutboundSaveAck>('api/save', postData)
  // Only an explicit saved acknowledgement confirms the write. An old/unknown
  // body or a lost response is not treated as success and is never retried.
  if (!msg.success || !msg.obj || msg.obj.saved !== true) return false
  push.success({
    title: i18n.global.t('success'),
    duration: 5000,
    message: i18n.global.t('actions.' + action) + ' ' + i18n.global.t('objects.outbound'),
  })
  return true
}
