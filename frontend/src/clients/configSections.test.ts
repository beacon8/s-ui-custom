import { describe, it, expect } from 'vitest'
import {
  cloneConfigSectionValue,
  configSectionApplyAlertType,
  configSectionApplyNotice,
  configSectionPath,
  isConfigSectionConflict,
} from './configSections'

describe('config section helper', () => {
  it('builds explicit independent section resource paths', () => {
    expect(configSectionPath('dns')).toBe('api/config/sections/dns')
    expect(configSectionPath('route')).toBe('api/config/sections/route')
  })

  it('clones only object values and falls back for malformed section bodies', () => {
    const source = { servers: [{ tag: 'dns-a', server: '203.0.113.10' }], rules: [] }
    const cloned = cloneConfigSectionValue(source, { servers: [], rules: [] })
    expect(cloned).toEqual(source)
    expect(cloned).not.toBe(source)
    expect(cloned.servers[0]).not.toBe(source.servers[0])
    expect(cloneConfigSectionValue(null, { rules: [] })).toEqual({ rules: [] })
    expect(cloneConfigSectionValue(['bad'], { rules: [] })).toEqual({ rules: [] })
  })

  it('distinguishes saved from applied, pending and failed notices', () => {
    const t = (key: string) => ({
      'actions.save': 'Save',
      'success': 'success',
      'client.applyPendingSaved': 'Saved; waiting to apply',
      'client.applyApplied': 'Applied',
      'client.applyFailed': 'Apply failed',
      'client.applyNotRequired': 'Not required',
    } as Record<string, string>)[key] ?? key
    expect(configSectionApplyNotice({ state: 'pending' }, t)).toBe('Saved; waiting to apply')
    expect(configSectionApplyNotice({ state: 'applied' }, t)).toBe('Save success · Applied')
    expect(configSectionApplyNotice({ state: 'failed' }, t)).toBe('Save success · Apply failed')
    expect(configSectionApplyNotice({ state: 'notRequired' }, t)).toBe('Save success · Not required')
    expect(configSectionApplyAlertType({ state: 'pending' })).toBe('warning')
    expect(configSectionApplyAlertType({ state: 'applied' })).toBe('success')
    expect(configSectionApplyAlertType({ state: 'failed' })).toBe('error')
  })

  it('recognises structured section conflicts without string matching', () => {
    expect(isConfigSectionConflict({ success: false, msg: '', obj: { code: 'CONFIG_SECTION_CONFLICT' } })).toBe(true)
    expect(isConfigSectionConflict({ success: false, msg: 'changed', obj: { code: 'INVALID_VERSION' } })).toBe(false)
    expect(isConfigSectionConflict({ success: false, msg: 'conflict', obj: null })).toBe(false)
  })
})
