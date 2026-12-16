import { reactive, ref } from 'vue'
import { clientError } from '@/clients/api'
import outboundApi, {
  normalizeOutboundPageLimit,
  type OutboundListRow,
  type OutboundPageCounts,
  type OutboundPageQuery,
  type OutboundPageResponse,
  type OutboundSelectionRequest,
} from './api'

export const OUTBOUND_POLL_INTERVAL_MS = 5000

export interface OutboundPageResult {
  ok: boolean
  stale?: boolean
  unchanged?: boolean
  msg?: unknown
  data?: OutboundPageResponse
}

function savedLimit(): number {
  try {
    return normalizeOutboundPageLimit(localStorage.getItem('items-per-page'))
  } catch {
    return 10
  }
}

function persistLimit(n: number): void {
  try {
    localStorage.setItem('items-per-page', String(n))
  } catch {
    // Storage can be unavailable in private/embedded contexts; paging still works.
  }
}

export function useOutboundPage() {
  const query = reactive({ q: '', batch: '' })
  const page = ref(1)
  const limit = ref(savedLimit())
  const items = ref<OutboundListRow[]>([])
  const total = ref(0)
  const counts = reactive<OutboundPageCounts>({
    total: 0,
    testable: 0,
    selectable: 0,
    filteredTestable: 0,
    filteredSelectable: 0,
  })
  const nextCursor = ref('')
  const revision = ref('')
  const loading = ref(false)
  const error = ref('')
  const errorCode = ref('')
  const onlineIds = ref<number[]>([])

  let pageSeq = 0
  let onlineSeq = 0
  let destroyed = false
  let running = false
  let pollTimer: ReturnType<typeof setInterval> | null = null

  function activeQuery(): Pick<OutboundPageQuery, 'q' | 'batch'> {
    return { q: query.q, batch: query.batch }
  }

  // Online state is requested for the ids of the current page only. Polling
  // this separately from the page revision short-circuit means an unchanged
  // page still updates its online tags.
  async function loadOnlines(): Promise<void> {
    const ids = items.value.map(item => item.id).filter(id => Number.isInteger(id) && id > 0)
    const seq = ++onlineSeq
    if (ids.length === 0) {
      onlineIds.value = []
      return
    }
    try {
      const msg = await outboundApi.onlines(ids)
      if (destroyed || seq !== onlineSeq) return
      if (!msg.success || !msg.obj) return
      const allowed = new Set(ids)
      const online = Array.isArray(msg.obj.online)
        ? msg.obj.online.map(Number).filter(id => Number.isInteger(id) && allowed.has(id))
        : []
      onlineIds.value = online
    } catch {
      // A failed online poll keeps the previous page's markers until the next
      // bounded poll; it must not fall back to the full onlines endpoint.
    }
  }

  async function loadPage(opts: { poll?: boolean } = {}): Promise<OutboundPageResult> {
    if (opts.poll && (destroyed || loading.value || (typeof document !== 'undefined' && document.visibilityState === 'hidden'))) {
      return { ok: true, stale: true }
    }
    const seq = ++pageSeq
    if (!opts.poll) loading.value = true
    try {
      let targetPage = page.value
      for (let attempt = 0; attempt < 2; attempt++) {
        const request: OutboundPageQuery = {
          limit: limit.value,
          page: targetPage,
          sort: 'id',
          order: 'asc',
          ...activeQuery(),
        }
        if (opts.poll && revision.value) request.rev = revision.value
        const msg = await outboundApi.page(request)
        if (destroyed || seq !== pageSeq) return { ok: false, stale: true }
        if (!msg.success || !msg.obj) {
          const detail = clientError(msg, 'load')
          error.value = detail.message
          errorCode.value = detail.code
          // Keep the previous valid page while a transient load/poll fails.
          return { ok: false, msg }
        }
        const data = msg.obj
        if (data.unchanged) {
          if (typeof data.revision === 'string' && data.revision) revision.value = data.revision
          await loadOnlines()
          return { ok: true, unchanged: true, data }
        }
        const list = Array.isArray(data.items) ? data.items : []
        if (list.length === 0 && data.total > 0 && targetPage > 1) {
          // Deleting the last row of a page lands on the previous/last valid page.
          targetPage = Math.max(1, Math.min(targetPage - 1, Math.ceil(data.total / limit.value)))
          page.value = targetPage
          continue
        }
        items.value = list
        total.value = Number(data.total) || 0
        counts.total = Number(data.counts?.total) || 0
        counts.testable = Number(data.counts?.testable) || 0
        counts.selectable = Number(data.counts?.selectable) || 0
        counts.filteredTestable = Number(data.counts?.filteredTestable) || 0
        counts.filteredSelectable = Number(data.counts?.filteredSelectable) || 0
        nextCursor.value = typeof data.nextCursor === 'string' ? data.nextCursor : ''
        revision.value = typeof data.revision === 'string' ? data.revision : ''
        error.value = ''
        errorCode.value = ''
        await loadOnlines()
        return { ok: true, data }
      }
      return { ok: false }
    } catch (e) {
      if (destroyed || seq !== pageSeq) return { ok: false, stale: true }
      error.value = String(e)
      return { ok: false }
    } finally {
      if (seq === pageSeq) loading.value = false
    }
  }

  async function refreshPage(): Promise<OutboundPageResult> {
    return loadPage()
  }

  async function poll(): Promise<OutboundPageResult> {
    return loadPage({ poll: true })
  }

  async function setFilter(next: Partial<{ q: string, batch: string }>): Promise<OutboundPageResult> {
    const q = next.q !== undefined ? next.q : query.q
    const batch = next.batch !== undefined ? next.batch : query.batch
    if (q === query.q && batch === query.batch) return { ok: true }
    query.q = q
    query.batch = batch
    page.value = 1
    return loadPage()
  }

  async function setSearch(q: string): Promise<OutboundPageResult> {
    return setFilter({ q })
  }

  async function setPageSize(size: number): Promise<OutboundPageResult> {
    const next = normalizeOutboundPageLimit(size)
    if (next === limit.value) return { ok: true }
    limit.value = next
    persistLimit(next)
    page.value = 1
    return loadPage()
  }

  async function goToPage(nextPage: number): Promise<OutboundPageResult> {
    const target = Math.max(1, Math.floor(nextPage))
    if (target === page.value) return { ok: true }
    page.value = target
    return loadPage()
  }

  async function selection(
    scope: OutboundSelectionRequest['scope'],
    filter?: Pick<OutboundPageQuery, 'q' | 'batch'>,
  ): Promise<{ ok: boolean, items?: OutboundListRow[], total?: number }> {
    const body: OutboundSelectionRequest = { scope }
    const source = filter ?? activeQuery()
    const batch = (source.batch ?? '').trim()
    const q = (source.q ?? '').trim()
    if (batch) body.batch = source.batch
    else if (q) body.q = source.q
    const msg = await outboundApi.selection(body)
    if (destroyed) return { ok: false }
    if (!msg.success || !msg.obj) {
      const detail = clientError(msg, 'selection')
      error.value = detail.message
      errorCode.value = detail.code
      return { ok: false }
    }
    return { ok: true, items: Array.isArray(msg.obj.items) ? msg.obj.items : [], total: Number(msg.obj.total) || 0 }
  }

  function startPolling(): void {
    if (destroyed || !running) return
    if (pollTimer !== null) return
    pollTimer = setInterval(() => { void poll() }, OUTBOUND_POLL_INTERVAL_MS)
  }

  function stopPolling(): void {
    if (pollTimer !== null) {
      clearInterval(pollTimer)
      pollTimer = null
    }
  }

  function onVisibilityChange(): void {
    if (destroyed || !running) return
    if (typeof document !== 'undefined' && document.visibilityState === 'visible') {
      startPolling()
      void poll()
    } else {
      stopPolling()
    }
  }

  async function start(): Promise<OutboundPageResult> {
    running = true
    destroyed = false
    if (typeof document !== 'undefined') {
      document.removeEventListener('visibilitychange', onVisibilityChange)
      document.addEventListener('visibilitychange', onVisibilityChange)
    }
    const result = await loadPage()
    if (!destroyed && running) startPolling()
    return result
  }

  function stop(): void {
    running = false
    destroyed = true
    pageSeq++
    onlineSeq++
    stopPolling()
    if (typeof document !== 'undefined') document.removeEventListener('visibilitychange', onVisibilityChange)
    loading.value = false
    onlineIds.value = []
  }

  return {
    query,
    page,
    limit,
    items,
    total,
    counts,
    nextCursor,
    revision,
    loading,
    error,
    errorCode,
    onlineIds,
    loadPage,
    refreshPage,
    poll,
    refreshOnlines: loadOnlines,
    setFilter,
    setSearch,
    setPageSize,
    goToPage,
    selection,
    start,
    stop,
  }
}
