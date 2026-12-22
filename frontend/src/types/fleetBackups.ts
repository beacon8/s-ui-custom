import type { NodeCapability, NodeRole } from './nodes'

export type FleetTrigger = 'manual' | 'scheduled' | 'upload'
export type FleetAction = 'backup' | 'restore'
export type FleetStatus = 'running' | 'success' | 'partial' | 'failed' | 'skipped'
export type FleetScheduleType = 'daily' | 'weekly' | 'interval'

export interface FleetBackupTarget {
  targetKey: string // "local" | "node:<id>"
  role: NodeRole
  nodeId: number
  name: string
  groupName: string
  region: string
  connectMode: string // "local" | "agent" | "pull"
  capability: NodeCapability
  online: boolean
  enabled: boolean
  backupSupported: boolean
  disabledReason?: string
  lastSuccessAt?: number
  neverBackedUp?: boolean
  staleOver7Days?: boolean
  coveredByPlan?: boolean
}

export interface FleetBackupCoverage {
  totalSupported: number
  neverBackedUp: number
  staleOver7Days: number
  uncovered: number
  targets: FleetBackupTarget[]
}

export interface FleetBackupVerifyResult {
  valid: boolean
  checkedAt: number
  sizeBytes: number
  payloadSha256: string
  tables: { name: string; rows: number }[]
  error?: string
}

export interface FleetBackupBatchDeleteResult {
  deletedIds: number[]
  skippedLockedIds: number[]
  notFoundIds: number[]
}

export interface FleetBackupArchive {
  id: number
  backupUid: string
  targetKey: string
  targetRole: NodeRole
  targetName: string
  nodeId: number
  planId: number
  trigger: FleetTrigger
  fileName: string
  sizeBytes: number
  payloadSha256: string
  dbType: string
  schemaVersion: string
  schemaLayout: string
  includeHistory: boolean
  tablesSummary: string
  remark: string
  locked: boolean
  createdAt: number
}

export interface FleetBackupArchiveListResponse {
  items: FleetBackupArchive[]
  total: number
  page: number
  pageSize: number
  totalArchives: number
  totalBytes: number
  targetCount: number
}

export interface FleetBackupPlan {
  id: number
  name: string
  enabled: boolean
  allTargets?: boolean
  targetsJson: string
  scheduleType: FleetScheduleType
  timeOfDay: string
  weekday: number
  intervalHours: number
  timezone: string
  retention: number
  includeHistory: boolean
  lastRunAt: number
  lastStatus: string
  lastError: string
  nextRunAt: number
  createdAt: number
  updatedAt: number
}

export interface FleetBackupLog {
  id: number
  runId: string
  action: FleetAction
  trigger: FleetTrigger
  planId: number
  planName: string
  targetKey: string
  targetRole: NodeRole
  targetName: string
  nodeId: number
  backupId: number
  status: FleetStatus
  sizeBytes: number
  durationMs: number
  message: string
  errorDetail: string
  actor: string
  startedAt: number
  finishedAt: number
}

export interface FleetBackupLogListResponse {
  items: FleetBackupLog[]
  total: number
  page: number
  pageSize: number
}

export interface FleetBackupRunItemResult {
  targetKey: string
  targetRole: NodeRole
  targetName: string
  status: FleetStatus
  backup?: FleetBackupArchive
  logId: number
  sizeBytes: number
  durationMs: number
  error?: string
}

export interface FleetBackupRunResult {
  runId: string
  status: FleetStatus
  results: FleetBackupRunItemResult[]
}

export interface FleetRestorePreviewResult {
  previewToken: string
  archiveId: number
  sourceTargetKey: string
  sourceTargetName: string
  targetKey: string
  targetRole: NodeRole
  targetName: string
  crossTarget: boolean
  compatible: boolean
  reason?: string
  currentDbType: string
  currentVersion: string
  manifest: {
    format: string
    schemaVersion: string
    schemaLayout: string
    dbType: string
    createdAt: string
    excluded?: string[]
    tables: { name: string; rows: number }[]
    payloadSha256: string
    payloadBytes: number
  }
  tables: { name: string; rows: number }[]
  expiresAt: number
}

export interface FleetRestoreConfirmResult {
  logId: number
  status: FleetStatus
  targetKey: string
  targetName: string
  message: string
}

export interface FleetBackupPlanInput {
  name?: string
  enabled?: boolean
  allTargets?: boolean
  targetKeys?: string[]
  scheduleType?: FleetScheduleType
  timeOfDay?: string
  weekday?: number
  intervalHours?: number
  timezone?: string
  retention?: number
  includeHistory?: boolean
}

export function parsePlanTargetKeys(raw: string): string[] {
  try {
    const parsed = JSON.parse(raw)
    return Array.isArray(parsed) ? parsed.filter((x) => typeof x === 'string') : []
  } catch {
    return []
  }
}
