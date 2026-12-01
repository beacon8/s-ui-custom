import { Modal } from 'ant-design-vue'
import { i18n } from '@/locales'

// Guard an edit surface that would lose work when dismissed. Callers pass the
// current dirty flag and what to do when the user agrees (or there is nothing
// to lose). Without this every modal closed on a stray mask click, and every
// page navigation dropped a half-filled form.
export function confirmDiscard(dirty: boolean, proceed: () => void) {
  if (!dirty) {
    proceed()
    return
  }
  Modal.confirm({
    title: i18n.global.t('ui.unsavedTitle'),
    content: i18n.global.t('ui.unsavedHint'),
    okText: i18n.global.t('ui.discard'),
    cancelText: i18n.global.t('ui.keepEditing'),
    okType: 'danger',
    onOk: proceed,
  })
}

export function useUnsavedGuard() {
  return { confirmDiscard }
}
