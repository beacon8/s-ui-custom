import { ref } from 'vue'

// Only the button that was just pressed shows the confirmation; pressing
// another copy button moves the confirmation instead of leaving several on.
export const activeCopyId = ref(0)
let sequence = 0
let timer: ReturnType<typeof setTimeout> | undefined

export function nextCopyId(): number {
  sequence += 1
  return sequence
}

export function showCopied(id: number, milliseconds = 1600): void {
  activeCopyId.value = id
  if (timer) clearTimeout(timer)
  timer = setTimeout(() => {
    if (activeCopyId.value === id) activeCopyId.value = 0
  }, milliseconds)
}

export function fallbackCopy(text: string): boolean {
  const textarea = document.createElement('textarea')
  textarea.value = text
  textarea.setAttribute('readonly', '')
  textarea.style.position = 'fixed'
  textarea.style.top = '-1000px'
  document.body.appendChild(textarea)
  textarea.select()
  textarea.setSelectionRange(0, text.length)
  let ok = false
  try {
    ok = document.execCommand('copy')
  } catch {
    ok = false
  }
  document.body.removeChild(textarea)
  return ok
}

export async function writeClipboard(text: string): Promise<boolean> {
  if (!text) return false
  if (navigator.clipboard && window.isSecureContext) {
    try {
      await navigator.clipboard.writeText(text)
      return true
    } catch {
      return fallbackCopy(text)
    }
  }
  return fallbackCopy(text)
}
