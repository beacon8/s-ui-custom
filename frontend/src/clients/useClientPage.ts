import { reactive, ref, computed, watch, type Ref } from 'vue'
import { push } from 'notivue'
import { i18n } from '@/locales'
import Data from '@/store/modules/data'
import clientApi, {
  IdempotencyGuard,
  buildClientFilter,
  clientError,
  isDependencyUnavailable,
  isRuntimeClientQuery,
  isRuntimeSnapshot,
  isSelectionUnavailable,
  isUnknownOutcome,
  normalizePageLimit,
  stableStringify,
  type ClientErrorDetail,
} from '@/clients/api'
import type {
  ClientApply,
  ClientBatchRequest,
  ClientBatchResult,
  ClientFilter,
  ClientFilterMatch,
  ClientFilterState,
  ClientFilterUsage,
  ClientPageRow,
  ClientSelection,
  ClientSortKey,
  ClientSortOrder,
  ClientWriteResult,
} from '@/types/clients'

export interface ClientPageFilterDraft {
  q: string
  match: ClientFilterMatch
  text: string
  // null = all groups (omitted), '' = ungrouped, '-' = literal group name.
  group: string | null
  state: ClientFilterState
  usage: ClientFilterUsage
}

export interface ClientPageResult {
  ok: boolean
  stale?: boolean
  msg?: unknown
  detail?: ClientErrorDetail
  data?: unknown
}

export interface BatchTargetInfo {
  target: { ids?: number[]; selectionId?: string; excludeIds?: number[] }
  count: number
  snapshotExcludes: number
}

function emptyFilter(): ClientPageFilterDraft {
  return { q: '', match: 'contains', text: '', group: null, state: 'all', usage: 'all' }
}

function positiveIds(ids: (number | string)[]): number[] {
  const out: number[] = []
  const seen = new Set<number>()
  for (const raw of ids) {
    const id = Number(raw)
    if (!Number.isInteger(id) || id <= 0 || seen.has(id)) continue
    seen.add(id)
    out.push(id)
  }
  return out
}

function savedLimit(): number {
  try {
    return normalizePageLimit(localStorage.getItem('items-per-page'))
  } catch {
    return 50
  }
}

function persistLimit(n: number): void {
  try {
    localStorage.setItem('items-per-page', String(n))
  } catch {
    // Storage can be unavailable in private/embedded contexts; paging still works.
  }
}

export function useClientPage() {
  const filter = reactive<ClientPageFilterDraft>(emptyFilter())
  const page = ref(1)
  const limit = ref(savedLimit())
  const sort = ref<ClientSortKey>('id')
  const order = ref<ClientSortOrder>('asc')

  const items = ref<ClientPageRow[]>([])
  const total = ref(0)
  const counts = reactive({ expired: 0, expiring: 0, quota: 0 })
  const sampledAt = ref(0)
  const runtimeSampledAt = ref(0)
  // Opaque URL-safe credential from the current runtime page snapshot.
  // Empty for static queries, first runtime pages, stale/old-service results.
  const runtimeSnapshot = ref('')
  const runtimeSnapshotStale = ref(false)
  const nextCursor = ref('')
  const loading = ref(false)
  const error = ref('')
  const errorCode = ref('')

  const selectedIds = ref<number[]>([])
  const snapshot = ref<ClientSelection | null>(null)
  const excludeIds = ref<number[]>([])
  const toggling = reactive<Record<number, boolean>>({})
  const deleting = reactive<Record<number, boolean>>({})

  let pageSeq = 0
  let runtimeSeq = 0
  let selectionSeq = 0
  let selectionEpoch = 0
  const pendingReplays = new Map<string, {
    key: string
    fingerprint: string
    selectionId: string
    excludeIds: number[]
  }>()
  let dataVersion = 0
  let runtimeInFlight = false
  let runtimeTimer: ReturnType<typeof setInterval> | null = null
  let destroyed = false
  let running = false
  let stopRevisionWatch: (() => void) | null = null
  const batchGuards = new Map<string, IdempotencyGuard>()

  const filterKey = computed(() => JSON.stringify(buildClientFilter(filter)))
  const runtimeQuery = computed(() => isRuntimeClientQuery(filter.state, sort.value))
  const selectedCount = computed(() => selectedIds.value.length)
  const snapshotCount = computed(() => snapshot.value
    ? Math.max(0, snapshot.value.count - excludeIds.value.length)
    : 0)
  const hasExplicitSelection = computed(() => selectedIds.value.length > 0)
  const hasSnapshot = computed(() => snapshot.value !== null)

  function activeFilter(): ClientFilter {
    return buildClientFilter(filter) as ClientFilter
  }

  function selectionActive(): boolean {
    return snapshot.value !== null || selectedIds.value.length > 0
  }

  function snapshotExpired(): boolean {
    return snapshot.value !== null && Date.now() / 1000 >= snapshot.value.expiresAt
  }

  function sameNumberList(a: number[] | undefined, b: number[]): boolean {
    if (!a || a.length !== b.length) return false
    return a.every((value, index) => value === b[index])
  }

  function hasPendingReplayForSnapshot(selectionId: string, excludes: number[]): boolean {
    for (const record of pendingReplays.values()) {
      if (record.selectionId === selectionId && sameNumberList(record.excludeIds, excludes)) return true
    }
    return false
  }

  function targetInfo(includeExpired = false): BatchTargetInfo | null {
    if (snapshot.value) {
      const expired = snapshotExpired()
      const retryable = expired && hasPendingReplayForSnapshot(snapshot.value.selectionId, excludeIds.value)
      if (expired && !includeExpired && !retryable) return null
      return {
        target: { selectionId: snapshot.value.selectionId, excludeIds: excludeIds.value.slice() },
        count: snapshotCount.value,
        snapshotExcludes: excludeIds.value.length,
      }
    }
    if (selectedIds.value.length > 0) {
      const ids = selectedIds.value.slice()
      return { target: { ids }, count: ids.length, snapshotExcludes: 0 }
    }
    return null
  }

  function runtimeSnapshotStaleDetail(): ClientErrorDetail {
    return {
      code: 'RUNTIME_SNAPSHOT_STALE',
      message: i18n.global.t('client.runtimeSnapshotStale'),
      ids: [],
      fields: [],
      raw: null,
    }
  }

  function runtimeSnapshotLimitDetail(): ClientErrorDetail {
    return {
      code: 'RUNTIME_SNAPSHOT_LIMIT',
      message: i18n.global.t('client.runtimeSnapshotLimit'),
      ids: [],
      fields: [],
      raw: null,
    }
  }

  function markRuntimeSnapshotStale(): void {
    runtimeSnapshot.value = ''
    runtimeSnapshotStale.value = true
    invalidateSelectionRequests()
  }

  function selectionContextKey(): string {
    return [
      filterKey.value,
      sort.value,
      order.value,
      String(limit.value),
      isRuntimeClientQuery(filter.state, sort.value) ? 'runtime' : 'static',
      runtimeSnapshot.value,
      runtimeSnapshotStale.value ? 'stale' : 'fresh',
    ].join('|')
  }

  function invalidateSelectionRequests(): void {
    selectionEpoch++
  }

  function clearSelection(): void {
    invalidateSelectionRequests()
    pendingReplays.clear()
    selectedIds.value = []
    snapshot.value = null
    excludeIds.value = []
  }

  function clearSnapshot(): void {
    invalidateSelectionRequests()
    pendingReplays.clear()
    snapshot.value = null
    excludeIds.value = []
  }

  function setSelectedIds(keys: (string | number)[]): void {
    // Picking rows explicitly always switches to explicit-ID mode; a frozen
    // filter snapshot and explicit IDs are mutually exclusive targets.
    invalidateSelectionRequests()
    pendingReplays.clear()
    if (snapshot.value) {
      snapshot.value = null
      excludeIds.value = []
    }
    selectedIds.value = positiveIds(keys)
  }

  function setExcludeIds(ids: (number | string)[]): void {
    const next = positiveIds(ids)
    if (!sameNumberList(excludeIds.value, next)) pendingReplays.clear()
    excludeIds.value = next
  }

  function setSnapshot(next: ClientSelection | null): void {
    invalidateSelectionRequests()
    pendingReplays.clear()
    if (!next) {
      snapshot.value = null
      excludeIds.value = []
      return
    }
    selectedIds.value = []
    excludeIds.value = []
    snapshot.value = next
  }

  async function createSelection(
    filterInput: ClientFilter | Record<string, unknown>,
    runtimeSnapshotArg?: string,
  ): Promise<{ ok: boolean, snapshot?: ClientSelection, detail?: ClientErrorDetail, stale?: boolean }> {
    let built: Record<string, unknown>
    try {
      built = buildClientFilter(filterInput as ClientFilter)
    } catch (e) {
      const message = e instanceof Error ? e.message : String(e)
      return { ok: false, detail: { code: 'INVALID_FILTER', message, ids: [], fields: [], raw: null } }
    }
    let snapshotArg = runtimeSnapshotArg
    if (snapshotArg === undefined && built.state === 'online') {
      if (!isRuntimeSnapshot(runtimeSnapshot.value) || runtimeSnapshotStale.value) {
        return { ok: false, detail: runtimeSnapshotStaleDetail() }
      }
      snapshotArg = runtimeSnapshot.value
    }
    if (snapshotArg !== undefined && !isRuntimeSnapshot(snapshotArg)) {
      return { ok: false, detail: runtimeSnapshotStaleDetail() }
    }
    const msg = await clientApi.selection(built, snapshotArg)
    if (destroyed) return { ok: false, stale: true }
    if (!msg.success || !msg.obj) {
      const detail = clientError(msg, 'selection')
      if (detail.code === 'RUNTIME_SNAPSHOT_STALE') return { ok: false, detail: runtimeSnapshotStaleDetail() }
      if (detail.code === 'RUNTIME_SNAPSHOT_LIMIT') return { ok: false, detail: runtimeSnapshotLimitDetail() }
      return { ok: false, detail }
    }
    return { ok: true, snapshot: msg.obj }
  }

  async function freezeFilterSnapshot(extraFilter?: Partial<ClientFilter>): Promise<{ ok: boolean, snapshot?: ClientSelection, detail?: ClientErrorDetail, stale?: boolean }> {
    const requestSeq = ++selectionSeq
    const epoch = selectionEpoch
    const keyAtStart = filterKey.value
    const contextAtStart = selectionContextKey()
    let payload: ClientFilter
    try {
      payload = extraFilter ? { ...activeFilter(), ...extraFilter } : activeFilter()
    } catch (e) {
      const message = e instanceof Error ? e.message : String(e)
      return { ok: false, detail: { code: 'INVALID_FILTER', message, ids: [], fields: [], raw: null } }
    }
    let runtimeSnapshotArg: string | undefined
    const needsRuntimeSnapshot = isRuntimeClientQuery(payload.state, sort.value)
    if (needsRuntimeSnapshot) {
      if (!isRuntimeSnapshot(runtimeSnapshot.value) || runtimeSnapshotStale.value) {
        const detail = runtimeSnapshotStaleDetail()
        error.value = detail.message
        errorCode.value = detail.code
        return { ok: false, detail }
      }
      runtimeSnapshotArg = runtimeSnapshot.value
    }
    const result = await createSelection(payload, runtimeSnapshotArg)
    if (destroyed || requestSeq !== selectionSeq || epoch !== selectionEpoch
      || filterKey.value !== keyAtStart || contextAtStart !== selectionContextKey()) {
      return { ok: false, stale: true }
    }
    if (!result.ok || !result.snapshot) {
      if (result.detail) {
        if (result.detail.code === 'RUNTIME_SNAPSHOT_STALE' || result.detail.code === 'RUNTIME_SNAPSHOT_LIMIT') {
          markRuntimeSnapshotStale()
        }
        error.value = result.detail.message
        errorCode.value = result.detail.code
      }
      return result
    }
    // A stale/unusable snapshot from a previous filter must never survive.
    pendingReplays.clear()
    selectedIds.value = []
    excludeIds.value = []
    snapshot.value = result.snapshot
    selectionEpoch++
    return result
  }

  async function loadPageInternal(runtimeFirstRefresh = false): Promise<ClientPageResult> {
    const seq = ++pageSeq
    loading.value = true
    try {
      let targetPage = runtimeFirstRefresh ? 1 : page.value
      for (let attempt = 0; attempt < 2; attempt++) {
        const queryIsRuntime = isRuntimeClientQuery(filter.state, sort.value)
        let snapshotForRequest = ''
        if (queryIsRuntime) {
          if (runtimeFirstRefresh) {
            // Active runtime refresh starts a brand-new first-page snapshot.
            snapshotForRequest = ''
          } else if (isRuntimeSnapshot(runtimeSnapshot.value) && !runtimeSnapshotStale.value) {
            snapshotForRequest = runtimeSnapshot.value
          } else if (targetPage > 1) {
            // Old services or an already stale snapshot must never issue an
            // uncertain page request without the matching credential.
            markRuntimeSnapshotStale()
            const detail = runtimeSnapshotStaleDetail()
            error.value = detail.message
            errorCode.value = detail.code
            return { ok: false, detail }
          }
        }
        const msg = await clientApi.page({
          ...activeFilter(),
          limit: limit.value,
          page: targetPage,
          sort: sort.value,
          order: order.value,
          ...(snapshotForRequest ? { runtimeSnapshot: snapshotForRequest } : {}),
        })
        if (destroyed || seq !== pageSeq) return { ok: false, stale: true }
        if (!msg.success || !msg.obj) {
          const detail = clientError(msg, 'load')
          if (detail.code === 'RUNTIME_SNAPSHOT_STALE' || detail.code === 'RUNTIME_SNAPSHOT_LIMIT') {
            if (!runtimeFirstRefresh) markRuntimeSnapshotStale()
            const safe = detail.code === 'RUNTIME_SNAPSHOT_LIMIT'
              ? runtimeSnapshotLimitDetail()
              : runtimeSnapshotStaleDetail()
            error.value = safe.message
            errorCode.value = safe.code
            return { ok: false, detail: safe }
          }
          error.value = detail.message
          errorCode.value = detail.code
          // Keep the previous valid rows/total/counts; never replace with mock
          // zeros or locally sorted data.
          return { ok: false, msg, detail }
        }
        const data = msg.obj
        let snapshotMissing = false
        if (queryIsRuntime) {
          if (isRuntimeSnapshot(data.runtimeSnapshot)) {
            runtimeSnapshot.value = data.runtimeSnapshot
            runtimeSnapshotStale.value = false
          } else {
            // Older service without the credential: the current page may be
            // read, but cross-page paging/selection stays blocked until refresh.
            markRuntimeSnapshotStale()
            snapshotMissing = true
          }
        } else {
          runtimeSnapshot.value = ''
          runtimeSnapshotStale.value = false
        }
        const empty = !Array.isArray(data.items) || data.items.length === 0
        if (empty && data.total > 0 && targetPage > 1) {
          // Deleting the last row of a page must land on the previous/last
          // valid page rather than showing a misleading empty page.
          targetPage = Math.max(1, Math.min(targetPage - 1, Math.ceil(data.total / limit.value)))
          page.value = targetPage
          continue
        }
        page.value = targetPage
        items.value = (data.items ?? []).map(row => ({ ...row, runtime: row.runtime ?? null }))
        total.value = data.total ?? 0
        counts.expired = data.counts?.expired ?? 0
        counts.expiring = data.counts?.expiring ?? 0
        counts.quota = data.counts?.quota ?? 0
        sampledAt.value = data.sampledAt ?? 0
        // A page carries its own snapshot time; never let a previous page's
        // runtime sampledAt label this page's rows.
        runtimeSampledAt.value = data.sampledAt ?? 0
        nextCursor.value = data.nextCursor ?? ''
        error.value = ''
        errorCode.value = ''
        if (snapshotMissing) {
          const detail = runtimeSnapshotStaleDetail()
          error.value = detail.message
          errorCode.value = detail.code
        }
        // Invalidate any runtime request belonging to the previous page so
        // its late success/failure cannot apply here. The in-flight slot is
        // owned by the real request and released only in its finally; a new
        // poll starts on the next regular tick after that request settles.
        runtimeSeq++
        dataVersion++
        return { ok: true, data }
      }
      return { ok: false }
    } catch (e) {
      if (destroyed || seq !== pageSeq) return { ok: false, stale: true }
      error.value = String(e)
      return { ok: false, detail: { code: '', message: String(e), ids: [], fields: [], raw: null } }
    } finally {
      if (seq === pageSeq) loading.value = false
    }
  }

  async function loadPage(): Promise<ClientPageResult> {
    return loadPageInternal(false)
  }

  async function refreshPage(): Promise<ClientPageResult> {
    if (!isRuntimeClientQuery(filter.state, sort.value)) return loadPage()
    // Invalidate old page loads and in-flight runtime polls up front; the
    // displayed page/rows/times/token stay untouched until a new first-page
    // snapshot is actually applied. Frozen selection/excludes are preserved.
    runtimeSeq++
    dataVersion++
    invalidateSelectionRequests()
    return loadPageInternal(true)
  }

  function runtimeUnavailableDetail(): ClientErrorDetail {
    // Fixed local safe code/message only; never forward server error text,
    // request/response details or credentials.
    return {
      code: 'RUNTIME_UNAVAILABLE',
      message: i18n.global.t('client.runtimeUnavailable'),
      ids: [],
      fields: [],
      raw: null,
    }
  }

  function isCurrentRuntimeRequest(seq: number, version: number): boolean {
    return !destroyed && seq === runtimeSeq && version === dataVersion
  }

  function markRuntimeUnavailable(): void {
    // Keep rows, usage, timestamps, selection/edits/filters untouched; only
    // the authoritative per-page runtime becomes unavailable.
    items.value = items.value.map(row => ({ ...row, runtime: null }))
    runtimeSampledAt.value = 0
  }

  async function refreshRuntime(): Promise<ClientPageResult> {
    if (destroyed || loading.value || (typeof document !== 'undefined' && document.visibilityState === 'hidden')) {
      return { ok: true, stale: true }
    }
    const ids = items.value.map(row => row.id).slice(0, 100)
    if (!ids.length) return { ok: true }
    // Single-flight occupancy belongs to the real POST until its finally. A
    // stale page/hidden transition only disables write-back.
    if (runtimeInFlight) return { ok: true, stale: true }
    const seq = ++runtimeSeq
    const version = dataVersion
    runtimeInFlight = true
    try {
      const msg = await clientApi.runtime(ids)
      if (!isCurrentRuntimeRequest(seq, version)) {
        return { ok: false, stale: true }
      }
      if (!msg.success || !msg.obj) {
        markRuntimeUnavailable()
        return { ok: false, detail: runtimeUnavailableDetail() }
      }
      // null marks an ambiguous duplicate ID; later repetitions stay null and
      // can never restore an item (no last-writer-wins).
      const byId = new Map<number, NonNullable<typeof msg.obj.items>[number] | null>()
      for (const item of Array.isArray(msg.obj.items) ? msg.obj.items : []) {
        if (!item) continue
        // Data contract: IDs are JSON numbers; reject true, [1], "1", floats
        // and other coercions instead of letting Number() map them to a row.
        const id = item.id
        if (typeof id !== 'number' || !Number.isSafeInteger(id) || id <= 0) continue
        if (byId.has(id)) {
          byId.set(id, null)
          continue
        }
        byId.set(id, item)
      }
      items.value = items.value.map(row => {
        const item = byId.get(row.id)
        // Missing ID and ambiguous duplicate both make only this row's
        // runtime unavailable without touching its usage fields.
        if (!item) return { ...row, runtime: null }
        const next: ClientPageRow = { ...row, runtime: item.runtime ?? null }
        if (Object.hasOwn(item, 'up')) next.up = item.up
        if (Object.hasOwn(item, 'down')) next.down = item.down
        if (Object.hasOwn(item, 'totalUp')) next.totalUp = item.totalUp
        if (Object.hasOwn(item, 'totalDown')) next.totalDown = item.totalDown
        if (Object.hasOwn(item, 'onlineAt')) next.onlineAt = item.onlineAt
        return next
      })
      runtimeSampledAt.value = msg.obj.sampledAt ?? 0
      return { ok: true, data: msg.obj }
    } catch {
      if (!isCurrentRuntimeRequest(seq, version)) {
        return { ok: false, stale: true }
      }
      markRuntimeUnavailable()
      return { ok: false, detail: runtimeUnavailableDetail() }
    } finally {
      // Sole executor releases the single-flight slot, even when its page
      // generation became stale. No other path clears runtimeInFlight.
      runtimeInFlight = false
    }
  }

  function startRuntimePolling(): void {
    if (destroyed || !running) return
    if (runtimeTimer !== null) return
    void refreshRuntime()
    runtimeTimer = setInterval(() => { void refreshRuntime() }, 2000)
  }

  function stopRuntimePolling(): void {
    if (runtimeTimer !== null) {
      clearInterval(runtimeTimer)
      runtimeTimer = null
    }
    runtimeSeq++
  }

  function onVisibilityChange(): void {
    if (destroyed || !running) return
    if (typeof document !== 'undefined' && document.visibilityState === 'visible') {
      startRuntimePolling()
    } else {
      stopRuntimePolling()
    }
  }

  async function handleRevisionChange(): Promise<void> {
    if (destroyed || !running) return
    await loadPage()
    await refreshRuntime()
  }

  async function start(): Promise<ClientPageResult> {
    running = true
    destroyed = false
    if (typeof document !== 'undefined') document.addEventListener('visibilitychange', onVisibilityChange)
    if (!stopRevisionWatch) {
      stopRevisionWatch = watch(() => Data().clientRevision, (rev, old) => {
        if (rev !== old) void handleRevisionChange()
      })
    }
    const result = await loadPage()
    // stop()/unmount may happen while loadPage is awaiting; never rebuild an
    // interval or issue a runtime poll for a disposed page.
    if (!destroyed && running && (typeof document === 'undefined' || document.visibilityState !== 'hidden')) {
      startRuntimePolling()
    }
    return result
  }

  function stop(): void {
    running = false
    destroyed = true
    pageSeq++
    selectionSeq++
    selectionEpoch++
    pendingReplays.clear()
    stopRuntimePolling()
    if (typeof document !== 'undefined') document.removeEventListener('visibilitychange', onVisibilityChange)
    if (stopRevisionWatch) {
      stopRevisionWatch()
      stopRevisionWatch = null
    }
    loading.value = false
  }

  function notifyFailure(detail: ClientErrorDetail, fallbackKey = 'failed'): void {
    const message = detail.message || i18n.global.t(fallbackKey)
    push.error({ title: i18n.global.t(fallbackKey), message })
  }

  function notifyDependencyOrSelection(detail: ClientErrorDetail): boolean {
    if (detail.code === 'DEPENDENCY_UNAVAILABLE') {
      push.error({ title: i18n.global.t('failed'), message: detail.message || i18n.global.t('client.runtimeUnavailable') })
      return true
    }
    if (detail.code === 'RUNTIME_SNAPSHOT_STALE') {
      push.error({ title: i18n.global.t('failed'), message: detail.message || i18n.global.t('client.runtimeSnapshotStale') })
      return true
    }
    if (detail.code === 'RUNTIME_SNAPSHOT_LIMIT') {
      push.error({ title: i18n.global.t('failed'), message: detail.message || i18n.global.t('client.runtimeSnapshotLimit') })
      return true
    }
    if (isSelectionUnavailable({ success: false, msg: detail.message, obj: detail.raw })) {
      clearSnapshot()
      push.error({ title: i18n.global.t('failed'), message: detail.message || i18n.global.t('client.selectionExpired') })
      return true
    }
    return false
  }

  // Apply a filter/sort/page mutation; on any failure the previous valid UI
  // state (filter, page, selection, rows) is kept intact.
  async function mutateQuery(
    mutate: () => void,
    opts: { clearSelection?: boolean, revertSelection?: boolean, newQuery?: boolean } = {},
  ): Promise<ClientPageResult> {
    const previous = {
      filter: { ...filter },
      page: page.value,
      limit: limit.value,
      sort: sort.value,
      order: order.value,
      selectedIds: selectedIds.value.slice(),
      snapshot: snapshot.value,
      excludeIds: excludeIds.value.slice(),
      runtimeSnapshot: runtimeSnapshot.value,
      runtimeSnapshotStale: runtimeSnapshotStale.value,
    }
    mutate()
    if (opts.newQuery) {
      runtimeSnapshot.value = ''
      runtimeSnapshotStale.value = false
      invalidateSelectionRequests()
    }
    if (opts.clearSelection !== false) clearSelection()
    const result = await loadPage()
    if (!result.ok) {
      if (result.stale) return result
      Object.assign(filter, previous.filter)
      page.value = previous.page
      sort.value = previous.sort
      order.value = previous.order
      limit.value = previous.limit
      persistLimit(previous.limit)
      if (opts.newQuery && result.detail?.code !== 'RUNTIME_SNAPSHOT_STALE') {
        runtimeSnapshot.value = previous.runtimeSnapshot
        runtimeSnapshotStale.value = previous.runtimeSnapshotStale
      }
      if (opts.revertSelection) {
        selectedIds.value = previous.selectedIds
        snapshot.value = previous.snapshot
        excludeIds.value = previous.excludeIds
      }
      if (result.detail && !notifyDependencyOrSelection(result.detail)) {
        notifyFailure(result.detail)
      }
    }
    return result
  }

  async function setSearch(q: string): Promise<ClientPageResult> {
    if (filter.q === q) return { ok: true }
    return mutateQuery(() => {
      filter.q = q
      page.value = 1
    }, { revertSelection: true, newQuery: true })
  }

  async function applyFilter(next: Partial<ClientPageFilterDraft>): Promise<ClientPageResult> {
    const same = Object.entries(next).every(([key, value]) => filter[key as keyof ClientPageFilterDraft] === value)
    if (same) return { ok: true }
    return mutateQuery(() => {
      Object.assign(filter, next)
      page.value = 1
    }, { revertSelection: true, newQuery: true })
  }

  async function clearFilterState(): Promise<ClientPageResult> {
    return mutateQuery(() => {
      Object.assign(filter, emptyFilter())
      page.value = 1
    }, { revertSelection: true, newQuery: true })
  }

  async function toggleUsageFilter(key: ClientFilterUsage): Promise<ClientPageResult> {
    const next: ClientFilterUsage = filter.usage === key ? 'all' : key
    return applyFilter({ usage: next })
  }

  async function setSort(key: ClientSortKey, nextOrder: ClientSortOrder): Promise<ClientPageResult> {
    if (sort.value === key && order.value === nextOrder) return { ok: true }
    return mutateQuery(() => {
      sort.value = key
      order.value = nextOrder
      page.value = 1
    }, { clearSelection: false, newQuery: true })
  }

  async function setPageSize(size: number): Promise<ClientPageResult> {
    const next = normalizePageLimit(size)
    if (next === limit.value) return { ok: true }
    persistLimit(next)
    return mutateQuery(() => {
      limit.value = next
      page.value = 1
    }, { clearSelection: false, newQuery: true })
  }

  async function goToPage(nextPage: number): Promise<ClientPageResult> {
    const target = Math.max(1, Math.floor(nextPage))
    if (target === page.value) return { ok: true }
    if (isRuntimeClientQuery(filter.state, sort.value)
      && (runtimeSnapshotStale.value || !isRuntimeSnapshot(runtimeSnapshot.value))) {
      markRuntimeSnapshotStale()
      const detail = runtimeSnapshotStaleDetail()
      error.value = detail.message
      errorCode.value = detail.code
      notifyDependencyOrSelection(detail)
      return { ok: false, detail }
    }
    return mutateQuery(() => {
      page.value = target
    }, { clearSelection: false })
  }

  async function toggleEnable(row: ClientPageRow, enable: boolean): Promise<{ ok: boolean, msg?: unknown, detail?: ClientErrorDetail, result?: ClientWriteResult }> {
    if (toggling[row.id] || row.enable === enable) return { ok: true }
    toggling[row.id] = true
    try {
      // One diff write, no detail prefetch: the paged row already holds the ID
      // and the switch target.
      const msg = await clientApi.patch(row.id, { enable })
      if (!msg.success || !msg.obj) {
        const detail = clientError(msg, 'failed')
        notifyFailure(detail)
        return { ok: false, msg, detail }
      }
      const result = msg.obj
      const changes = result.changes ?? {}
      const index = items.value.findIndex(item => item.id === row.id)
      if (index >= 0) {
        items.value[index] = {
          ...items.value[index],
          ...(Object.hasOwn(changes, 'enable') ? { enable: Boolean(changes.enable) } : { enable }),
        }
      }
      if (result.apply?.state === 'failed') {
        push.error({ title: i18n.global.t('failed'), message: result.apply.error || i18n.global.t('client.applyFailed') })
      } else if (result.apply?.state === 'pending') {
        push.success({ title: i18n.global.t('success'), message: i18n.global.t('client.applyPendingSaved') })
      } else {
        push.success({ title: i18n.global.t('success'), message: i18n.global.t('actions.edit') })
      }
      // Membership can change under a state filter; refresh only the page.
      if (filter.state !== 'all') await loadPage()
      return { ok: true, msg, result }
    } finally {
      delete toggling[row.id]
    }
  }

  async function deleteClient(id: number): Promise<{ ok: boolean, msg?: unknown, detail?: ClientErrorDetail }> {
    if (deleting[id]) return { ok: false }
    deleting[id] = true
    try {
      const msg = await clientApi.remove(id)
      if (!msg.success) {
        const detail = clientError(msg, 'failed')
        notifyFailure(detail)
        return { ok: false, msg, detail }
      }
      selectedIds.value = selectedIds.value.filter(value => value !== id)
      excludeIds.value = excludeIds.value.filter(value => value !== id)
      if (items.value.length === 1 && page.value > 1) {
        page.value -= 1
      }
      await loadPage()
      const apply = msg.obj?.apply
      if (apply?.state === 'failed') {
        push.error({ title: i18n.global.t('failed'), message: apply.error || i18n.global.t('client.applyFailed') })
      } else if (apply?.state === 'pending') {
        push.success({ title: i18n.global.t('success'), message: i18n.global.t('client.applyPendingSaved') })
      } else {
        push.success({ title: i18n.global.t('success'), message: i18n.global.t('actions.del') })
      }
      return { ok: true, msg }
    } finally {
      delete deleting[id]
    }
  }

  function guardFor(action: string): IdempotencyGuard {
    let guard = batchGuards.get(action)
    if (!guard) {
      guard = new IdempotencyGuard()
      batchGuards.set(action, guard)
    }
    return guard
  }

  async function runBatch(
    action: ClientBatchRequest['action'],
    params: Record<string, unknown>,
    guard?: IdempotencyGuard,
    targetOverride?: BatchTargetInfo | null,
  ): Promise<{ ok: boolean, msg?: unknown, detail?: ClientErrorDetail, result?: ClientBatchResult }> {
    let request: ClientBatchRequest
    let selectionId: string | undefined
    let excludes: number[] = []
    if (action === 'create') {
      request = { action, params }
    } else {
      const info = targetOverride ?? targetInfo(true)
      if (!info) {
        if (snapshot.value && snapshotExpired()) {
          clearSnapshot()
          push.error({ title: i18n.global.t('failed'), message: i18n.global.t('client.selectionExpired') })
        }
        return { ok: false, detail: { code: 'NO_TARGET', message: i18n.global.t('bulk.missingTarget'), ids: [], fields: [], raw: null } }
      }
      if (info.snapshotExcludes > 0 && info.count <= 0) {
        return { ok: false, detail: { code: 'NO_TARGET', message: i18n.global.t('bulk.missingTarget'), ids: [], fields: [], raw: null } }
      }
      selectionId = info.target.selectionId
      excludes = info.target.excludeIds ? [...info.target.excludeIds] : []
      request = { target: info.target, action, params }
    }
    const idem = guard ?? guardFor(action)
    const key = idem.keyFor(request)
    const fingerprint = stableStringify(request)
    if (action !== 'create' && selectionId && snapshot.value && snapshot.value.selectionId === selectionId && snapshotExpired()) {
      const replay = pendingReplays.get(key)
      const allowed = !!replay && replay.fingerprint === fingerprint
        && replay.selectionId === selectionId && sameNumberList(replay.excludeIds, excludes)
      if (!allowed) {
        clearSnapshot()
        push.error({ title: i18n.global.t('failed'), message: i18n.global.t('client.selectionExpired') })
        return { ok: false, detail: { code: 'SELECTION_EXPIRED', message: i18n.global.t('client.selectionExpired'), ids: [], fields: [], raw: null } }
      }
    }
    const msg = await clientApi.batch(request, key)
    if (!msg.success || !msg.obj) {
      const detail = clientError(msg, 'failed')
      if (isSelectionUnavailable(msg)) {
        pendingReplays.clear()
        if (!notifyDependencyOrSelection(detail)) notifyFailure(detail)
        return { ok: false, msg, detail }
      }
      if (action !== 'create' && selectionId && isUnknownOutcome(msg)) {
        // The write was sent but its result is unknown. Only the exact same
        // request+key may be replayed; a new snapshot/selection is otherwise
        // required.
        pendingReplays.set(key, { key, fingerprint, selectionId, excludeIds: excludes })
      } else {
        pendingReplays.delete(key)
      }
      notifyFailure(detail)
      return { ok: false, msg, detail }
    }
    pendingReplays.delete(key)
    const result = msg.obj
    const applyState = result.apply?.state
    if (applyState === 'failed') {
      // The database write committed, but core application failed. Do not
      // claim ordinary success and keep the same key so an accidental repeat
      // cannot execute a second logical write.
      push.error({ title: i18n.global.t('failed'), message: result.apply.error || i18n.global.t('client.applyFailed') })
    } else if (applyState === 'pending') {
      push.success({ title: i18n.global.t('success'), message: i18n.global.t('client.applyPendingSaved') })
      idem.reset()
    } else {
      push.success({ title: i18n.global.t('success'), message: i18n.global.t('actions.edit') })
      idem.reset()
    }
    if (snapshot.value && snapshotExpired()) clearSnapshot()
    if (action === 'delete') clearSelection()
    await loadPage()
    await refreshRuntime()
    return { ok: true, msg, result }
  }

  function applyStateLabel(apply?: ClientApply): string {
    switch (apply?.state) {
      case 'applied': return i18n.global.t('client.applyApplied')
      case 'pending': return i18n.global.t('client.applyPending')
      case 'failed': return i18n.global.t('client.applyFailed')
      default: return i18n.global.t('client.applyNotRequired')
    }
  }

  return {
    filter,
    page,
    limit,
    sort,
    order,
    items,
    total,
    counts,
    sampledAt,
    runtimeSampledAt,
    runtimeSnapshot,
    runtimeSnapshotStale,
    runtimeQuery,
    nextCursor,
    loading,
    error,
    errorCode,
    selectedIds,
    snapshot,
    excludeIds,
    selectedCount,
    snapshotCount,
    hasExplicitSelection,
    hasSnapshot,
    toggling,
    deleting,
    filterKey,
    activeFilter,
    selectionActive,
    snapshotExpired,
    targetInfo,
    clearSelection,
    clearSnapshot,
    setSelectedIds,
    setExcludeIds,
    setSnapshot,
    createSelection,
    freezeFilterSnapshot,
    loadPage,
    refreshPage,
    refreshRuntime,
    start,
    stop,
    setSearch,
    applyFilter,
    clearFilter: clearFilterState,
    toggleUsageFilter,
    setSort,
    setPageSize,
    goToPage,
    toggleEnable,
    deleteClient,
    guardFor,
    runBatch,
    applyStateLabel,
    isDependencyUnavailable,
  }
}

export type ClientPageState = ReturnType<typeof useClientPage>
export type PageItemsRef = Ref<ClientPageRow[]>
