import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import clientApi from '@/clients/api'
import { getConfigSection } from '@/clients/configSections'
import { isPlainObject } from '@/clients/basicsSection'
import { i18n } from '@/locales'
import outboundApi from '@/outbounds/api'

const limit = 25
const listening = { kind: 'endpoint', listening: true } as const
export const basicsHidden = () => document.hidden || document.visibilityState === 'hidden'

type Kind = 'outbound' | 'inbound' | 'client' | 'dns'
interface TagPage { tags: string[]; next: string }
interface OptionMessage<T> { success: boolean; msg: string; obj: { items: T[]; nextCursor: string } }

function readTags<T>(msg: OptionMessage<T>, tag: (row: T) => string): TagPage {
  if (!msg.success || !Array.isArray(msg.obj?.items)) throw new Error(msg.msg || i18n.global.t('failed'))
  return { tags: msg.obj.items.map(tag).filter(Boolean), next: msg.obj.nextCursor || '' }
}

export function useBasicsOptions(kind: Kind, selected: () => (string | undefined)[], active = () => true) {
  const results = ref<string[]>([])
  const backfilled = ref<string[]>([])
  const loading = ref(false)
  const error = ref('')
  let cursors: (string | null)[] = []
  let dnsCache: string[] | undefined
  let query = ''
  let epoch = 0
  let opened = false
  let timer: ReturnType<typeof setTimeout> | undefined

  const selectedTags = () => [...new Set(selected().filter((tag): tag is string => !!tag))]
  const options = computed(() => [...new Set([...selectedTags(), ...backfilled.value, ...results.value])]
    .map(tag => ({ label: tag, value: tag })))
  const canLoad = () => opened && active() && !basicsHidden()

  async function dnsPage(q: string, cursor: string, current: () => boolean): Promise<TagPage> {
    if (!dnsCache) {
      const msg = await getConfigSection<unknown>('dns')
      if (!current()) return { tags: [], next: '' }
      const value = msg.obj?.value
      if (!msg.success || (value !== null && !isPlainObject(value))) throw new Error(msg.msg || i18n.global.t('failed'))
      const servers: unknown = value?.servers
      if (servers !== undefined && !Array.isArray(servers)) throw new Error(i18n.global.t('failed'))
      const tags: string[] = (servers ?? []).flatMap((row: unknown) =>
        isPlainObject(row) && typeof row.tag === 'string' && row.tag ? [row.tag] : [],
      )
      dnsCache = [...new Set(tags)]
    }
    const filtered = dnsCache.filter(tag => tag.toLowerCase().includes(q.toLowerCase()))
    const offset = Number(cursor)
    const end = offset + limit
    return { tags: filtered.slice(offset, end), next: end < filtered.length ? String(end) : '' }
  }

  const readPage = async (source: number, cursor: string, current: () => boolean): Promise<TagPage> => {
    if (kind === 'dns') return dnsPage(query, cursor, current)
    if (kind === 'client') return readTags(await clientApi.page({ q: query, cursor, limit, sort: 'name' }), row => row.name)
    if (kind === 'inbound' && source === 0) {
      return readTags(await clientApi.options('inbound', query, [], cursor, limit), row => row.label)
    }
    const params = kind === 'inbound' ? listening : { kind: 'all' } as const
    return readTags(await outboundApi.options({ ...params, q: query, cursor, limit }), row => row.tag)
  }

  async function load(append: boolean) {
    if (!canLoad()) return
    const token = ++epoch
    const current = () => token === epoch && canLoad()
    const before = append ? cursors : kind === 'inbound' ? ['', ''] : ['']
    loading.value = true
    error.value = ''
    try {
      const pages = await Promise.all(before.map((cursor, source) => cursor === null ? null : readPage(source, cursor, current)))
      if (!current()) return
      cursors = pages.map(page => page?.next || null)
      results.value = [...new Set([...(append ? results.value : []), ...pages.flatMap(page => page?.tags ?? [])])]
    } catch (e) {
      if (current()) error.value = e instanceof Error ? e.message : i18n.global.t('failed')
    } finally {
      if (token === epoch) loading.value = false
    }
  }

  async function backfill() {
    if (kind !== 'outbound' && kind !== 'inbound') return
    const tags = selectedTags().slice(0, 100)
    if (tags.length === 0) return
    const token = epoch
    const params = kind === 'inbound' ? listening : { kind: 'all' } as const
    const msg = await outboundApi.options({ ...params, tags, limit: tags.length })
    if (token !== epoch || !canLoad() || !msg.success || !Array.isArray(msg.obj?.items)) return
    const pendingTags = selectedTags()
    backfilled.value = msg.obj.items.map(row => row.tag).filter(tag => pendingTags.includes(tag))
  }

  function cancel(close = true) {
    clearTimeout(timer)
    epoch++
    loading.value = false
    if (close) opened = false
  }

  function dropdown(open: boolean) {
    if (!open) {
      cancel()
      return
    }
    opened = true
    if (!canLoad()) return
    query = ''
    results.value = []
    backfilled.value = []
    cursors = []
    void load(false)
    void backfill()
  }

  function search(text: string) {
    if (!canLoad()) return
    clearTimeout(timer)
    epoch++
    loading.value = true
    query = text.trim()
    results.value = []
    cursors = []
    timer = setTimeout(() => { void load(false) }, 250)
  }

  function scroll(event: Event) {
    const el = event.target as HTMLElement | null
    if (!el || loading.value || !cursors.some(Boolean)) return
    if (el.scrollTop + el.clientHeight >= el.scrollHeight - 24) void load(true)
  }

  const onVisibility = () => { if (basicsHidden()) cancel(false) }
  onMounted(() => { if (active()) document.addEventListener('visibilitychange', onVisibility) })
  onBeforeUnmount(() => {
    cancel()
    document.removeEventListener('visibilitychange', onVisibility)
  })
  watch(active, enabled => {
    if (enabled) {
      document.addEventListener('visibilitychange', onVisibility)
    } else {
      document.removeEventListener('visibilitychange', onVisibility)
      cancel()
      dnsCache = undefined
      results.value = []
      backfilled.value = []
    }
  })

  return computed(() => ({
    showSearch: true,
    filterOption: false as const,
    options: options.value,
    loading: loading.value,
    notFoundContent: error.value || undefined,
    onSearch: search,
    onDropdownVisibleChange: dropdown,
    onPopupScroll: scroll,
  }))
}
