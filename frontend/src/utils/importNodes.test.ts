import { describe, expect, it } from 'vitest'
import { classifyNodeLines, importGroupName, localizeImportErrorCode } from './importNodes'

describe('classifyNodeLines', () => {
  it('keeps original line numbers across blank lines', () => {
    const lines = classifyNodeLines('192.0.2.1:1080:u:p\n\nsocks5://u:p@192.0.2.2:1080\n')
    expect(lines).toEqual([
      { raw: '192.0.2.1:1080:u:p', line: 1 },
      { uri: 'socks5://u:p@192.0.2.2:1080', line: 3 },
    ])
  })

  it('trims surrounding whitespace but keeps the rest of the line', () => {
    expect(classifyNodeLines('  192.0.2.1:1080:u:p @ x  ')[0].raw).toBe('192.0.2.1:1080:u:p @ x')
  })

  it('returns nothing for an empty paste', () => {
    expect(classifyNodeLines('\n  \n')).toEqual([])
  })
})

describe('importGroupName', () => {
  it('matches the documented intervals', () => {
    expect(importGroupName('US', 1, 1)).toBe('US-1-1')
    expect(importGroupName('US', 1, 10)).toBe('US-1-10')
    expect(importGroupName('US', 2, 10)).toBe('US-2-11')
  })

  it('is empty without a prefix or members', () => {
    expect(importGroupName('  ', 1, 3)).toBe('')
    expect(importGroupName('US', 1, 0)).toBe('')
  })
})


describe('localizeImportErrorCode', () => {
  it('maps known codes for the Chinese UI and keeps other locales on the original server message', () => {
    expect(localizeImportErrorCode('CLIENT_NAME_CONFLICT', 'client name is already in use', 'zhHans')).toBe('客户名称已被占用')
    expect(localizeImportErrorCode('OUTBOUND_TAG_CONFLICT', 'outbound tag is already in use', 'zhHans')).toBe('出站标签已被占用')
    expect(localizeImportErrorCode('SOME_FUTURE_CODE', 'future error', 'zhHans')).toBe('导入失败，请稍后重试。')
    expect(localizeImportErrorCode('CLIENT_NAME_CONFLICT', 'client name is already in use', 'en')).toBe('client name is already in use')
    expect(localizeImportErrorCode('SOME_FUTURE_CODE', 'future error', 'zhtw')).toBe('future error')
  })
})
