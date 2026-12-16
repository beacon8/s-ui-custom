import { describe, it, expect } from 'vitest'
import {
  buildRebindRequest,
  isValidRebindCommitResult,
  isValidRebindDryRunResult,
  parseCanonicalPositiveId,
  parseRebindPairs,
  validateRebindMapping,
} from './rebind'

describe('rebind mapping parsing and validation', () => {
  it('parses explicit three-column maps with spaces, tabs or commas and preserves null old binding', () => {
    const parsed = parseRebindPairs('101\t5\t8\n102  null  9\n103, 42, 77\r\n\n')
    expect(parsed).toEqual({
      ok: true,
      pairs: [
        { clientId: 101, expectedOutboundId: 5, outboundId: 8 },
        { clientId: 102, expectedOutboundId: null, outboundId: 9 },
        { clientId: 103, expectedOutboundId: 42, outboundId: 77 },
      ],
    })
  })

  it('rejects names, missing columns, blank cells, leading zeros, signs and unsafe numbers', () => {
    expect(parseCanonicalPositiveId('001')).toBeNull()
    expect(parseCanonicalPositiveId('+1')).toBeNull()
    expect(parseCanonicalPositiveId('1e2')).toBeNull()
    expect(parseCanonicalPositiveId(String(Number.MAX_SAFE_INTEGER + 1))).toBeNull()
    expect(parseRebindPairs('alice 5 8')).toEqual({ ok: false, code: 'clientId', line: 1 })
    expect(parseRebindPairs('101 5')).toEqual({ ok: false, code: 'columns', line: 1 })
    expect(parseRebindPairs('101,,8')).toEqual({ ok: false, code: 'columns', line: 1 })
    expect(parseRebindPairs('101 NULL 8')).toEqual({ ok: false, code: 'expected', line: 1 })
    expect(parseRebindPairs('101 0 8')).toEqual({ ok: false, code: 'expected', line: 1 })
    expect(parseRebindPairs('101 5 null')).toEqual({ ok: false, code: 'outbound', line: 1 })
    expect(parseRebindPairs('101 5 0')).toEqual({ ok: false, code: 'outbound', line: 1 })
    expect(parseRebindPairs('101\n\n')).toEqual({ ok: false, code: 'columns', line: 1 })
    expect(parseRebindPairs(' \n ')).toEqual({ ok: false, code: 'empty' })
  })

  it('rejects duplicate clients and duplicate target outbounds', () => {
    expect(parseRebindPairs('1 5 8\n1 null 9')).toEqual({ ok: false, code: 'duplicateClient', line: 2, id: 1 })
    expect(parseRebindPairs('1 5 8\n2 null 8')).toEqual({ ok: false, code: 'duplicateOutbound', line: 2, id: 8 })
    // Many clients may currently share an outbound. Only the new target must be unique.
    expect(parseRebindPairs('1 5 8\n2 5 9').ok).toBe(true)
  })

  it('requires exact one-to-one mapping against explicit IDs or a frozen target count', () => {
    const pairs = parseRebindPairs('1 5 8\n2 null 9')
    if (!pairs.ok) throw new Error('fixture parse failed')
    expect(validateRebindMapping(pairs.pairs, { mode: 'selected', explicitIds: [2, 1], targetCount: 2 })).toEqual({ ok: true })
    expect(validateRebindMapping(pairs.pairs, { mode: 'selected', explicitIds: [1], targetCount: 1 })).toEqual({ ok: false, code: 'targetIdsMismatch' })
    expect(validateRebindMapping(pairs.pairs, { mode: 'ids', explicitIds: [1, 3], targetCount: 2 })).toEqual({ ok: false, code: 'targetIdsMismatch' })
    expect(validateRebindMapping(pairs.pairs, { mode: 'snapshot', targetCount: 3 })).toEqual({ ok: false, code: 'targetCountMismatch', pairs: 2, target: 3 })
    expect(validateRebindMapping(pairs.pairs, { mode: 'snapshot', targetCount: 2 })).toEqual({ ok: true })
    expect(validateRebindMapping(pairs.pairs, { mode: 'snapshot', targetCount: 0 })).toEqual({ ok: false, code: 'noTarget' })
  })

  it('builds the shared batch request with dryRun and all three keys per pair', () => {
    expect(buildRebindRequest({ ids: [1, 2] }, [
      { clientId: 1, expectedOutboundId: null, outboundId: 8 },
      { clientId: 2, expectedOutboundId: 5, outboundId: 9 },
    ], true)).toEqual({
      target: { ids: [1, 2] },
      action: 'rebindOutbounds',
      params: {
        dryRun: true,
        pairs: [
          { clientId: 1, expectedOutboundId: null, outboundId: 8 },
          { clientId: 2, expectedOutboundId: 5, outboundId: 9 },
        ],
      },
    })
    expect(buildRebindRequest({ selectionId: 's1', excludeIds: [3] }, [], false)).toEqual({
      target: { selectionId: 's1', excludeIds: [3] },
      action: 'rebindOutbounds',
      params: { dryRun: false, pairs: [] },
    })
  })

  it('validates dry-run and commit response shapes without accepting fake success', () => {
    expect(isValidRebindDryRunResult({ matched: 2, changed: 1, dryRun: true })).toBe(true)
    expect(isValidRebindDryRunResult({ matched: 2, changed: 1, dryRun: false })).toBe(false)
    expect(isValidRebindDryRunResult({ matched: 1, changed: 2, dryRun: true })).toBe(false)
    expect(isValidRebindDryRunResult({ matched: -1, changed: 0, dryRun: true })).toBe(false)
    expect(isValidRebindDryRunResult({ matched: 2 })).toBe(false)

    expect(isValidRebindCommitResult({ matched: 1, changed: 1, apply: { state: 'applied' } })).toBe(true)
    expect(isValidRebindCommitResult({ matched: 1, changed: 1, apply: { state: 'pending' } })).toBe(true)
    expect(isValidRebindCommitResult({ matched: 1, changed: 1, apply: { state: 'failed', error: 'x' } })).toBe(true)
    expect(isValidRebindCommitResult({ matched: 1, changed: 1 })).toBe(false)
    expect(isValidRebindCommitResult({ matched: 1, changed: 1, apply: { state: 'unknown' } })).toBe(false)
    expect(isValidRebindCommitResult({ matched: 1, changed: 1, apply: null })).toBe(false)
  })
})
