import { computed, onMounted, onBeforeUnmount, ref, watch } from 'vue'
import { basicsHidden } from '@/basics/useBasicsOptions'
import { getConfigSection } from '@/clients/configSections'
import { i18n } from '@/locales'
import HttpUtils from '@/plugins/httputil'

const pageSize = 25
const json = { headers: { 'Content-Type': 'application/json' } }
type Kind = 'tailscale' | 'resolved' | 'rule-set'
interface TagPage { items: { id: number; tag: string }[]; nextCursor: string }

export function useDnsOptions(kind: Kind, selected: () => (string | undefined)[], active: () => boolean) {
  const results = ref<string[]>([])
  const loading = ref(false)
  const error = ref('')
  let ruleTags: string[] | undefined
  let opened = false
  let query = ''
  let cursor = ''
  let epoch = 0
  let timer: ReturnType<typeof setTimeout> | undefined
  const canLoad = () => opened && active() && !basicsHidden()

  function cancel() {
    clearTimeout(timer)
    epoch++
    loading.value = false
  }

  async function load(append = false) {
    if (!canLoad()) return
    const token = ++epoch
    const current = () => token === epoch && canLoad()
    loading.value = true
    error.value = ''
    try {
      let tags: string[]
      let next: string
      if (kind === 'rule-set') {
        if (!ruleTags) {
          const response = await getConfigSection<{ rule_set?: { tag?: string }[] } | null>('route')
          if (!current()) return
          if (!response.success || !response.obj) throw new Error(response.msg)
          ruleTags = (response.obj.value?.rule_set ?? []).flatMap(row => row?.tag ? [row.tag] : [])
        }
        const matches = ruleTags.filter(tag => tag.toLowerCase().includes(query.toLowerCase()))
        const offset = append ? Number(cursor) : 0
        tags = matches.slice(offset, offset + pageSize)
        next = offset + pageSize < matches.length ? String(offset + pageSize) : ''
      } else {
        const response = await HttpUtils.post<TagPage>('api/dns/options', { kind, q: query, cursor: append ? cursor : '', limit: pageSize }, json, true)
        if (!current()) return
        if (!response.success || !Array.isArray(response.obj?.items)) throw new Error(response.msg)
        tags = response.obj.items.map(row => row.tag)
        next = response.obj.nextCursor
      }
      results.value = [...new Set([...(append ? results.value : []), ...tags])]
      cursor = next
    } catch (e) {
      if (current()) error.value = (e instanceof Error && e.message) || i18n.global.t('failed')
    } finally {
      if (token === epoch) loading.value = false
    }
  }

  async function backfill() {
    if (kind === 'rule-set' || !canLoad()) return
    const tags = [...new Set(selected().filter((tag): tag is string => !!tag))].slice(0, 100)
    if (!tags.length) return
    const token = epoch
    const response = await HttpUtils.post<TagPage>('api/dns/options', { kind, tags, limit: tags.length }, json, true)
    if (token !== epoch || !canLoad() || !response.success || !Array.isArray(response.obj?.items)) return
    results.value = [...new Set([...response.obj.items.map(row => row.tag).filter(tag => selected().includes(tag)), ...results.value])]
  }

  function dropdown(open: boolean) {
    cancel()
    opened = open
    ruleTags = undefined
    if (!canLoad()) return
    query = cursor = ''
    results.value = []
    void load()
    void backfill()
  }

  function search(value: string) {
    if (!canLoad()) return
    cancel()
    query = value.trim()
    cursor = ''
    results.value = []
    loading.value = true
    timer = setTimeout(() => { void load() }, 250)
  }

  const onVisibility = () => { if (basicsHidden()) dropdown(false) }
  onMounted(() => document.addEventListener('visibilitychange', onVisibility))
  onBeforeUnmount(() => {
    dropdown(false)
    document.removeEventListener('visibilitychange', onVisibility)
  })
  watch(active, enabled => { if (!enabled) dropdown(false) })

  return computed(() => ({
    options: [...new Set([...selected().filter((tag): tag is string => !!tag), ...results.value])].map(tag => ({ label: tag, value: tag })),
    showSearch: true,
    filterOption: false as const,
    loading: loading.value,
    notFoundContent: error.value || undefined,
    onDropdownVisibleChange: dropdown,
    onSearch: search,
    onPopupScroll: (event: Event) => {
      const el = event.target as HTMLElement | null
      if (el && cursor && !loading.value && el.scrollTop + el.clientHeight >= el.scrollHeight - 24) void load(true)
    },
  }))
}
