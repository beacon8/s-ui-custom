import { computed, ref } from 'vue'
import { clientError } from '@/clients/api'
import outboundApi, {
  type OutboundOptionKind,
  type OutboundOptionRow,
} from './api'

// Options are fetched in bounded pages (at most 100 per request). Selected
// tags are resolved with one bounded backfill request so a dialog never walks
// the whole outbound/endpoint table.
export const OUTBOUND_OPTIONS_DEFAULT_LIMIT = 50
export const OUTBOUND_OPTIONS_MAX_BACKFILL = 100
export const OUTBOUND_OPTIONS_DEBOUNCE_MS = 250

export interface OutboundOptionItem {
  value: string
  label: string
  kind: string
  type: string
}

function rowKey(row: OutboundOptionRow): string {
  return `${row.kind}:${row.id}`
}

function toItem(row: OutboundOptionRow): OutboundOptionItem {
  return { value: row.tag, label: row.tag, kind: row.kind, type: row.type }
}

export function useOutboundOptions(
  kind: OutboundOptionKind = 'all',
  debounceMs = OUTBOUND_OPTIONS_DEBOUNCE_MS,
  limit = OUTBOUND_OPTIONS_DEFAULT_LIMIT,
) {
  const rows = ref<OutboundOptionRow[]>([])
  const selectedRows = ref<Record<string, OutboundOptionRow>>({})
  const selectedTags = ref<string[]>([])
  const loading = ref(false)
  const loadingMore = ref(false)
  const error = ref('')
  const nextCursor = ref('')
  let seq = 0
  let backfillSeq = 0
  let timer: ReturnType<typeof setTimeout> | null = null
  let lastQuery = ''
  let loadedOnce = false

  const options = computed<OutboundOptionItem[]>(() => {
    const out: OutboundOptionItem[] = []
    const seen = new Set<string>()
    const add = (item: OutboundOptionItem) => {
      if (!item.value || seen.has(item.value)) return
      seen.add(item.value)
      out.push(item)
    }
    for (const tag of selectedTags.value) {
      const row = selectedRows.value[tag]
      if (row) add(toItem(row))
      else add({ value: tag, label: tag, kind: '', type: '' })
    }
    for (const row of rows.value) add(toItem(row))
    return out
  })

  const hasMore = computed(() => nextCursor.value !== '')

  function mergeRows(base: OutboundOptionRow[], incoming: OutboundOptionRow[]): OutboundOptionRow[] {
    const out = [...base]
    const seen = new Set(base.map(rowKey))
    for (const row of incoming) {
      if (!row?.tag) continue
      const key = rowKey(row)
      if (seen.has(key)) continue
      seen.add(key)
      out.push(row)
    }
    return out
  }

  async function loadFirst(q = ''): Promise<void> {
    if (timer !== null) {
      clearTimeout(timer)
      timer = null
    }
    const token = ++seq
    loading.value = true
    loadingMore.value = false
    error.value = ''
    try {
      const msg = await outboundApi.options({ kind, q, limit })
      if (token !== seq) return
      if (!msg.success || !msg.obj) {
        error.value = clientError(msg, 'options').message
        nextCursor.value = ''
        return
      }
      rows.value = Array.isArray(msg.obj.items) ? msg.obj.items : []
      nextCursor.value = typeof msg.obj.nextCursor === 'string' ? msg.obj.nextCursor : ''
      lastQuery = q
      loadedOnce = true
    } catch (e) {
      if (token === seq) error.value = String(e)
    } finally {
      if (token === seq) loading.value = false
    }
  }

  function search(q: string): void {
    if (timer !== null) clearTimeout(timer)
    timer = setTimeout(() => {
      timer = null
      void loadFirst(q)
    }, debounceMs)
  }

  async function searchNow(q: string): Promise<void> {
    return loadFirst(q)
  }

  function ensureLoaded(): void {
    if (!loadedOnce && !loading.value) void loadFirst(lastQuery)
  }

  async function loadMore(): Promise<boolean> {
    if (loading.value || loadingMore.value || !nextCursor.value) return false
    const token = ++seq
    const cursor = nextCursor.value
    loadingMore.value = true
    error.value = ''
    try {
      const msg = await outboundApi.options({ kind, q: lastQuery, cursor, limit })
      if (token !== seq) return false
      if (!msg.success || !msg.obj) {
        error.value = clientError(msg, 'options').message
        return false
      }
      rows.value = mergeRows(rows.value, Array.isArray(msg.obj.items) ? msg.obj.items : [])
      nextCursor.value = typeof msg.obj.nextCursor === 'string' ? msg.obj.nextCursor : ''
      return true
    } catch (e) {
      if (token === seq) error.value = String(e)
      return false
    } finally {
      if (token === seq) loadingMore.value = false
    }
  }

  // Backfill selected tag values from the server in one bounded request. The
  // selected values stay visible even when they fall outside the current search
  // page. Returns the requested tags the server no longer knows (null on a
  // failed request so callers never drop values because of a network error).
  async function backfill(values: (string | undefined | null)[]): Promise<string[] | null> {
    const unique = Array.from(new Set(values.map(v => String(v ?? '').trim()).filter(Boolean)))
    const token = ++backfillSeq
    selectedTags.value = unique
    const missing = unique.filter(tag => !selectedRows.value[tag]).slice(0, OUTBOUND_OPTIONS_MAX_BACKFILL)
    if (missing.length === 0) return []
    error.value = ''
    try {
      const msg = await outboundApi.options({ kind, tags: missing, limit: missing.length })
      if (token !== backfillSeq) return null
      if (!msg.success || !Array.isArray(msg.obj?.items)) {
        error.value = clientError(msg, 'options').message
        return null
      }
      const next = { ...selectedRows.value }
      const wanted = new Set(missing)
      const resolved = new Set<string>()
      for (const row of msg.obj.items) {
        if (row?.tag && wanted.has(row.tag)) {
          next[row.tag] = row
          resolved.add(row.tag)
        }
      }
      selectedRows.value = next
      return missing.filter(tag => !resolved.has(tag))
    } catch (e) {
      if (token === backfillSeq) error.value = String(e)
      return null
    }
  }

  function cancel(): void {
    if (timer !== null) {
      clearTimeout(timer)
      timer = null
    }
    seq++
    backfillSeq++
    loading.value = false
    loadingMore.value = false
  }

  function reset(): void {
    cancel()
    rows.value = []
    selectedRows.value = {}
    selectedTags.value = []
    nextCursor.value = ''
    error.value = ''
    lastQuery = ''
    loadedOnce = false
  }

  return {
    rows,
    options,
    loading,
    loadingMore,
    hasMore,
    error,
    search,
    searchNow,
    ensureLoaded,
    loadMore,
    backfill,
    cancel,
    reset,
  }
}
