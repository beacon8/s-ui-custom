import { computed, onBeforeUnmount, ref, shallowRef, watch } from 'vue'
import { i18n } from '@/locales'

type OptionValue = number | string
export type InboundClientScope = { mode: 'none' | 'all' }
  | { mode: 'group'; groups: string[] }
  | { mode: 'client'; ids: number[] }

export interface InboundOption<T extends OptionValue> { value: T; label: string }
interface OptionPage<T extends OptionValue> { items: InboundOption<T>[]; next: string }

export function useInboundOptions<T extends OptionValue>(
  readPage: (query: string, cursor: string) => Promise<OptionPage<T>>,
  selected: () => T[],
  active: () => boolean,
  fallback: (value: T) => string,
) {
  const results = shallowRef<InboundOption<T>[]>([])
  const labels = shallowRef(new Map<T, string>())
  const loading = ref(false)
  const error = ref('')
  let open = false
  let query = ''
  let next = ''
  let epoch = 0
  let timer: ReturnType<typeof setTimeout> | undefined

  function remember(items: InboundOption<T>[]) {
    const byValue = new Map(items.map(item => [item.value, item.label]))
    labels.value = new Map(selected().flatMap(value => {
      const label = byValue.get(value) ?? labels.value.get(value)
      return label === undefined ? [] : [[value, label] as const]
    }))
  }

  watch(selected, () => remember(results.value), { flush: 'sync' })

  const options = computed(() => {
    const visible = new Map(results.value.map(item => [item.value, item]))
    for (const value of selected()) {
      if (!visible.has(value)) visible.set(value, { value, label: labels.value.get(value) ?? fallback(value) })
    }
    return [...visible.values()]
  })

  function cancel() {
    clearTimeout(timer)
    ++epoch
    loading.value = false
  }

  function reset() {
    cancel()
    open = false
    results.value = []
    next = ''
    error.value = ''
  }

  async function load(cursor = '') {
    if (!open || !active()) return
    const token = ++epoch
    const current = () => token === epoch && open && active()
    loading.value = true
    error.value = ''
    try {
      const page = await readPage(query, cursor)
      if (!current()) return
      const items = new Map((cursor ? results.value : []).map(item => [item.value, item]))
      for (const item of page.items) items.set(item.value, item)
      results.value = [...items.values()]
      remember(results.value)
      next = page.next === cursor ? '' : page.next
    } catch (err) {
      if (current()) error.value = err instanceof Error ? err.message : i18n.global.t('failed')
    } finally {
      if (current()) loading.value = false
    }
  }

  function dropdown(value: boolean) {
    reset()
    if (!value || !active()) return
    open = true
    query = ''
    void load()
  }

  function search(value: string) {
    if (!open || !active()) return
    cancel()
    query = value.trim()
    results.value = []
    next = ''
    loading.value = true
    timer = setTimeout(() => { void load() }, 250)
  }

  function scroll(event: Event) {
    const target = event.target as HTMLElement | null
    if (target && next && !loading.value && target.scrollTop + target.clientHeight >= target.scrollHeight - 24) {
      void load(next)
    }
  }

  watch(active, enabled => { if (!enabled) reset() }, { flush: 'sync' })
  onBeforeUnmount(reset)

  return {
    reset,
    remember,
    select: computed(() => ({
      options: options.value,
      showSearch: true,
      filterOption: false as const,
      loading: loading.value,
      notFoundContent: error.value || undefined,
      onDropdownVisibleChange: dropdown,
      onSearch: search,
      onPopupScroll: scroll,
    })),
  }
}
