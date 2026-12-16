import { describe, it, expect } from 'vitest'
import {
  basicsJsonEqual,
  buildBasicsPatch,
  emptyBasicsDraft,
  hasBasicsChanges,
  normalizeBasicsSection,
} from './basicsSection'

describe('basics section patch helper', () => {
  it('normalizes owned keys with safe defaults and tracks server presence', () => {
    const loaded = normalizeBasicsSection({
      log: { level: 'info' },
      http_clients: [{ tag: 'shared' }],
      dns: { servers: [] },
    })
    expect(loaded.draft.log).toEqual({ level: 'info' })
    expect(loaded.draft.ntp).toEqual({})
    expect(loaded.draft.experimental).toEqual({})
    expect(loaded.draft.http_clients).toEqual([{ tag: 'shared' }])
    expect(loaded.present).toEqual({ log: true, ntp: false, experimental: false, http_clients: true })
    expect(normalizeBasicsSection(null).present).toEqual({ log: false, ntp: false, experimental: false, http_clients: false })
  })

  it('omits unchanged and never-present keys while sending edited keys only', () => {
    const baseline = normalizeBasicsSection({
      log: { level: 'info', output: '/var/log/sui.log' },
      ntp: { enabled: true, server: 'time.example' },
      experimental: { cache_file: { enabled: false } },
      http_clients: [{ tag: 'shared' }],
    })
    const draft = JSON.parse(JSON.stringify(baseline.draft))
    draft.log.level = 'debug'
    const patch = buildBasicsPatch(baseline.draft, draft, baseline.present)
    expect(patch).toEqual({ log: { level: 'debug', output: '/var/log/sui.log' } })
    expect(Object.keys(patch)).not.toContain('ntp')
    expect(Object.keys(patch)).not.toContain('experimental')
    expect(Object.keys(patch)).not.toContain('http_clients')
    expect(hasBasicsChanges(baseline.draft, draft, baseline.present)).toBe(true)
    expect(hasBasicsChanges(baseline.draft, JSON.parse(JSON.stringify(baseline.draft)), baseline.present)).toBe(false)
  })

  it('keeps nested deletion as absence, not null, and distinguishes explicit top-level delete from omission', () => {
    const baseline = normalizeBasicsSection({
      log: { level: 'info', output: '/var/log/sui.log' },
      ntp: { enabled: true },
    })
    const draft = JSON.parse(JSON.stringify(baseline.draft))
    delete draft.log.level
    const patch = buildBasicsPatch(baseline.draft, draft, baseline.present)
    expect(patch.log).toEqual({ output: '/var/log/sui.log' })
    expect(Object.prototype.hasOwnProperty.call(patch.log as object, 'level')).toBe(false)
    expect(Object.keys(patch)).not.toContain('ntp')

    // Top-level deletion sends null only when the key existed on the server.
    const explicit = JSON.parse(JSON.stringify(baseline.draft))
    delete explicit.ntp
    expect(buildBasicsPatch(baseline.draft, explicit, baseline.present)).toEqual({ ntp: null })
    const absentBaseline = normalizeBasicsSection({ log: { level: 'info' } })
    const absentDraft = JSON.parse(JSON.stringify(absentBaseline.draft))
    delete absentDraft.ntp
    expect(buildBasicsPatch(absentBaseline.draft, absentDraft, absentBaseline.present)).toEqual({})
  })

  it('treats undefined object members as equal to absent keys', () => {
    expect(basicsJsonEqual({ a: 1, ignored: undefined }, { a: 1 })).toBe(true)
    expect(basicsJsonEqual({ a: 1 }, { a: 2 })).toBe(false)
    expect(emptyBasicsDraft().http_clients).toEqual([])
  })
})
