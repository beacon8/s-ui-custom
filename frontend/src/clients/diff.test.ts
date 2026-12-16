import { describe, it, expect } from 'vitest'
import { buildClientPatch, buildCreateClientPayload } from './diff'
import type { Client } from '@/types/clients'

const base = (): Client => ({
  id: 7,
  enable: true,
  name: 'alice',
  inbounds: [2, 1],
  links: [
    { type: 'local', uri: 'vless://local' },
    { type: 'external', uri: 'https://ext.example/sub' },
  ],
  volume: 0,
  expiry: 0,
  up: 120,
  down: 80,
  totalUp: 400,
  totalDown: 500,
  createdAt: 1700000000,
  onlineAt: 1700000010,
  desc: 'd',
  remark: 'r',
  group: 'g',
  maxConns: 5,
  ipLimit: 2,
  upMbps: 10,
  downMbps: 20,
  delayStart: false,
  autoReset: false,
  resetDays: 0,
  nextReset: 0,
  dynamicDownEnabled: true,
  dynamicDownThresholdMbps: 100,
  dynamicDownTriggerSeconds: 60,
  dynamicDownLimitMbps: 30,
  dynamicDownLimitSeconds: 600,
  dynamicDownActive: true,
  dynamicDownRemaining: 12,
  effectiveDownMbps: 30,
  uuid: 'uuid-1',
  config: { vmess: { name: 'alice', uuid: 'uuid-1' } },
  outboundId: 9,
  outboundAddress: { status: 'ok', address: '127.0.0.1', port: 1 },
  runtime: { online: true, connections: 1, ips: 1, upBps: 10, downBps: 20 },
})

describe('buildCreateClientPayload', () => {
  it('keeps writable fields and strips id, counters, timestamps and display projections', () => {
    const payload = buildCreateClientPayload(base())
    expect(payload.id).toBeUndefined()
    expect(payload.up).toBeUndefined()
    expect(payload.down).toBeUndefined()
    expect(payload.totalUp).toBeUndefined()
    expect(payload.totalDown).toBeUndefined()
    expect(payload.createdAt).toBeUndefined()
    expect(payload.onlineAt).toBeUndefined()
    expect(payload.dynamicDownActive).toBeUndefined()
    expect(payload.dynamicDownRemaining).toBeUndefined()
    expect(payload.effectiveDownMbps).toBeUndefined()
    expect(payload.outboundAddress).toBeUndefined()
    expect(payload.runtime).toBeUndefined()
    expect(payload.name).toBe('alice')
    expect(payload.links).toEqual([{ type: 'external', uri: 'https://ext.example/sub' }])
    expect(payload.outboundId).toBe(9)
    expect(payload.maxConns).toBe(5)
    expect(payload.dynamicDownEnabled).toBe(true)
  })

  it('preserves explicit zero, false and empty values', () => {
    const client = { ...base(), volume: 0, expiry: 0, maxConns: 0, enable: false, group: '', desc: '', inbounds: [], outboundId: null }
    const payload = buildCreateClientPayload(client)
    expect(payload.volume).toBe(0)
    expect(payload.expiry).toBe(0)
    expect(payload.maxConns).toBe(0)
    expect(payload.enable).toBe(false)
    expect(payload.group).toBe('')
    expect(payload.desc).toBe('')
    expect(payload.inbounds).toEqual([])
    expect(payload.outboundId).toBeUndefined()
  })
})

describe('buildClientPatch', () => {
  it('sends only the changed field with no credentials or read-only data', () => {
    const initial = base()
    const edited = { ...initial, remark: 'new remark' }
    expect(buildClientPatch(initial, edited)).toEqual({ remark: 'new remark' })
  })

  it('distinguishes explicit empty, 0 and false from untouched', () => {
    const initial = { ...base(), volume: 100, }
    const edited = {
      ...initial,
      desc: '',
      remark: '',
      group: '',
      volume: 0,
      maxConns: 0,
      ipLimit: 0,
      upMbps: 0,
      downMbps: 0,
      enable: false,
      inbounds: [],
    }
    expect(buildClientPatch(initial, edited)).toEqual({
      desc: '',
      remark: '',
      group: '',
      volume: 0,
      maxConns: 0,
      ipLimit: 0,
      upMbps: 0,
      downMbps: 0,
      enable: false,
      inbounds: [],
    })
  })

  it('does not treat local links as a change and never clears credentials implicitly', () => {
    const initial = base()
    const edited = { ...initial, links: [...initial.links!, { type: 'local' as const, uri: 'trojan://regen' }], config: { ...initial.config } }
    expect(buildClientPatch(initial, edited)).toEqual({})
  })

  it('sends config/uuid only when credentials really changed', () => {
    const initial = base()
    const edited = {
      ...initial,
      uuid: 'uuid-2',
      config: { vmess: { name: 'alice', uuid: 'uuid-2' } },
    }
    expect(buildClientPatch(initial, edited)).toEqual({
      uuid: 'uuid-2',
      config: { vmess: { name: 'alice', uuid: 'uuid-2' } },
    })
  })

  it('never writes an unbind as 0 or null outboundId, but writes a positive binding', () => {
    const initial = base()
    expect(buildClientPatch(initial, { ...initial, outboundId: null })).toEqual({})
    expect(buildClientPatch(initial, { ...initial, outboundId: 0 })).toEqual({})
    expect(buildClientPatch(initial, { ...initial, outboundId: 11 })).toEqual({ outboundId: 11 })
  })
})
