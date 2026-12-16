import { describe, it, expect } from 'vitest'
import {
  createExportPageState,
  ExportPageValidationError,
  validateExportPage,
  validateExportPreviewPage,
  type ExportTargetSpec,
} from './exportPages'
import type { ClientExportItem, ClientExportResponse } from '@/types/clients'

const item = (id: number, links = 1): ClientExportItem => ({
  id,
  name: `client-${id}`,
  links: Array.from({ length: links }, (_, i) => ({
    type: 'local' as const,
    remark: `in-${i}`,
    uri: `vless://uuid-${id}-${i}@host${id}.example:443#c${id}`,
  })),
  outboundAddress: null,
})

const page = (ids: number[], total: number, nextCursor = '', links: (id: number) => number = () => 1): ClientExportResponse => ({
  items: ids.map(id => item(id, links(id))),
  total,
  nextCursor,
})

const spec = (overrides: Partial<ExportTargetSpec> = {}): ExportTargetSpec => ({
  target: { ids: [5, 2, 9] },
  expectedTotal: 3,
  expectedIds: [5, 2, 9],
  label: 'ids:5',
  ...overrides,
})

const expectInvalid = (fn: () => unknown, pattern?: RegExp) => {
  try {
    fn()
  } catch (error) {
    expect(error).toBeInstanceOf(ExportPageValidationError)
    if (pattern) expect((error as Error).message).toMatch(pattern)
    return
  }
  throw new Error('expected ExportPageValidationError')
}

describe('validateExportPage cumulative target validation', () => {
  it('accepts arbitrary input order and ascending responses, counting zero-link and multi-link clients as one each', () => {
    const target = spec()
    const state = createExportPageState(target)
    const first = validateExportPage(target, {
      items: [item(2, 0), item(5, 3)],
      total: 3,
      nextCursor: 'c2',
    }, state)
    expect(first.terminal).toBe(false)
    expect(state.consumed).toBe(2)
    const second = validateExportPage(target, {
      items: [item(9, 0)],
      total: 3,
      nextCursor: '',
    }, state)
    expect(second.terminal).toBe(true)
    expect(state.consumed).toBe(3)
    expect(state.seen).toEqual(new Set([2, 5, 9]))
  })

  it('validates multiple explicit target batches independently and sums to the full target count', () => {
    const ids = Array.from({ length: 101 }, (_, i) => 101 - i) // arbitrary order input
    const chunks = [ids.slice(0, 100), ids.slice(100)]
    let total = 0
    for (const chunk of chunks) {
      const target: ExportTargetSpec = { target: { ids: chunk }, expectedTotal: chunk.length, expectedIds: chunk, label: 'ids' }
      const state = createExportPageState(target)
      const sorted = [...chunk].sort((a, b) => a - b)
      validateExportPage(target, { items: sorted.map(id => item(id, 0)), total: chunk.length, nextCursor: '' }, state)
      expect(state.consumed).toBe(chunk.length)
      total += state.consumed
    }
    expect(total).toBe(101)
  })

  it('rejects wrong totals, non-ascending/duplicate IDs, wrong IDs, excluded IDs and audit before render', () => {
    expectInvalid(() => validateExportPage(spec(), page([2, 5, 9], 4), createExportPageState(spec())), /total/i)
    expectInvalid(() => validateExportPage(spec(), page([5, 2], 3, 'c2'), createExportPageState(spec())), /ascending|order/i)
    expectInvalid(() => validateExportPage(spec(), page([2, 2], 3, 'c2'), createExportPageState(spec())), /ascending|order/i)
    expectInvalid(() => validateExportPage(spec(), page([2, 7], 3, 'c2'), createExportPageState(spec())), /unexpected|id/i)
    const filtered = spec({
      target: { selectionId: 'sel', excludeIds: [5] },
      expectedIds: undefined,
      expectedTotal: 2,
    })
    expectInvalid(() => validateExportPage(filtered, page([2, 5], 2), createExportPageState(filtered)), /excluded/i)
  })

  it('rejects empty non-terminal page, repeated cursor, cursor after completion, and missing/incomplete terminal page', () => {
    const target = spec()
    const state1 = createExportPageState(target)
    expectInvalid(() => validateExportPage(target, page([], 3, 'c2'), state1), /empty/i)

    const state2 = createExportPageState(target)
    validateExportPage(target, page([2], 3, 'same'), state2)
    expectInvalid(() => validateExportPage(target, page([5], 3, 'same'), state2), /cursor/i)

    const state3 = createExportPageState(target)
    expectInvalid(() => validateExportPage(target, page([2, 5, 9], 3, 'more'), state3), /cursor|complete|all/i)

    const state4 = createExportPageState(target)
    validateExportPage(target, page([2], 3, 'c2'), state4)
    expectInvalid(() => validateExportPage(target, page([5], 3, ''), state4), /total|mismatch/i)

    const state5 = createExportPageState(target)
    validateExportPage(target, page([2, 5], 3, 'c2'), state5)
    expectInvalid(() => validateExportPage(target, page([9], 3, 'c2'), state5), /cursor/i)
  })

  it('keeps preview validation per-page and does not accumulate into export state', () => {
    const target = spec()
    // Preview next/prev pages are validated independently.
    expect(() => validateExportPreviewPage(target, page([2, 5], 3, 'c2'))).not.toThrow()
    expect(() => validateExportPreviewPage(target, page([9], 3, ''))).not.toThrow()
    expect(() => validateExportPreviewPage(target, page([5, 2], 3, 'c2'))).toThrow(ExportPageValidationError)
    expect(() => validateExportPreviewPage(target, page([], 3, ''))).toThrow(ExportPageValidationError)
    // Actual export starts from a fresh cumulative state and still completes.
    const state = createExportPageState(target)
    expect(() => validateExportPage(target, page([2, 5], 3, 'c2'), state)).not.toThrow()
    expect(() => validateExportPage(target, page([9], 3, ''), state)).not.toThrow()
    expect(state.consumed).toBe(3)
  })
})
