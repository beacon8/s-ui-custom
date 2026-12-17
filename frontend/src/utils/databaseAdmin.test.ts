import { describe, expect, it } from 'vitest'
import {
  buildLocalBackupDownloadUrl,
  buildMigrationConfirmText,
  DEFAULT_LOCAL_BACKUP_EXCLUDES,
  formatBytes,
  formatUnixInTimezone,
  isManagedBackupId,
  isOldChangesExcludedMigrationError,
  managedBackupDownloadUrl,
  scheduleFormParams,
  validateScheduleInput,
  type MigrationPreflightView,
} from './databaseAdmin'

describe('local backup download defaults', () => {
  it('keeps change records by default and excludes only stats', () => {
    expect(DEFAULT_LOCAL_BACKUP_EXCLUDES).toEqual(['stats'])
    expect(buildLocalBackupDownloadUrl(DEFAULT_LOCAL_BACKUP_EXCLUDES)).toBe('api/getdb?exclude=stats')
    expect(buildLocalBackupDownloadUrl(['stats', 'changes'])).toBe('api/getdb?exclude=stats,changes')
    expect(buildLocalBackupDownloadUrl([])).toBe('api/getdb')
  })

  it('detects old changes-excluded migration rejections', () => {
    expect(isOldChangesExcludedMigrationError('source backup excludes unsupported table "changes"; controlled migration only supports excluding stats')).toBe(true)
    expect(isOldChangesExcludedMigrationError('backup schema version 1.9.0 is not compatible')).toBe(false)
  })
})

describe('managed backup identifiers', () => {
  it('accepts only own generated ids', () => {
    const id = 'scheduled-1768450000000000000-0123456789abcdef.suibak'
    expect(isManagedBackupId(id)).toBe(true)
    expect(managedBackupDownloadUrl(id)).toBe(`api/databaseBackupDownload?id=${encodeURIComponent(id)}`)
    for (const bad of ['', '../s-ui.db', '/etc/passwd', 'manual-1-abc.suibak', 'pre-restore-1.suibak', 'scheduled-1-0123456789abcdef.suibak/../x']) {
      expect(isManagedBackupId(bad)).toBe(false)
      expect(managedBackupDownloadUrl(bad)).toBe('')
    }
  })
})

describe('schedule validation', () => {
  const base = { enabled: true, time: '03:00', timezone: 'Asia/Shanghai', retention: 7, includeHistory: false }

  it('accepts a valid schedule and serialises form values', () => {
    expect(validateScheduleInput(base)).toBeNull()
    expect(scheduleFormParams(base)).toEqual({
      enabled: 'true', time: '03:00', timezone: 'Asia/Shanghai', retention: '7', includeHistory: 'false',
    })
  })

  it('rejects bad time, zone and retention', () => {
    expect(validateScheduleInput({ ...base, time: '24:00' })).toBe('invalidTime')
    expect(validateScheduleInput({ ...base, time: '3:00' })).toBe('invalidTime')
    expect(validateScheduleInput({ ...base, timezone: '' })).toBe('invalidTimezone')
    expect(validateScheduleInput({ ...base, timezone: 'Mars/Phobos' })).toBe('invalidTimezone')
    expect(validateScheduleInput({ ...base, retention: 0 })).toBe('invalidRetention')
    expect(validateScheduleInput({ ...base, retention: 101 })).toBe('invalidRetention')
    expect(validateScheduleInput({ ...base, retention: 1.5 })).toBe('invalidRetention')
  })
})

describe('formatting', () => {
  it('formats byte counts', () => {
    expect(formatBytes(0)).toBe('0 B')
    expect(formatBytes(-1)).toBe('-')
    expect(formatBytes(2048)).toBe('2.00 KB')
    expect(formatBytes(5 * 1024 * 1024)).toBe('5.00 MB')
  })

  it('formats a timestamp in the configured timezone', () => {
    const unix = Math.floor(Date.UTC(2026, 0, 15, 19, 0, 0) / 1000)
    expect(formatUnixInTimezone(unix, 'UTC')).toBe('2026-01-15 19:00:00')
    expect(formatUnixInTimezone(unix, 'Asia/Shanghai')).toBe('2026-01-16 03:00:00')
    expect(formatUnixInTimezone(0, 'UTC')).toBe('')
  })
})

describe('buildMigrationConfirmText', () => {
  const view: MigrationPreflightView = {
    migrationId: 'mig-123',
    valid: true,
    sourceKind: 'snapshot',
    sourceType: 'sqlite',
    sourceVersion: '1.9.0',
    sourceSizeBytes: 2048,
    targetType: 'postgres',
    targetLabel: 'Configured PostgreSQL target (SUI_MIGRATE_TARGET_DSN)',
    targetExists: false,
    overwrite: false,
    excluded: ['stats'],
    tables: { clients: 2, stats: 0 },
    estimatedTempBytes: 4096,
    snapshotMigration: true,
    autoSwitch: false,
    autoCatchUp: false,
    sourceWriteStopMeasured: false,
    offlineSwitchRequired: true,
    stopWriteImpact: 'Snapshot migration only; stop writes for fresh data.',
    switchInstructions: 'Stop the panel and point configuration manually.',
    rollbackInstructions: 'Point configuration back to the untouched source.',
  }

  it('includes source, target, scope, excluded tables and manual switch/rollback guidance', () => {
    const text = buildMigrationConfirmText(view)
    expect(text).toContain('snapshot')
    expect(text).toContain('postgres')
    expect(text).toContain('clients: 2')
    expect(text).toContain('stats')
    expect(text).toContain('Snapshot migration only')
    expect(text).toContain('point configuration manually')
    expect(text).toContain('untouched source')
    expect(text).toContain('not measured')
    expect(text).toContain('Offline switch required')
    expect(text).not.toContain('mig-123')
  })
})
