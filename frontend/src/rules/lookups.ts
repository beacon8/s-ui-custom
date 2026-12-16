import { onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { push } from 'notivue'
import { basicsHidden } from '@/basics/useBasicsOptions'
import { i18n } from '@/locales'
import outboundApi from '@/outbounds/api'
import type { HttpClientOptions } from '@/types/httpClient'

export async function firstRuleOutbound(): Promise<string | undefined> {
  const msg = await outboundApi.options({ kind: 'all', limit: 1 })
  if (!msg.success || !Array.isArray(msg.obj?.items)) throw new Error(msg.msg || i18n.global.t('failed'))
  return msg.obj.items[0]?.tag
}

export async function rulesetDownloadClient(tag: string | undefined, current: () => boolean): Promise<HttpClientOptions | undefined> {
  if (!tag) return undefined
  const msg = await outboundApi.options({ kind: 'outbound', tags: [tag], limit: 1 })
  if (!current()) return undefined
  if (!msg.success || !Array.isArray(msg.obj?.items)) throw new Error(msg.msg || i18n.global.t('failed'))
  const row = msg.obj.items.find(item => item.tag === tag && item.type === 'direct')
  if (!row) return { detour: tag }
  // A bare direct outbound is the same dialer as leaving the detour blank.
  // Only that candidate needs an exact detail read to check for dial options.
  const detail = await outboundApi.detail(row.id)
  if (!detail.success || detail.obj?.tag !== tag) throw new Error(detail.msg || i18n.global.t('failed'))
  if (detail.obj.type === 'direct' && Object.keys(detail.obj).every(key => ['id', 'type', 'tag'].includes(key))) return undefined
  return { detour: tag }
}

export function useRuleLookup(active: () => boolean) {
  const lookupLoading = ref(false)
  let sequence = 0
  let alive = true
  const cancelLookup = () => { sequence++; lookupLoading.value = false }
  const onVisibility = () => { if (basicsHidden()) cancelLookup() }

  const runLookup = async <T>(read: (current: () => boolean) => Promise<T>, accept: (value: T) => void) => {
    if (!alive || !active() || basicsHidden()) return
    const token = ++sequence
    const current = () => token === sequence && alive && active() && !basicsHidden()
    lookupLoading.value = true
    try {
      const value = await read(current)
      if (current()) accept(value)
    } catch (e) {
      if (current()) push.error({ title: i18n.global.t('failed'), message: e instanceof Error ? e.message : i18n.global.t('failed') })
    } finally {
      if (token === sequence) lookupLoading.value = false
    }
  }

  watch(active, enabled => { if (!enabled) cancelLookup() }, { flush: 'sync' })
  onMounted(() => document.addEventListener('visibilitychange', onVisibility))
  onBeforeUnmount(() => {
    alive = false
    cancelLookup()
    document.removeEventListener('visibilitychange', onVisibility)
  })
  return { lookupLoading, cancelLookup, runLookup }
}
