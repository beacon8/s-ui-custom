import type { ClientBatchRequest, ClientBatchResult, ClientTarget } from '@/types/clients'

export interface RebindPair {
  clientId: number
  expectedOutboundId: number | null
  outboundId: number
}

export interface RebindDryRunResult {
  matched: number
  changed: number
  dryRun: true
}

export type RebindParseErrorCode =
  | 'empty'
  | 'columns'
  | 'clientId'
  | 'expected'
  | 'outbound'
  | 'duplicateClient'
  | 'duplicateOutbound'

export type RebindParseResult =
  | { ok: true; pairs: RebindPair[] }
  | { ok: false; code: RebindParseErrorCode; line?: number; id?: number }

export type RebindTargetErrorCode = 'noTarget' | 'targetCountMismatch' | 'targetIdsMismatch'

export type RebindTargetValidation =
  | { ok: true }
  | { ok: false; code: RebindTargetErrorCode; pairs?: number; target?: number }

const CANONICAL_POSITIVE = /^[1-9][0-9]*$/

export function parseCanonicalPositiveId(token: string): number | null {
  if (!CANONICAL_POSITIVE.test(token)) return null
  const value = Number(token)
  return Number.isSafeInteger(value) && value > 0 ? value : null
}

// Paste format: exactly three explicit columns per non-empty line. Splitting on
// tabs/commas or whitespace keeps names out: every cell is an ID or literal null.
export function parseRebindPairs(text: string): RebindParseResult {
  const lines = String(text ?? '').split(/\r?\n/)
  const pairs: RebindPair[] = []
  const seenClientIds = new Set<number>()
  const seenOutboundIds = new Set<number>()
  for (let index = 0; index < lines.length; index++) {
    const raw = lines[index].trim()
    if (!raw) continue
    const line = index + 1
    const columns = raw.split(/\s*[\t,]\s*|\s+/)
    if (columns.length !== 3 || columns.some(column => column === '')) {
      return { ok: false, code: 'columns', line }
    }
    const clientId = parseCanonicalPositiveId(columns[0])
    if (clientId === null) return { ok: false, code: 'clientId', line }
    let expectedOutboundId: number | null
    if (columns[1] === 'null') {
      expectedOutboundId = null
    } else {
      expectedOutboundId = parseCanonicalPositiveId(columns[1])
      if (expectedOutboundId === null) return { ok: false, code: 'expected', line }
    }
    const outboundId = parseCanonicalPositiveId(columns[2])
    if (outboundId === null) return { ok: false, code: 'outbound', line }
    if (seenClientIds.has(clientId)) {
      return { ok: false, code: 'duplicateClient', line, id: clientId }
    }
    if (seenOutboundIds.has(outboundId)) {
      return { ok: false, code: 'duplicateOutbound', line, id: outboundId }
    }
    seenClientIds.add(clientId)
    seenOutboundIds.add(outboundId)
    pairs.push({ clientId, expectedOutboundId, outboundId })
  }
  if (!pairs.length) return { ok: false, code: 'empty' }
  return { ok: true, pairs }
}

export interface RebindTargetContext {
  mode: 'selected' | 'ids' | 'snapshot' | 'all' | 'groups' | 'none' | string
  explicitIds?: number[]
  targetCount: number
}

export function validateRebindMapping(pairs: RebindPair[], context: RebindTargetContext): RebindTargetValidation {
  if (!pairs.length) return { ok: false, code: 'noTarget' }
  if (context.mode === 'selected' || context.mode === 'ids') {
    const ids = context.explicitIds ?? []
    if (!ids.length) return { ok: false, code: 'noTarget' }
    const expected = new Set(ids)
    if (expected.size !== ids.length || pairs.length !== ids.length) {
      return { ok: false, code: 'targetIdsMismatch' }
    }
    for (const pair of pairs) {
      if (!expected.has(pair.clientId)) return { ok: false, code: 'targetIdsMismatch' }
    }
    return { ok: true }
  }
  if (context.targetCount <= 0) return { ok: false, code: 'noTarget' }
  if (pairs.length !== context.targetCount) {
    return { ok: false, code: 'targetCountMismatch', pairs: pairs.length, target: context.targetCount }
  }
  return { ok: true }
}

export function buildRebindRequest(target: ClientTarget, pairs: RebindPair[], dryRun: boolean): ClientBatchRequest {
  return {
    target,
    action: 'rebindOutbounds',
    params: {
      dryRun,
      pairs: pairs.map(pair => ({
        clientId: pair.clientId,
        expectedOutboundId: pair.expectedOutboundId,
        outboundId: pair.outboundId,
      })),
    },
  }
}

function isNonNegativeSafeInteger(value: unknown): value is number {
  return typeof value === 'number' && Number.isSafeInteger(value) && value >= 0
}

export function isValidRebindDryRunResult(value: unknown): value is RebindDryRunResult {
  if (!value || typeof value !== 'object') return false
  const result = value as Record<string, unknown>
  return result.dryRun === true
    && isNonNegativeSafeInteger(result.matched)
    && isNonNegativeSafeInteger(result.changed)
    && result.changed <= result.matched
}

export function isValidRebindCommitResult(value: unknown): value is ClientBatchResult {
  if (!value || typeof value !== 'object') return false
  const result = value as Record<string, unknown>
  if (!isNonNegativeSafeInteger(result.matched) || !isNonNegativeSafeInteger(result.changed)) return false
  if (result.changed > result.matched) return false
  const apply = result.apply
  if (!apply || typeof apply !== 'object') return false
  const state = (apply as Record<string, unknown>).state
  return state === 'notRequired' || state === 'pending' || state === 'applied' || state === 'failed'
}
