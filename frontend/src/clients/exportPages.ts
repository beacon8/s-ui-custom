import type { ClientExportItem, ClientExportResponse, ClientTarget } from '@/types/clients'

export interface ExportTargetSpec {
  target: ClientTarget
  expectedTotal: number
  // Explicit target IDs in arbitrary input order. The server responds sorted
  // ascending by stable client ID; validation compares the full set at the
  // terminal page without requiring the input order to be sorted.
  expectedIds?: number[]
  label: string
}

export interface ExportPageState {
  expectedTotal: number
  expectedIdSet: Set<number> | null
  excludedIdSet: Set<number>
  lastId: number
  seen: Set<number>
  consumed: number
  seenCursors: Set<string>
}

export interface ExportPageCheck {
  terminal: boolean
  nextCursor: string
  consumed: number
}

export class ExportPageValidationError extends Error {
  code = 'EXPORT_PAGE_INVALID'
  constructor(message: string) {
    super(message)
    this.name = 'ExportPageValidationError'
  }
}

export class ExportRequestError extends Error {
  code: string
  raw: unknown
  constructor(message: string, code = '', raw: unknown = null) {
    super(message)
    this.name = 'ExportRequestError'
    this.code = code
    this.raw = raw
  }
}

const excludedSetOf = (target: ClientTarget): Set<number> => new Set(
  (target.excludeIds ?? []).map(Number).filter(id => Number.isInteger(id) && id > 0),
)

const expectedIdSetOf = (spec: ExportTargetSpec): Set<number> | null => {
  if (!spec.expectedIds) return null
  return new Set(spec.expectedIds.map(Number).filter(id => Number.isInteger(id) && id > 0))
}

export function createExportPageState(spec: ExportTargetSpec): ExportPageState {
  if (!Number.isInteger(spec.expectedTotal) || spec.expectedTotal < 0) {
    throw new ExportPageValidationError('target expected total must be a non-negative integer')
  }
  return {
    expectedTotal: spec.expectedTotal,
    expectedIdSet: expectedIdSetOf(spec),
    excludedIdSet: excludedSetOf(spec.target),
    lastId: 0,
    seen: new Set<number>(),
    consumed: 0,
    seenCursors: new Set<string>(),
  }
}

function validatePageShape(spec: ExportTargetSpec, page: ClientExportResponse | null | undefined): ClientExportItem[] {
  if (!page || typeof page !== 'object') {
    throw new ExportPageValidationError('export page response is missing')
  }
  if (!Array.isArray(page.items)) {
    throw new ExportPageValidationError('export page items must be an array')
  }
  const total = Number(page.total)
  if (!Number.isInteger(total) || total !== spec.expectedTotal) {
    throw new ExportPageValidationError(`export page total ${String(page.total)} does not match target total ${spec.expectedTotal}`)
  }
  return page.items
}

function validatePageItems(
  spec: ExportTargetSpec,
  items: ClientExportItem[],
  expectedIdSet: Set<number> | null,
  excludedIdSet: Set<number>,
  initialLastId: number,
): { lastId: number, seen: Set<number>, consumed: number } {
  let lastId = initialLastId
  const seen = new Set<number>()
  let consumed = 0
  for (const raw of items) {
    const id = Number(raw?.id)
    if (!Number.isInteger(id) || id <= 0) {
      throw new ExportPageValidationError(`invalid client id in export page: ${String(raw?.id)}`)
    }
    if (id <= lastId) {
      throw new ExportPageValidationError(`client ids must be strictly ascending (got ${id} after ${lastId})`)
    }
    lastId = id
    if (seen.has(id)) {
      throw new ExportPageValidationError(`duplicate client id ${id} in export page`)
    }
    seen.add(id)
    consumed++
    if (excludedIdSet.has(id)) {
      throw new ExportPageValidationError(`excluded client id ${id} returned in export page`)
    }
    if (expectedIdSet && !expectedIdSet.has(id)) {
      throw new ExportPageValidationError(`unexpected client id ${id} for explicit export target`)
    }
    if (consumed > spec.expectedTotal) {
      throw new ExportPageValidationError(`export page returned more clients than target total ${spec.expectedTotal}`)
    }
  }
  return { lastId, seen, consumed }
}

const nextCursorOf = (page: ClientExportResponse): string =>
  typeof page.nextCursor === 'string' ? page.nextCursor : ''

// Cumulative validation for an actual export target. It runs on every page
// after the response arrives and before any row from that page is handed to
// rendering, so missing/duplicate/reordered/excluded clients abort without
// producing a false complete export.
export function validateExportPage(
  spec: ExportTargetSpec,
  page: ClientExportResponse,
  state: ExportPageState,
): ExportPageCheck {
  const items = validatePageShape(spec, page)
  const pageCheck = validatePageItems(spec, items, state.expectedIdSet, state.excludedIdSet, state.lastId)
  if (state.consumed + pageCheck.consumed > spec.expectedTotal) {
    throw new ExportPageValidationError(`export pages returned more clients than target total ${spec.expectedTotal}`)
  }
  for (const id of pageCheck.seen) {
    if (state.seen.has(id)) {
      throw new ExportPageValidationError(`duplicate client id ${id} across export pages`)
    }
  }
  state.lastId = pageCheck.lastId
  for (const id of pageCheck.seen) state.seen.add(id)
  state.consumed += pageCheck.consumed
  const nextCursor = nextCursorOf(page)

  if (nextCursor !== '') {
    if (items.length === 0) {
      throw new ExportPageValidationError('export page is empty but next cursor is present')
    }
    if (state.seenCursors.has(nextCursor)) {
      throw new ExportPageValidationError(`repeated export cursor ${nextCursor}`)
    }
    if (state.consumed >= spec.expectedTotal) {
      throw new ExportPageValidationError(`export cursor returned after all ${spec.expectedTotal} clients were read`)
    }
    state.seenCursors.add(nextCursor)
    return { terminal: false, nextCursor, consumed: state.consumed }
  }

  if (state.consumed !== spec.expectedTotal) {
    throw new ExportPageValidationError(`terminal export page count ${state.consumed} does not match target total ${spec.expectedTotal}`)
  }
  if (state.expectedIdSet) {
    const missing = Array.from(state.expectedIdSet).filter(id => !state.seen.has(id))
    if (missing.length > 0 || state.seen.size !== state.expectedIdSet.size) {
      throw new ExportPageValidationError(`explicit target client ids do not match (${missing.length} missing)`)
    }
  }
  return { terminal: true, nextCursor: '', consumed: state.consumed }
}

// Preview validation is deliberately per-page and never shares cumulative
// counters with an actual export: moving preview next/prev must not count as
// exported clients or corrupt export validation state.
export function validateExportPreviewPage(
  spec: ExportTargetSpec,
  page: ClientExportResponse,
): { nextCursor: string } {
  const items = validatePageShape(spec, page)
  const expectedIdSet = expectedIdSetOf(spec)
  const excludedIdSet = excludedSetOf(spec.target)
  validatePageItems(spec, items, expectedIdSet, excludedIdSet, 0)
  const nextCursor = nextCursorOf(page)
  if (nextCursor !== '' && items.length === 0) {
    throw new ExportPageValidationError('export preview page is empty but next cursor is present')
  }
  if (nextCursor === '' && items.length === 0 && spec.expectedTotal > 0) {
    throw new ExportPageValidationError('export preview page is empty on terminal page')
  }
  return { nextCursor }
}
