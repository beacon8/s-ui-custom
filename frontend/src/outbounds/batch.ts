import HttpUtils, { type Msg } from '@/plugins/httputil'
import { IdempotencyGuard } from '@/clients/api'

export const OUTBOUND_BATCH_MAX = 1000
const JSON_HEADERS = { 'Content-Type': 'application/json' }

export interface OutboundBatchIssue {
  index?: number
  code: string
  message: string
}

export interface OutboundBatchCoreStatus {
  status: string
  reason?: string
  error?: string
  at?: number
  applyVersion?: number
}

export interface OutboundBatchRequest {
  outbounds: Record<string, unknown>[]
  dryRun?: boolean
}

export interface OutboundBatchResult {
  batchId?: string
  saved?: boolean
  count: number
  status?: string
  applied?: boolean
  core?: OutboundBatchCoreStatus
  replayed?: boolean
  dryRun?: boolean
  valid?: boolean
  issues?: OutboundBatchIssue[]
  issueCount?: number
  issuesTruncated?: boolean
}

export interface OutboundBatchErrorDetail {
  code: string
  message: string
  saved: boolean
  batchId?: string
  issues: OutboundBatchIssue[]
  issueCount: number
  issuesTruncated: boolean
  core?: OutboundBatchCoreStatus
}

export function createOutboundBatchGuard(): IdempotencyGuard {
  return new IdempotencyGuard()
}

export function buildOutboundBatchRequest(outbounds: unknown[], dryRun = false): OutboundBatchRequest {
  const request: OutboundBatchRequest = { outbounds: outbounds as Record<string, unknown>[] }
  if (dryRun) request.dryRun = true
  return request
}

export function createOutboundBatch(
  request: OutboundBatchRequest,
  idempotencyKey: string,
): Promise<Msg<OutboundBatchResult>> {
  return HttpUtils.post<OutboundBatchResult>('api/outbounds/batch', request, {
    headers: { ...JSON_HEADERS, 'Idempotency-Key': idempotencyKey },
  }, true)
}

function cleanIssues(value: unknown): OutboundBatchIssue[] {
  if (!Array.isArray(value)) return []
  const issues: OutboundBatchIssue[] = []
  for (const raw of value) {
    if (!raw || typeof raw !== 'object') continue
    const item = raw as Record<string, unknown>
    const code = typeof item.code === 'string' ? item.code : ''
    const message = typeof item.message === 'string' ? item.message : ''
    const issue: OutboundBatchIssue = { code, message }
    if (typeof item.index === 'number' && Number.isInteger(item.index) && item.index >= 0) {
      issue.index = item.index
    }
    issues.push(issue)
    if (issues.length >= 50) break
  }
  return issues
}

export function parseOutboundBatchError(msg: Msg<unknown>): OutboundBatchErrorDetail {
  const obj = (msg?.obj && typeof msg.obj === 'object' ? msg.obj : null) as Record<string, unknown> | null
  const issues = cleanIssues(obj?.issues)
  const issueCount = typeof obj?.issueCount === 'number' ? obj.issueCount : issues.length
  const message = typeof obj?.message === 'string' && obj.message
    ? obj.message
    : (msg?.msg || 'failed')
  const core = obj?.core && typeof obj.core === 'object' ? obj.core as OutboundBatchCoreStatus : undefined
  return {
    code: typeof obj?.code === 'string' ? obj.code : '',
    message,
    saved: obj?.saved === true,
    batchId: typeof obj?.batchId === 'string' ? obj.batchId : undefined,
    issues,
    issueCount,
    issuesTruncated: obj?.issuesTruncated === true || issueCount > issues.length,
    core,
  }
}
