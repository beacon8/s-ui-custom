import { beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import HttpUtils from '@/plugins/httputil'
import DatabaseAdminPanel from './DatabaseAdminPanel.vue'
import type { DatabaseAdminStatus } from '@/utils/databaseAdmin'

vi.mock('@/plugins/httputil', () => ({
  default: {
    get: vi.fn(),
    post: vi.fn(),
  },
}))

const status: DatabaseAdminStatus = {
  at: 1768500000,
  engine: {
    type: 'sqlite',
    connected: true,
    serverVersion: '3.50.0',
    schemaVersion: '1.9.0',
    storedSchemaVersion: '1.9.0',
    databaseName: 's-ui.db',
  },
  capacity: {
    databaseBytes: 4096,
    diskBytes: 8192,
    managedBackupBytes: 1024,
    managedBackupCount: 1,
    clients: 42,
    panelUsers: 1,
    statsRows: 7,
  },
  caliber: {
    databaseBytes: 'sqlite page_count*page_size',
    diskBytes: 'db + wal + shm',
    counts: 'exact COUNT(*)',
    managedBackups: 'own files only',
  },
  lastBackup: {
    at: 1768500000,
    status: 'success',
    fileId: 'manual-1768500000000000000-0123456789abcdef.suibak',
    sizeBytes: 1024,
    trigger: 'manual',
    includesHistory: false,
  },
  scheduled: {
    enabled: true,
    time: '03:00',
    timezone: 'Asia/Shanghai',
    retention: 2,
    includeHistory: false,
    nextRunAt: 1768503600,
    lastRunAt: 1768500000,
    lastStatus: 'success',
    lastSuccessAt: 1768500000,
    lastSuccessFileId: 'manual-1768500000000000000-0123456789abcdef.suibak',
  },
  backups: [
    {
      id: 'manual-1768500000000000000-0123456789abcdef.suibak',
      kind: 'manual',
      createdAt: 1768500000,
      sizeBytes: 1024,
    },
  ],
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

const getMock = vi.mocked(HttpUtils.get)
const postMock = vi.mocked(HttpUtils.post)

async function mountPanel() {
  const wrapper = mount(DatabaseAdminPanel, {
    global: { plugins: [antd, i18n] },
  })
  await flushPromises()
  return wrapper
}

async function openPanel(wrapper: Awaited<ReturnType<typeof mountPanel>>, header: string) {
  const target = wrapper.findAll('.ant-collapse-header').find(item => item.text().includes(header))
  expect(target, `collapse panel ${header} not found`).toBeTruthy()
  await target!.trigger('click')
  await flushPromises()
}

beforeEach(() => {
  vi.clearAllMocks()
  getMock.mockResolvedValue({ success: true, msg: '', obj: status })
  postMock.mockResolvedValue({ success: true, msg: '', obj: {} })
})

describe('DatabaseAdminPanel', () => {
  it('renders concise summary and primary actions without the measurement basis text', async () => {
    const wrapper = await mountPanel()
    const text = wrapper.text()
    expect(text).toContain('sqlite')
    expect(text).toContain('s-ui.db')
    expect(text).toContain('Connected')
    expect(text).toContain('Success')
    expect(wrapper.find('.db-admin-download-local').exists()).toBe(true)
    expect(wrapper.find('.db-admin-backup-now').exists()).toBe(true)
    expect(wrapper.find('.db-admin-restore').exists()).toBe(true)
    expect(wrapper.find('.db-admin-backups').exists()).toBe(true)
    expect(text).not.toContain('sqlite page_count*page_size')
    expect(text).not.toContain('own files only')
    expect(wrapper.findAll('.ant-collapse-item-active')).toHaveLength(0)
    expect(getMock).toHaveBeenCalledWith('api/databaseAdmin')
  })

  it('folds details, schedule and migration while keeping their controls available', async () => {
    const wrapper = await mountPanel()
    expect(wrapper.find('.db-admin-timezone').exists()).toBe(false)

    await openPanel(wrapper, i18n.global.t('ui.dbAdmin.scheduledSection'))
    expect((wrapper.find('.db-admin-timezone').element as HTMLInputElement).value).toBe('Asia/Shanghai')
    expect((wrapper.find('.db-admin-retention input').element as HTMLInputElement).value).toBe('2')

    await openPanel(wrapper, i18n.global.t('ui.dbAdmin.detailsSection'))
    expect(wrapper.text()).toContain('42')

    await openPanel(wrapper, i18n.global.t('ui.dbAdmin.crossMigration'))
    expect(wrapper.text()).toContain('Controlled snapshot migration')
    expect(wrapper.find('.db-admin-cross-migrate').exists()).toBe(false)
  })

  it('keeps changes by default and warns that excluding changes is same-db only', async () => {
    const wrapper = await mountPanel()
    expect(wrapper.find('.db-admin-changes-warning').exists()).toBe(false)
    const changes = wrapper.findAll('.ant-checkbox-wrapper').find(item => item.text().includes(i18n.global.t('main.backup.exclChanges')))
    expect(changes).toBeTruthy()
    await changes!.find('input[type="checkbox"]').setValue(true)
    await flushPromises()
    expect(wrapper.find('.db-admin-changes-warning').exists()).toBe(true)
    expect(wrapper.text()).toContain(i18n.global.t('ui.dbAdmin.changesSameDbOnly'))
    expect(wrapper.find('.db-admin-restore-scope').text()).toContain(i18n.global.t('ui.dbAdmin.sameDbRestoreHint'))
  })

  it('runs immediate backup with the selected history option and reloads status', async () => {
    const wrapper = await mountPanel()
    postMock.mockResolvedValue({
      success: true,
      msg: '',
      obj: { id: 'manual-1768500001000000000-0123456789abcdef.suibak', kind: 'manual', createdAt: 1768500001, sizeBytes: 100 },
    })
    await wrapper.find('.db-admin-backup-now').trigger('click')
    await flushPromises()
    expect(postMock).toHaveBeenCalledWith('api/databaseBackupNow', { includeHistory: 'false' })
    expect(getMock).toHaveBeenCalledTimes(2)
    expect(wrapper.text()).toContain('Backup created and verified')
  })

  it('saves schedule parameters and shows server failures inline', async () => {
    const wrapper = await mountPanel()
    await openPanel(wrapper, i18n.global.t('ui.dbAdmin.scheduledSection'))
    await wrapper.find('.db-admin-save-schedule').trigger('click')
    await flushPromises()
    expect(postMock).toHaveBeenCalledWith('api/databaseScheduleSave', {
      enabled: 'true',
      time: '03:00',
      timezone: 'Asia/Shanghai',
      retention: '2',
      includeHistory: 'false',
    })
    expect(wrapper.text()).toContain('Schedule saved')

    postMock.mockResolvedValueOnce({ success: false, msg: 'time must be HH:MM', obj: null })
    await wrapper.find('.db-admin-backup-now').trigger('click')
    await flushPromises()
    expect(wrapper.text()).toContain('time must be HH:MM')
  })
})
