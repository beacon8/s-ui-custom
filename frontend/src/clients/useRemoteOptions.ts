import { ref } from 'vue'
import clientApi, { clientError } from '@/clients/api'
import type { ClientOption } from '@/types/clients'

function keyOf(value: number | string): string {
  return String(value)
}

// Remote selector state shared by the filter popover and every client editor.
// Results only ever come from clients/options (id + display name); no full
// inbounds/outbounds/config list is loaded. Sequence numbers discard late
// answers after a newer query started.
export function useRemoteOptions(kind: 'inbound' | 'outbound' | 'group', debounceMs = 250, limit = 50) {
  const options = ref<ClientOption[]>([])
  const loading = ref(false)
  const error = ref('')
  const known = new Map<string, ClientOption>()
  const pinned = new Set<string>()
  let seq = 0
  let timer: ReturnType<typeof setTimeout> | null = null

  function merge(): void {
    const list: ClientOption[] = []
    const seen = new Set<string>()
    for (const key of pinned) {
      const option = known.get(key)
      if (option && !seen.has(key)) {
        seen.add(key)
        list.push(option)
      }
    }
    for (const option of options.value) {
      const key = keyOf(option.value)
      if (seen.has(key)) continue
      seen.add(key)
      list.push(option)
    }
    options.value = list
  }

  async function fetchNow(q = '', ids: (number | string)[] = []): Promise<ClientOption[]> {
    const token = ++seq
    loading.value = true
    error.value = ''
    try {
      const msg = await clientApi.options(kind, q, ids, '', limit)
      if (token !== seq) return options.value
      if (!msg.success || !msg.obj) {
        error.value = clientError(msg, 'options').message
        return options.value
      }
      const items = msg.obj.items ?? []
      for (const id of ids) pinned.add(keyOf(typeof id === 'string' ? id : Number(id)))
      for (const item of items) known.set(keyOf(item.value), item)
      const next = q.trim() ? items : [...options.value, ...items]
      // Replace unpinned results with the newest page, keep pinned choices.
      options.value = next
      merge()
      return items
    } finally {
      if (token === seq) loading.value = false
    }
  }

  function search(q: string): void {
    if (timer !== null) clearTimeout(timer)
    timer = setTimeout(() => {
      timer = null
      void fetchNow(q)
    }, debounceMs)
  }

  async function searchNow(q: string): Promise<ClientOption[]> {
    if (timer !== null) {
      clearTimeout(timer)
      timer = null
    }
    return fetchNow(q)
  }

  async function resolveIds(values: (number | string)[], q = ''): Promise<void> {
    const unique = Array.from(new Set(values
      .map(v => (typeof v === 'number' ? v : Number(v)))
      .filter(v => Number.isFinite(v) && v > 0)))
    if (!unique.length) return
    for (const value of unique) pinned.add(keyOf(value))
    const missing = unique.filter(value => !known.has(keyOf(value)))
    for (let i = 0; i < missing.length; i += 100) {
      const chunk = missing.slice(i, i + 100)
      await fetchNow(q, chunk)
      // resolveIds chunks must not drop the previous chunk's result.
      for (const value of chunk) {
        const found = options.value.find(option => keyOf(option.value) === keyOf(value))
        if (found) known.set(keyOf(value), found)
      }
    }
  }

  function clearPinned(): void {
    pinned.clear()
  }

  function cancel(): void {
    if (timer !== null) {
      clearTimeout(timer)
      timer = null
    }
    seq++
    loading.value = false
  }

  function reset(): void {
    cancel()
    options.value = []
    error.value = ''
    pinned.clear()
  }

  return { options, loading, error, search, searchNow, fetchNow, resolveIds, clearPinned, cancel, reset }
}
