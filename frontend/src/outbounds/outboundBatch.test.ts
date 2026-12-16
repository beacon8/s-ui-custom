import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { installTransport, ok, fail, type TestTransport } from '@/clients/testTransport'
import {
  OUTBOUND_BATCH_MAX,
  buildOutboundBatchRequest,
  createOutboundBatch,
  createOutboundBatchGuard,
  parseOutboundBatchError,
} from './batch'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

let transport: TestTransport

beforeEach(() => {
  localStorage.clear()
  transport = installTransport(() => ok({ saved: true, count: 1, status: 'saved_pending_apply' }))
})

afterEach(() => {
  transport.restore()
})

describe('outbound batch adapter', () => {
  it('sends one JSON batch request with the idempotency key and keeps the same key per payload', async () => {
    const guard = createOutboundBatchGuard()
    const outbounds = [
      { type: 'socks', tag: 'a', server: '203.0.113.1', server_port: 1080, password: 'secret-a' },
      { type: 'urltest', tag: 'g', outbounds: ['a'], interval: '30s' },
    ]
    const request = buildOutboundBatchRequest(outbounds)
    const key = guard.keyFor(request)
    const msg = await createOutboundBatch(request, key)
    expect(msg.success).toBe(true)
    expect(transport.find('POST', 'api/outbounds/batch')).toHaveLength(1)
    const call = transport.find('POST', 'api/outbounds/batch')[0]
    expect(call.headers['idempotency-key']).toBe(key)
    expect(call.headers['content-type']).toContain('application/json')
    expect(call.data).toEqual({ outbounds })
    expect(guard.keyFor(buildOutboundBatchRequest(outbounds))).toBe(key)
    expect(guard.keyFor(buildOutboundBatchRequest([...outbounds, { type: 'direct', tag: 'x' }]))).not.toBe(key)
    expect(OUTBOUND_BATCH_MAX).toBe(1000)
    expect(buildOutboundBatchRequest(outbounds, true)).toEqual({ outbounds, dryRun: true })
    expect(transport.requests.some(r => r.url === 'api/save' || r.url === 'api/load')).toBe(false)
  })

  it('parses bounded safe issues and saved apply failures without credentials or retry', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/batch') {
        return fail('the batch was not created', {
          code: 'VALIDATION_FAILED',
          message: 'the batch was not created; every listed issue must be fixed first',
          issues: [{ index: 101, code: 'OUTBOUND_TAG_CONFLICT', message: 'outbound tag is already in use' }],
          issueCount: 61,
          issuesTruncated: true,
        }, 422)
      }
      return ok({})
    })
    const msg = await createOutboundBatch(buildOutboundBatchRequest([{ tag: 'x' }]), 'key-1')
    expect(msg.success).toBe(false)
    const detail = parseOutboundBatchError(msg)
    expect(detail).toMatchObject({
      code: 'VALIDATION_FAILED',
      saved: false,
      issueCount: 61,
      issuesTruncated: true,
    })
    expect(detail.issues).toEqual([{ index: 101, code: 'OUTBOUND_TAG_CONFLICT', message: 'outbound tag is already in use' }])
    expect(transport.find('POST', 'api/outbounds/batch')).toHaveLength(1)

    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/batch') {
        return fail('the batch was saved but the core rejected it', {
          code: 'CORE_APPLY_FAILED',
          message: 'the batch was saved but the core rejected it; inspect the core state before retrying',
          saved: true,
          batchId: 'imp_x',
          core: { status: 'failed', applyVersion: 7 },
        }, 500)
      }
      return ok({})
    })
    const failed = parseOutboundBatchError(await createOutboundBatch(buildOutboundBatchRequest([{ tag: 'y' }]), 'key-2'))
    expect(failed).toMatchObject({ code: 'CORE_APPLY_FAILED', saved: true, batchId: 'imp_x' })
    expect(failed.core).toMatchObject({ status: 'failed', applyVersion: 7 })
    expect(transport.find('POST', 'api/outbounds/batch')).toHaveLength(2)
  })
})
