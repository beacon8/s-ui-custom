import { onBeforeUnmount, onMounted, ref } from 'vue'
import HttpUtils from '@/plugins/httputil'

// Core state is needed by the app bar dot and by the banner below it, so it is
// module state with one poll loop shared by every consumer. The loop pauses
// while the tab is hidden; a background panel has no reason to ask every 10s.
const running = ref<boolean | null>(null)
const maintenance = ref(false)
const restarting = ref(false)
const errorDetail = ref('')

let timer: ReturnType<typeof setInterval> | null = null
let consumers = 0
let busy = false

async function poll() {
  if (typeof document !== 'undefined' && document.hidden) return
  if (busy) return
  busy = true
  try {
    const msg = await HttpUtils.get<{ sbd?: { running?: boolean, maintenance?: boolean } }>('api/status', { r: 'sbd' })
    if (msg.success) {
      const sbd = msg.obj?.sbd
      running.value = Boolean(sbd?.running)
      maintenance.value = Boolean(sbd?.maintenance)
    }
  } finally {
    busy = false
  }
}

function start() {
  consumers++
  if (timer) return
  void poll()
  timer = setInterval(() => void poll(), 10000)
  document.addEventListener('visibilitychange', onVisibility)
}

function stop() {
  consumers = Math.max(0, consumers - 1)
  if (consumers > 0) return
  if (timer) {
    clearInterval(timer)
    timer = null
  }
  document.removeEventListener('visibilitychange', onVisibility)
}

function onVisibility() {
  if (!document.hidden) void poll()
}

async function restart(): Promise<boolean> {
  restarting.value = true
  errorDetail.value = ''
  const msg = await HttpUtils.post('api/restartSb', {})
  restarting.value = false
  if (!msg.success) {
    errorDetail.value = msg.msg || 'restart failed'
    return false
  }
  await poll()
  return true
}

export function useCoreStatus() {
  onMounted(start)
  onBeforeUnmount(stop)
  return { running, maintenance, restarting, restart, errorDetail }
}
