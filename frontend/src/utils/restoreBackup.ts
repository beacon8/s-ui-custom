import { h } from 'vue'
import { Modal } from 'ant-design-vue'
import HttpUtils from '@/plugins/httputil'
import { i18n } from '@/locales'

export interface BackupTableInfo {
  name: string
  rows: number
}

export interface BackupManifest {
  format: string
  formatVersion: number
  schemaVersion: string
  schemaLayout?: string
  dbType: string
  createdAt: string
  excluded?: string[]
  tables: BackupTableInfo[]
  payloadSha256: string
  payloadBytes: number
}

export interface RestorePreview {
  uploadId: string
  manifest: BackupManifest
  currentDbType: string
  currentVersion: string
  compatible: boolean
  reason?: string
}

// buildRestorePreviewSummary turns the server-validated preview into the
// confirm dialog body: source/target backend, version, tables, exclusions and
// the overwrite warning are all shown before the operator confirms.
export function buildRestorePreviewSummary(data: RestorePreview): string[] {
  const t = (key: string, params?: Record<string, unknown>) => i18n.global.t(key, params ?? {})
  const lines = [
    `${t('ui.dbAdmin.previewSource')}: ${data.manifest.dbType} -> ${t('ui.dbAdmin.previewTarget')}: ${data.currentDbType}`,
    `${t('ui.dbAdmin.previewVersion')}: ${data.manifest.schemaVersion} (${t('ui.dbAdmin.previewCurrentVersion')}: ${data.currentVersion})`,
    `${t('ui.dbAdmin.previewCreated')}: ${data.manifest.createdAt}`,
  ]
  if (data.manifest.schemaLayout) {
    lines.push(`${t('ui.dbAdmin.previewLayout')}: ${data.manifest.schemaLayout}`)
  }
  for (const table of data.manifest.tables) {
    lines.push(`${table.name}: ${table.rows}`)
  }
  if (data.manifest.excluded && data.manifest.excluded.length > 0) {
    lines.push(`${t('ui.dbAdmin.previewExcluded')}: ${data.manifest.excluded.join(', ')}`)
    lines.push(t('ui.dbAdmin.previewExcludedCleared'))
  }
  if (data.manifest.dbType !== data.currentDbType) {
    lines.push(t('ui.dbAdmin.previewCrossEngine', { source: data.manifest.dbType, target: data.currentDbType }))
  }
  lines.push(t('ui.dbAdmin.previewWarning'))
  if (!data.compatible) {
    lines.push(data.reason ?? t('ui.dbAdmin.previewIncompatible'))
  }
  return lines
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
    if (!msg || !msg.success || !msg.obj) return
    const data = msg.obj
    const lines = buildRestorePreviewSummary(data)
    Modal.confirm({
      title: i18n.global.t('ui.restoreBackup'),
      content: h('pre', { style: 'white-space: pre-wrap; max-height: 320px; overflow: auto;' }, lines.join('\n')),
      okText: i18n.global.t('ui.dbAdmin.confirmRestoreAction'),
      cancelText: i18n.global.t('no'),
      okType: 'danger',
      okButtonProps: { disabled: !data.compatible },
      onOk: async () => {
        const result = await HttpUtils.post<{ safetyBackup?: string }>('api/restoreConfirm', {
          uploadId: data.uploadId,
          confirmOverwrite: true,
          confirmDisconnect: true,
        })
        if (result && result.success) {
          await new Promise(resolve => setTimeout(resolve, 1000))
          location.reload()
          return
        }
        Modal.error({
          title: i18n.global.t('ui.dbAdmin.restoreFailed'),
          content: result?.msg || i18n.global.t('ui.dbAdmin.restoreFailed'),
        })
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
