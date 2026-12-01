import { describe, expect, it } from 'vitest'
import { formatNodeAddress, parseNodeAddress, rewriteNodeAddress } from './nodeExport'

const b64 = (text: string): string => {
  const bytes = new TextEncoder().encode(text)
  let binary = ''
  bytes.forEach((byte) => { binary += String.fromCharCode(byte) })
  return btoa(binary)
}

describe('node export address rewriting', () => {
  it('rewrites ordinary URL links without losing query or fragment', () => {
    const link = 'vless://uuid@old.example.com:443?security=reality#node'
    expect(rewriteNodeAddress(link, 'relay.example.com', 45001))
      .toBe('vless://uuid@relay.example.com:45001?security=reality#node')
    expect(parseNodeAddress(link)).toEqual({ server: 'old.example.com', serverPort: 443 })
  })

  it('brackets IPv6 addresses in preview and URLs', () => {
    expect(formatNodeAddress('2001:db8::10', 45001)).toBe('[2001:db8::10]:45001')
    expect(rewriteNodeAddress('socks5://u:p@old:1080#node', '2001:db8::10', 45001))
      .toBe('socks5://u:p@[2001:db8::10]:45001#node')
  })

  it('rewrites VMess JSON payloads', () => {
    const original = `vmess://${b64(JSON.stringify({ v: '2', add: 'old.example.com', port: '443', id: 'uuid', ps: 'node' }))}`
    const rewritten = rewriteNodeAddress(original, '203.0.113.20', 46002)
    expect(parseNodeAddress(rewritten)).toEqual({ server: '203.0.113.20', serverPort: 46002 })
  })

  it('returns null for malformed links', () => {
    expect(parseNodeAddress('not a link')).toBeNull()
    expect(parseNodeAddress('vmess://%%%')).toBeNull()
  })
})
