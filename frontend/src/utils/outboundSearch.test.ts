import { describe, expect, it } from 'vitest'
import { matchesOutboundBatchSearch, matchesOutboundSearch, parseBatchOutboundSearch } from './outboundSearch'

describe('outbound search', () => {
  const outbound = { tag: 'US-Node', server: 'example.com', server_port: 443 }

  it('matches an empty query', () => {
    expect(matchesOutboundSearch(outbound, '  ')).toBe(true)
  })

  it('matches tag, server and port case-insensitively', () => {
    expect(matchesOutboundSearch(outbound, 'us-node')).toBe(true)
    expect(matchesOutboundSearch(outbound, 'EXAMPLE')).toBe(true)
    expect(matchesOutboundSearch(outbound, '443')).toBe(true)
  })

  it('requires every whitespace-separated term to match a field', () => {
    expect(matchesOutboundSearch(outbound, 'us 443')).toBe(true)
    expect(matchesOutboundSearch(outbound, 'us 8443')).toBe(false)
  })

  it('does not match an unrelated value', () => {
    expect(matchesOutboundSearch(outbound, 'hysteria')).toBe(false)
  })
})

describe('batch outbound search', () => {
  const outbound = { tag: 'HK-01', server: 'hk.example.com', server_port: 443 }

  it('treats rows as a union', () => {
    const rows = parseBatchOutboundSearch('HK-01\nJP-02')
    expect(matchesOutboundBatchSearch(outbound, rows)).toBe(true)
    expect(matchesOutboundBatchSearch({ tag: 'JP-02', server: 'jp', server_port: 1 }, rows)).toBe(true)
    expect(matchesOutboundBatchSearch({ tag: 'US-03', server: 'us', server_port: 1 }, rows)).toBe(false)
  })

  it('requires every term of one row but allows them across fields', () => {
    const rows = parseBatchOutboundSearch('HK 443')
    expect(matchesOutboundBatchSearch(outbound, rows)).toBe(true)
    expect(matchesOutboundBatchSearch({ tag: 'HK-01', server: 'hk', server_port: 80 }, rows)).toBe(false)
  })

  it('accepts CRLF, ignores blank lines and repeated rows, and is case-insensitive', () => {
    const rows = parseBatchOutboundSearch('  HK-01 \r\n\r\nhk-01\r\nJP-02\r\n')
    expect(rows).toEqual([['hk-01'], ['jp-02']])
    expect(matchesOutboundBatchSearch(outbound, rows)).toBe(true)
  })

  it('matches everything when no row survives parsing', () => {
    expect(parseBatchOutboundSearch('  \r\n \n')).toEqual([])
    expect(matchesOutboundBatchSearch(outbound, parseBatchOutboundSearch(''))).toBe(true)
  })
})
