import { describe, expect, it } from 'vitest'
import { buildRestorePreviewSummary, type RestorePreview } from './restoreBackup'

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
    expect(text).toContain('overwrites')
    expect(text).not.toContain('incompatible backup')
  })

  it('shows the incompatibility reason for cross-backend or stale backups', () => {
    const lines = buildRestorePreviewSummary({
      ...preview,
      compatible: false,
      reason: 'backup is from sqlite but the configured database is postgres',
    })
    expect(lines.join('\n')).toContain('backup is from sqlite but the configured database is postgres')
  })
})
