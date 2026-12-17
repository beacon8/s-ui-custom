import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { Modal } from 'ant-design-vue'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import HttpUtils from '@/plugins/httputil'
import DatabaseMigrationPanel from './DatabaseMigrationPanel.vue'
import type { DatabaseAdminStatus, MigrationPreflightView } from '@/utils/databaseAdmin'

vi.mock('@/plugins/httputil', () => ({
  default: {
    get: vi.fn(),
    post: vi.fn(),
  },
}))

const status: DatabaseAdminStatus = {
  at: 1768500000,
  engine: {
    type: 'sqlite', connected: true, serverVersion: '3.50.0',
    schemaVersion: '1.9.0', storedSchemaVersion: '1.9.0', databaseName: 's-ui.db',
  },
  capacity: {
    databaseBytes: 4096, diskBytes: 8192, managedBackupBytes: 0, managedBackupCount: 0,
    clients: 1, panelUsers: 1, statsRows: 1,
  },
  caliber: { databaseBytes: '', diskBytes: '', counts: '', managedBackups: '' },
  lastBackup: { at: 0, status: 'never', includesHistory: false },
  scheduled: {
    enabled: false, time: '03:00', timezone: 'UTC', retention: 7, includeHistory: false,
    nextRunAt: 0, lastRunAt: 0, lastStatus: 'never', lastSuccessAt: 0,
  },
  backups: [{ id: 'manual-1768500000000000000-0123456789abcdef.suibak', kind: 'manual', createdAt: 1768500000, sizeBytes: 1024 }],
  restore: {
    sameBackendRestore: true,
    requiresPreview: true,
    crossDatabaseMigration: true,
    crossDatabaseNote: 'Controlled snapshot migration is available.',
    migrationTargets: [
      { type: 'sqlite', available: true, hint: 'managed sqlite' },
      { type: 'postgres', available: false, hint: 'Set SUI_MIGRATE_TARGET_DSN on the server.' },
    ],
  },
}

const preflight: MigrationPreflightView = {
  migrationId: 'migration-one-time-id',
  valid: true,
  sourceKind: 'snapshot',
  sourceType: 'sqlite',
  sourceVersion: '1.9.0',
  sourceSizeBytes: 2048,
  targetType: 'sqlite',
  targetLabel: 'Panel-managed SQLite target',
  targetId: 'target-controlled-id',
  targetExists: false,
  overwrite: false,
  excluded: ['stats'],
  tables: { clients: 1, stats: 0 },
  conflicts: [],
  estimatedTempBytes: 4096,
  issuedAt: 1768500000,
  expiresAt: 1768503600,
  snapshotMigration: true,
  autoSwitch: false,
  autoCatchUp: false,
  sourceWriteStopMeasured: false,
  offlineSwitchRequired: true,
  stopWriteImpact: 'Snapshot migration only; stop writes and re-run preflight for fresh data.',
  switchInstructions: 'Stop the panel and point the configuration manually.',
  rollbackInstructions: 'Point the configuration back to the untouched source.',
}

const postMock = vi.mocked(HttpUtils.post)

async function mountPanel() {
  const wrapper = mount(DatabaseMigrationPanel, {
    props: { status },
    global: { plugins: [antd, i18n] },
  })
  await flushPromises()
  return wrapper
}

beforeEach(() => {
  vi.clearAllMocks()
  postMock.mockResolvedValue({ success: true, msg: '', obj: preflight })
})

describe('DatabaseMigrationPanel', () => {
  it('runs preflight, displays scope and guidance, and cancels the pending request', async () => {
    const wrapper = await mountPanel()
    expect(wrapper.text()).toContain('Cross-database migration (snapshot)')
    await wrapper.find('.db-migration-preflight').trigger('click')
    await flushPromises()
    expect(postMock).toHaveBeenCalledWith('api/databaseMigrationPreflight', {
      sourceKind: 'snapshot',
      backupId: '',
      targetKind: 'sqlite',
      includeHistory: 'false',
    })
    const text = wrapper.text()
    expect(text).toContain('Panel-managed SQLite target')
    expect(text).toContain('target-controlled-id')
    expect(text).toContain('clients: 1')
    expect(text).toContain('stats')
    expect(text).toContain('Snapshot migration only')
    expect(text).toContain('Stop the panel and point the configuration manually.')
    expect(wrapper.find('.db-migration-offline-note').exists()).toBe(true)

    postMock.mockResolvedValueOnce({ success: true, msg: '', obj: { cancelled: true } })
    await wrapper.find('.db-migration-cancel').trigger('click')
    await flushPromises()
    expect(postMock).toHaveBeenLastCalledWith('api/databaseMigrationCancel', { migrationId: 'migration-one-time-id' })
    expect(wrapper.find('.db-migration-confirm').exists()).toBe(false)
  })

  it('shows Chinese re-export steps when an old changes-excluded backup is rejected', async () => {
    postMock.mockResolvedValueOnce({
      success: false,
      msg: 'source backup excludes unsupported table "changes"; controlled migration only supports excluding stats',
      obj: null,
    })
    const wrapper = await mountPanel()
    await wrapper.find('.db-migration-preflight').trigger('click')
    await flushPromises()
    const text = wrapper.find('.db-migration-error').text()
    expect(text).toContain('重新导出')
    expect(text).toContain('排除变更数据')
    expect(text).toContain('仅供同库恢复')
  })

  it('shows blocking conflicts and disables confirmation for an invalid preflight', async () => {
    postMock.mockResolvedValueOnce({
      success: true,
      msg: '',
      obj: {
        ...preflight,
        valid: false,
        migrationId: '',
        conflicts: [{ severity: 'error', kind: 'orphan_inbound', table: 'client_inbounds', objectId: 7, count: 1, message: 'clients.inbounds references an inbound that does not exist' }],
      },
    })
    const wrapper = await mountPanel()
    await wrapper.find('.db-migration-preflight').trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('orphan_inbound')
    expect(wrapper.text()).toContain('clients.inbounds references an inbound that does not exist')
    expect(wrapper.find('.db-migration-confirm').attributes('disabled')).toBeDefined()
  })

  it('requires explicit confirmation before posting the one-time confirmation id', async () => {
    const wrapper = await mountPanel()
    await wrapper.find('.db-migration-preflight').trigger('click')
    await flushPromises()
    const confirmSpy = vi.spyOn(Modal, 'confirm').mockImplementation(((config: { onOk?: () => Promise<void> | void }) => {
      void config.onOk?.()
      return { destroy: vi.fn(), update: vi.fn() } as never
    }) as never)
    postMock.mockResolvedValueOnce({
      success: true,
      msg: '',
      obj: {
        status: 'success', at: 1768500100, verified: true,
        sourceKind: 'snapshot', sourceType: 'sqlite', sourceVersion: '1.9.0',
        targetType: 'sqlite', targetLabel: 'Panel-managed SQLite target', targetId: 'target-controlled-id',
        excluded: ['stats'], tables: { clients: 1 }, totalDurationMs: 12, targetSwitchDurationMs: 3,
        peakMemoryBytes: 1024, tempDiskBytes: 2048, verification: ['tables_verified=18'],
        snapshotMigration: true, autoSwitch: false, autoCatchUp: false,
        sourceWriteStopMeasured: false, offlineSwitchRequired: true, targetMayHaveChanged: false,
        switchInstructions: 'Stop the panel and point the configuration manually.',
        rollbackInstructions: 'Point the configuration back to the untouched source.',
      },
    })
    await wrapper.find('.db-migration-confirm').trigger('click')
    await flushPromises()
    expect(confirmSpy).toHaveBeenCalled()
    expect(postMock).toHaveBeenLastCalledWith('api/databaseMigrationConfirm', { migrationId: 'migration-one-time-id' })
    expect(wrapper.text()).toContain('Migration verified')
    expect(wrapper.text()).toContain('tables_verified=18')
    expect(wrapper.text()).toContain('3 ms')
    expect(wrapper.find('.db-migration-may-have-changed').exists()).toBe(false)
    confirmSpy.mockRestore()
  })

  it('keeps the preview only for the structured busy response', async () => {
    const wrapper = await mountPanel()
    await wrapper.find('.db-migration-preflight').trigger('click')
    await flushPromises()
    postMock.mockResolvedValueOnce({ success: false, msg: 'structured busy', obj: { busy: true, retryable: true } })
    const confirmSpy = vi.spyOn(Modal, 'confirm').mockImplementation(((config: { onOk?: () => Promise<void> | void }) => {
      void config.onOk?.()
      return { destroy: vi.fn(), update: vi.fn() } as never
    }) as never)
    await wrapper.find('.db-migration-confirm').trigger('click')
    await flushPromises()
    expect(wrapper.find('.db-migration-confirm').exists()).toBe(true)
    expect(wrapper.text()).toContain('target-controlled-id')
    expect(wrapper.find('.db-migration-error').exists()).toBe(true)
    confirmSpy.mockRestore()
  })

  it('warns conservatively when execution failed and the target may already be written', async () => {
    const wrapper = await mountPanel()
    await wrapper.find('.db-migration-preflight').trigger('click')
    await flushPromises()
    postMock.mockResolvedValueOnce({
      success: false,
      msg: 'execution uncertain',
      obj: {
        status: 'failed', at: 1768500100, error: 'execution uncertain', verified: false,
        sourceKind: 'snapshot', sourceType: 'sqlite', sourceVersion: '1.9.0',
        targetType: 'sqlite', targetLabel: 'Panel-managed SQLite target', targetId: 'target-controlled-id',
        excluded: ['stats'], tables: { clients: 1 }, totalDurationMs: 12, targetSwitchDurationMs: 3,
        peakMemoryBytes: 1024, tempDiskBytes: 2048,
        snapshotMigration: true, autoSwitch: false, autoCatchUp: false,
        sourceWriteStopMeasured: false, offlineSwitchRequired: true, targetMayHaveChanged: true,
        switchInstructions: 'Stop the panel and point the configuration manually.',
        rollbackInstructions: 'Point the configuration back to the untouched source.',
      },
    })
    const confirmSpy = vi.spyOn(Modal, 'confirm').mockImplementation(((config: { onOk?: () => Promise<void> | void }) => {
      void config.onOk?.()
      return { destroy: vi.fn(), update: vi.fn() } as never
    }) as never)
    await wrapper.find('.db-migration-confirm').trigger('click')
    await flushPromises()
    expect(wrapper.find('.db-migration-may-have-changed').exists()).toBe(true)
    expect(wrapper.text()).toContain('target-controlled-id')
    expect(wrapper.find('.db-migration-confirm').exists()).toBe(false)
    confirmSpy.mockRestore()
  })
})
