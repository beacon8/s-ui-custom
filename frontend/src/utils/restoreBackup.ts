import { h } from 'vue'
import { Modal } from 'ant-design-vue'
import HttpUtils from '@/plugins/httputil'
import { i18n } from '@/locales'

interface BackupTableInfo {
  name: string
  rows: number
}

interface BackupManifest {
  format: string
  formatVersion: number
  schemaVersion: string
  dbType: string
  createdAt: string
  excluded?: string[]
  tables: BackupTableInfo[]
  payloadSha256: string
  payloadBytes: number
}

interface RestorePreview {
  uploadId: string
  manifest: BackupManifest
  currentDbType: string
  currentVersion: string
  compatible: boolean
  reason?: string
}

// previewAndRestore validates an uploaded .suibak on the server, shows its
// source backend, version, excluded tables and row counts, and only restores
// after the operator confirms.
export function previewAndRestore(file: File): void {
  const preview = async () => {
    const formData = new FormData()
    formData.append('backup', file)
    const msg = await HttpUtils.post<RestorePreview>('api/restorePreview', formData, {
      headers: { 'Content-Type': 'multipart/form-data' },
    })
    if (!msg.success || !msg.obj) return
    const data = msg.obj
    const lines = [
      `${i18n.global.t('main.backup.title')}: ${data.manifest.dbType} (current: ${data.currentDbType})`,
      `Version: ${data.manifest.schemaVersion} (current: ${data.currentVersion})`,
      `Created: ${data.manifest.createdAt}`,
    ]
    for (const table of data.manifest.tables) {
      lines.push(`${table.name}: ${table.rows}`)
    }
    if (data.manifest.excluded && data.manifest.excluded.length > 0) {
      lines.push(`Excluded (kept as-is): ${data.manifest.excluded.join(', ')}`)
    }
    if (!data.compatible) {
      lines.push(data.reason ?? 'incompatible backup')
    }
    Modal.confirm({
      title: i18n.global.t('ui.restoreBackup'),
      content: h('pre', { style: 'white-space: pre-wrap; max-height: 320px; overflow: auto;' }, lines.join('\n')),
      okText: i18n.global.t('ui.restoreBackup'),
      cancelText: i18n.global.t('no'),
      okType: 'danger',
      okButtonProps: { disabled: !data.compatible },
      onOk: async () => {
        const result = await HttpUtils.post('api/restoreConfirm', { uploadId: data.uploadId })
        if (result.success) {
          await new Promise(resolve => setTimeout(resolve, 1000))
          location.reload()
        }
      },
    })
  }
  void preview()
}

export function pickBackupFile(): void {
  const input = document.createElement('input')
  input.type = 'file'
  input.accept = '.suibak'
  input.addEventListener('change', (event: Event) => {
    const file = (event.target as HTMLInputElement).files?.[0]
    if (!file) return
    previewAndRestore(file)
  })
  input.click()
}
