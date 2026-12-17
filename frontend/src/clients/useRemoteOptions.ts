import { computed, ref } from 'vue'
import clientApi, { clientError } from '@/clients/api'
import type { ClientOption } from '@/types/clients'

function keyOf(value: number | string): string {
  return String(value)
}

// Remote selector state shared by the filter popover and every client editor.
// Results only ever come from clients/options (id + display name); no full
// inbounds/outbounds/config list is loaded. Each request carries a sequence
// token so late pages or stale searches are discarded instead of polluting the
// current selector or selection.
export function useRemoteOptions(kind: 'inbound' | 'outbound' | 'group', debounceMs = 250, limit = 50) {
  const resultOptions = ref<ClientOption[]>([])
  const loading = ref(false)
  const loadingMore = ref(false)
  const error = ref('')
  const nextCursor = ref('')
  const known = new Map<string, ClientOption>()
  const pinned = new Set<string>()
  // Reactive bump so computed options also recomputes when pinned labels or
  // echoed names (kept in plain Maps) change.
  const version = ref(0)
  let seq = 0
  let allSeq = 0
  let epoch = 0
  let attemptDefault = false
  let firstPageQuery: string | null = null
  let timer: ReturnType<typeof setTimeout> | null = null
  let lastQuery = ''
  let lastIds: (number | string)[] = []

  const options = computed<ClientOption[]>(() => {
    void version.value
    const list: ClientOption[] = []
    const seen = new Set<string>()
    for (const option of resultOptions.value) {
      const key = keyOf(option.value)
      if (seen.has(key)) continue
      seen.add(key)
      list.push(option)
    }
    for (const key of pinned) {
      if (seen.has(key)) continue
      const option = known.get(key)
      if (!option) continue
      seen.add(key)
      list.push(option)
    }
    return list
  })

  const hasMore = computed(() => nextCursor.value !== '')

  function remember(items: ClientOption[]): void {
    for (const item of items) known.set(keyOf(item.value), item)
    if (items.length) version.value++
  }

  function appendUnique(base: ClientOption[], incoming: ClientOption[]): ClientOption[] {
    const out = [...base]
    const seen = new Set(base.map(item => keyOf(item.value)))
    for (const item of incoming) {
      const key = keyOf(item.value)
      if (seen.has(key)) continue
      seen.add(key)
      out.push(item)
    }
    return out
  }

  async function fetchFirst(q = '', ids: (number | string)[] = []): Promise<ClientOption[]> {
    if (timer !== null) {
      clearTimeout(timer)
      timer = null
    }
    const token = ++seq
    loading.value = true
    loadingMore.value = false
    error.value = ''
    const normalizedIds = ids.filter(id => typeof id === 'number' || typeof id === 'string')
    attemptDefault = q === '' && normalizedIds.length === 0
    for (const id of normalizedIds) {
      if (typeof id === 'number' && (!Number.isInteger(id) || id <= 0)) continue
      pinned.add(keyOf(id))
    }
    version.value++
    try {
      const msg = await clientApi.options(kind, q, normalizedIds, '', limit)
      if (token !== seq) return resultOptions.value
      if (!msg.success || !msg.obj) {
        error.value = clientError(msg, 'options').message
        nextCursor.value = ''
        return resultOptions.value
      }
      const items = msg.obj.items ?? []
      remember(items)
      resultOptions.value = appendUnique([], items)
      nextCursor.value = msg.obj.nextCursor ?? ''
      lastQuery = q
      lastIds = normalizedIds
      firstPageQuery = normalizedIds.length === 0 ? q : null
      return items
    } finally {
      if (token === seq) {
        loading.value = false
        attemptDefault = false
      }
    }
  }

  async function searchNow(q: string, ids: (number | string)[] = []): Promise<ClientOption[]> {
    return fetchFirst(q, ids)
  }

  // Compatibility alias used by older call sites/tests: replaces the current
  // page of results and returns the visible option list.
  async function fetchNow(q = '', ids: (number | string)[] = []): Promise<ClientOption[]> {
    await fetchFirst(q, ids)
    return options.value
  }

  function search(q: string): void {
    if (timer !== null) clearTimeout(timer)
    // Invalidate any in-flight list request now so it cannot land during the
    // debounce window and overwrite the upcoming search.
    seq++
    attemptDefault = false
    loading.value = false
    loadingMore.value = false
    timer = setTimeout(() => {
      timer = null
      void fetchFirst(q)
    }, debounceMs)
  }

  // First dropdown expansion loads the unfiltered first page once. Reopening
  // after a search restores that page; selected items stay pinned separately.
  async function open(): Promise<void> {
    if (timer !== null) {
      clearTimeout(timer)
      timer = null
    }
    if (loading.value && attemptDefault) return
    if (firstPageQuery === '') {
      if (loading.value) {
        seq++
        attemptDefault = false
        loading.value = false
        loadingMore.value = false
      }
      error.value = ''
      return
    }
    if (firstPageQuery !== null) {
      resultOptions.value = []
      nextCursor.value = ''
      firstPageQuery = null
    }
    await fetchFirst('', [])
  }

  async function loadMore(): Promise<boolean> {
    if (loading.value || loadingMore.value || !nextCursor.value) return false
    const token = ++seq
    const cursor = nextCursor.value
    const q = lastQuery
    const ids = lastIds
    loadingMore.value = true
    error.value = ''
    try {
      const msg = await clientApi.options(kind, q, ids, cursor, limit)
      if (token !== seq) return false
      if (!msg.success || !msg.obj) {
        // Keep the already loaded pages and the cursor so a retry is safe.
        error.value = clientError(msg, 'options').message
        return false
      }
      const items = msg.obj.items ?? []
      remember(items)
      resultOptions.value = appendUnique(resultOptions.value, items)
      nextCursor.value = msg.obj.nextCursor ?? ''
      return true
    } finally {
      if (token === seq) loadingMore.value = false
    }
  }

  async function fetchIds(values: (number | string)[]): Promise<void> {
    const unique = Array.from(new Set(values
      .map(v => (typeof v === 'number' ? v : Number(v)))
      .filter(v => Number.isFinite(v) && v > 0)))
    if (!unique.length) return
    const token = epoch
    for (const value of unique) pinned.add(keyOf(value))
    version.value++
    const missing = unique.filter(value => !known.has(keyOf(value)))
    for (let i = 0; i < missing.length; i += 100) {
      const chunk = missing.slice(i, i + 100)
      const msg = await clientApi.options(kind, '', chunk, '', Math.min(100, chunk.length))
      if (token !== epoch) return
      if (msg.success && msg.obj) {
        remember(msg.obj.items ?? [])
      }
    }
  }

  async function resolveIds(values: (number | string)[]): Promise<void> {
    await fetchIds(values)
  }

  // Explicit "select all" path: always starts from an unfiltered first page
  // (no q/ids) and walks the opaque cursor to the end. Any page failure or
  // cancellation rejects, so callers can leave their previous selection
  // untouched instead of applying a partial/historical subset.
  async function fetchAll(): Promise<ClientOption[]> {
    const token = ++allSeq
    const collected: ClientOption[] = []
    const seen = new Set<string>()
    const seenCursors = new Set<string>()
    let cursor = ''
    do {
      const msg = await clientApi.options(kind, '', [], cursor, limit)
      if (token !== allSeq) throw new Error('options fetch cancelled')
      if (!msg.success || !msg.obj) {
        throw new Error(clientError(msg, 'options').message || 'options fetch failed')
      }
      for (const item of msg.obj.items ?? []) {
        const key = keyOf(item.value)
        if (seen.has(key)) continue
        seen.add(key)
        collected.push(item)
        known.set(key, item)
      }
      const next = msg.obj.nextCursor ?? ''
      if (next && seenCursors.has(next)) throw new Error('options cursor loop detected')
      if (next) seenCursors.add(next)
      cursor = next
    } while (cursor !== '')
    return collected
  }

  function clearPinned(): void {
    pinned.clear()
    version.value++
  }

  function cancel(): void {
    if (timer !== null) {
      clearTimeout(timer)
      timer = null
    }
    seq++
    allSeq++
    epoch++
    attemptDefault = false
    loading.value = false
    loadingMore.value = false
  }

  function reset(): void {
    cancel()
    resultOptions.value = []
    nextCursor.value = ''
    error.value = ''
    pinned.clear()
    known.clear()
    version.value++
    lastQuery = ''
    lastIds = []
    firstPageQuery = null
  }

  return {
    options,
    loading,
    loadingMore,
    hasMore,
    nextCursor,
    error,
    search,
    open,
    searchNow,
    fetchNow,
    fetchAll,
    loadMore,
    resolveIds,
    clearPinned,
    cancel,
    reset,
  }
}
