import { beforeEach, describe, expect, it, vi } from 'vitest'
import { Modal } from 'ant-design-vue'
import { i18n } from '@/locales'
import HttpUtils from '@/plugins/httputil'
import { buildRestorePreviewSummary, previewAndRestore, type RestorePreview } from './restoreBackup'

vi.mock('@/plugins/httputil', () => ({
  default: { post: vi.fn() },
}))

const postMock = vi.mocked(HttpUtils.post)

beforeEach(() => {
  vi.clearAllMocks()
})

const preview: RestorePreview = {
  uploadId: 'u1',
  manifest: {
    format: 'suibak',
    formatVersion: 1,
    schemaVersion: '1.9.0',
    dbType: 'sqlite',
    createdAt: '2026-01-15T00:00:00Z',
    excluded: ['stats'],
    tables: [{ name: 'clients', rows: 2 }, { name: 'settings', rows: 5 }],
    payloadSha256: 'a'.repeat(64),
    payloadBytes: 100,
  },
  currentDbType: 'sqlite',
  currentVersion: '1.9.0',
  compatible: true,
}

describe('buildRestorePreviewSummary', () => {
  it('shows source, target, version, rows, exclusions and the overwrite warning', () => {
    const lines = buildRestorePreviewSummary(preview)
    const text = lines.join('\n')
    expect(text).toContain('sqlite')
    expect(text).toContain('1.9.0')
    expect(text).toContain('clients: 2')
    expect(text).toContain('settings: 5')
    expect(text).toContain('stats')
    expect(text).toContain(i18n.global.t('ui.dbAdmin.previewExcludedCleared'))
    expect(text).toContain('overwrites')
    expect(text).not.toContain('incompatible backup')
  })

  it('shows the incompatibility reason for newer, unknown or incompatible backups', () => {
    const lines = buildRestorePreviewSummary({
      ...preview,
      compatible: false,
      reason: 'backup schema version 99.0.0 is newer than current version',
    })
    expect(lines.join('\n')).toContain('backup schema version 99.0.0 is newer than current version')
  })

  it('shows exclusion clearing consequences and no same-db-only restriction for old default exclusions', () => {
    const lines = buildRestorePreviewSummary({
      ...preview,
      manifest: {
        ...preview.manifest,
        schemaLayout: 's-ui-21',
        excluded: ['stats', 'changes'],
      },
    })
    const text = lines.join('\n')
    expect(text).toContain(i18n.global.t('ui.dbAdmin.previewExcluded'))
    expect(text).toContain('stats, changes')
    expect(text).toContain(i18n.global.t('ui.dbAdmin.previewExcludedCleared'))
    expect(text).toContain('s-ui-21')
    expect(text).not.toContain(i18n.global.t('ui.dbAdmin.backupChangesSameDbOnly'))
  })

  it('shows automatic cross-engine conversion without changing connection settings', () => {
    const lines = buildRestorePreviewSummary({
      ...preview,
      manifest: { ...preview.manifest, dbType: 'postgres' },
      currentDbType: 'sqlite',
    })
    expect(lines.join('\n')).toContain(i18n.global.t('ui.dbAdmin.previewCrossEngine', { source: 'postgres', target: 'sqlite' }))
  })
})

describe('previewAndRestore', () => {
  it('sends explicit overwrite and disconnect confirmation after preview', async () => {
    postMock.mockResolvedValueOnce({ success: true, msg: '', obj: preview })
    postMock.mockResolvedValueOnce({ success: true, msg: '', obj: { safetyBackup: '/tmp/safety.suibak' } })
    const confirmSpy = vi.spyOn(Modal, 'confirm').mockImplementation(((config: { onOk?: () => Promise<void> | void }) => {
      void config.onOk?.()
      return { destroy: vi.fn(), update: vi.fn() } as never
    }) as never)
    previewAndRestore(new File(['backup'], 'same-db.suibak'))
    await vi.waitFor(() => {
      expect(postMock).toHaveBeenLastCalledWith('api/restoreConfirm', {
        uploadId: 'u1',
        confirmOverwrite: true,
        confirmDisconnect: true,
      })
    })
    expect(confirmSpy).toHaveBeenCalled()
    confirmSpy.mockRestore()
  })
})
