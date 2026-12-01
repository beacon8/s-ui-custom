import { onBeforeUnmount, ref, watch, type Ref } from 'vue'

// Tables render before the router guard's api/load answers, so the first paint
// used to be an empty table that popped into shape. Show the loading state
// until the store has rows, with a hard stop so a genuinely empty list is not
// stuck spinning forever.
export function useListLoading(source: () => unknown[], fallbackMs = 2500): Ref<boolean> {
  const loading = ref(source().length === 0)
  let stop: (() => void) | null = null
  let timer: ReturnType<typeof setTimeout> | null = null

  const finish = () => {
    loading.value = false
    if (stop) {
      stop()
      stop = null
    }
    if (timer) {
      clearTimeout(timer)
      timer = null
    }
  }

  stop = watch(source, (rows) => {
    if (rows.length > 0) finish()
  }, { immediate: true })

  timer = setTimeout(finish, fallbackMs)
  onBeforeUnmount(finish)

  return loading
}
