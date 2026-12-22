import { defineStore } from 'pinia'
import HttpUtils from '@/plugins/httputil'
import type {
  FleetBackupArchive,
  FleetBackupArchiveListResponse,
  FleetBackupBatchDeleteResult,
  FleetBackupCoverage,
  FleetBackupLog,
  FleetBackupLogListResponse,
  FleetBackupPlan,
  FleetBackupPlanInput,
  FleetBackupRunResult,
  FleetBackupTarget,
  FleetBackupVerifyResult,
  FleetRestoreConfirmResult,
  FleetRestorePreviewResult,
} from '@/types/fleetBackups'

export const useFleetBackupsStore = defineStore('FleetBackups', {
  state: () => ({
    targets: [] as FleetBackupTarget[],
    coverage: null as FleetBackupCoverage | null,
    archives: [] as FleetBackupArchive[],
    archivesTotal: 0,
    totalArchives: 0,
    totalBytes: 0,
    targetCount: 0,
    plans: [] as FleetBackupPlan[],
    logs: [] as FleetBackupLog[],
    logsTotal: 0,
    loadingTargets: false,
    loadingArchives: false,
    loadingPlans: false,
    loadingLogs: false,
    running: false,
    // Pre-selected target keys passed from Nodes.vue -> Backups.vue
    preselectedTargets: [] as string[],
    openPlanModalOnEnter: false,
  }),
  actions: {
    setPreselectedPlanTargets(keys: string[]) {
      this.preselectedTargets = [...keys]
      this.openPlanModalOnEnter = true
    },
    consumePreselectedPlanTargets(): string[] {
      const keys = [...this.preselectedTargets]
      this.preselectedTargets = []
      this.openPlanModalOnEnter = false
      return keys
    },
    async fetchTargets(): Promise<boolean> {
      this.loadingTargets = true
      try {
        const msg = await HttpUtils.get<FleetBackupTarget[]>('api/fleetBackups/targets')
        if (msg.success && Array.isArray(msg.obj)) {
          this.targets = msg.obj
          return true
        }
        return false
      } finally {
        this.loadingTargets = false
      }
    },
    async fetchCoverage(): Promise<boolean> {
      const msg = await HttpUtils.get<FleetBackupCoverage>('api/fleetBackups/coverage')
      if (msg.success && msg.obj) {
        this.coverage = msg.obj
        return true
      }
      return false
    },
    async fetchArchives(params: { page?: number; pageSize?: number; targetKey?: string; trigger?: string; search?: string } = {}): Promise<boolean> {
      this.loadingArchives = true
      try {
        const msg = await HttpUtils.get<FleetBackupArchiveListResponse>('api/fleetBackups/archives', params)
        if (msg.success && msg.obj) {
          this.archives = Array.isArray(msg.obj.items) ? msg.obj.items : []
          this.archivesTotal = msg.obj.total ?? 0
          this.totalArchives = msg.obj.totalArchives ?? 0
          this.totalBytes = msg.obj.totalBytes ?? 0
          this.targetCount = msg.obj.targetCount ?? 0
          return true
        }
        return false
      } finally {
        this.loadingArchives = false
      }
    },
    async runBackup(payload: { targetKeys: string[]; includeHistory?: boolean; remark?: string }) {
      this.running = true
      try {
        return await HttpUtils.post<FleetBackupRunResult>('api/fleetBackups/run', payload, {
          headers: { 'Content-Type': 'application/json' },
        }, true)
      } finally {
        this.running = false
      }
    },
    async deleteArchive(id: number) {
      return await HttpUtils.delete(`api/fleetBackups/archives/${id}`, undefined, true)
    },
    async updateArchive(id: number, payload: { locked?: boolean; remark?: string }) {
      return await HttpUtils.patch<FleetBackupArchive>(`api/fleetBackups/archives/${id}`, payload, {
        headers: { 'Content-Type': 'application/json' },
      }, true)
    },
    async batchDeleteArchives(ids: number[]) {
      return await HttpUtils.post<FleetBackupBatchDeleteResult>('api/fleetBackups/archives/batchDelete', { ids }, {
        headers: { 'Content-Type': 'application/json' },
      }, true)
    },
    async verifyArchive(id: number) {
      return await HttpUtils.post<FleetBackupVerifyResult>(`api/fleetBackups/archives/${id}/verify`, {}, undefined, true)
    },
    async uploadArchive(formData: FormData) {
      this.running = true
      try {
        return await HttpUtils.post<FleetBackupArchive>('api/fleetBackups/archives/upload', formData, undefined, true)
      } finally {
        this.running = false
      }
    },
    async restorePreview(id: number, targetKey: string) {
      return await HttpUtils.post<FleetRestorePreviewResult>(`api/fleetBackups/archives/${id}/restorePreview`, { targetKey }, {
        headers: { 'Content-Type': 'application/json' },
      }, true)
    },
    async restoreConfirm(id: number, previewToken: string) {
      return await HttpUtils.post<FleetRestoreConfirmResult>(`api/fleetBackups/archives/${id}/restoreConfirm`, { previewToken }, {
        headers: { 'Content-Type': 'application/json' },
      }, true)
    },
    async fetchPlans(): Promise<boolean> {
      this.loadingPlans = true
      try {
        const msg = await HttpUtils.get<FleetBackupPlan[]>('api/fleetBackups/plans')
        if (msg.success && Array.isArray(msg.obj)) {
          this.plans = msg.obj
          return true
        }
        return false
      } finally {
        this.loadingPlans = false
      }
    },
    async createPlan(payload: FleetBackupPlanInput) {
      const msg = await HttpUtils.post<FleetBackupPlan>('api/fleetBackups/plans', payload, {
        headers: { 'Content-Type': 'application/json' },
      }, true)
      if (msg.success) await this.fetchPlans()
      return msg
    },
    async updatePlan(id: number, payload: FleetBackupPlanInput) {
      const msg = await HttpUtils.patch<FleetBackupPlan>(`api/fleetBackups/plans/${id}`, payload, {
        headers: { 'Content-Type': 'application/json' },
      }, true)
      if (msg.success) await this.fetchPlans()
      return msg
    },
    async deletePlan(id: number) {
      const msg = await HttpUtils.delete(`api/fleetBackups/plans/${id}`, undefined, true)
      if (msg.success) await this.fetchPlans()
      return msg
    },
    async runPlanNow(id: number) {
      this.running = true
      try {
        const msg = await HttpUtils.post<FleetBackupRunResult>(`api/fleetBackups/plans/${id}/runNow`, {}, undefined, true)
        if (msg.success) await this.fetchPlans()
        return msg
      } finally {
        this.running = false
      }
    },
    async fetchLogs(params: { page?: number; pageSize?: number; action?: string; status?: string; targetKey?: string; trigger?: string; runId?: string } = {}): Promise<boolean> {
      this.loadingLogs = true
      try {
        const msg = await HttpUtils.get<FleetBackupLogListResponse>('api/fleetBackups/logs', params)
        if (msg.success && msg.obj) {
          this.logs = Array.isArray(msg.obj.items) ? msg.obj.items : []
          this.logsTotal = msg.obj.total ?? 0
          return true
        }
        return false
      } finally {
        this.loadingLogs = false
      }
    },
    async pruneLogs(olderThanDays: number) {
      return await HttpUtils.post<{ deletedCount: number }>('api/fleetBackups/logs/prune', { olderThanDays }, {
        headers: { 'Content-Type': 'application/json' },
      }, true)
    },
  },
})

export default useFleetBackupsStore
