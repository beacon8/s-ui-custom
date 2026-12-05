import { describe, expect, it } from 'vitest'
import { linkMeta } from './linkMeta'

const base64 = (value: string): string => btoa(String.fromCharCode(...new TextEncoder().encode(value)))

describe('linkMeta', () => {
  it('reads protocol, endpoint and fragment from a normal URI', () => {
    expect(linkMeta('vless://uuid@hk.example.test:35028?security=tls#香港入口%20A')).toEqual({
      protocol: 'VLESS',
      endpoint: 'hk.example.test:35028',
      remark: '香港入口 A',
    })
  })

  it('keeps IPv6 literals bracketed', () => {
    expect(linkMeta('trojan://pass@[2001:db8::10]:443#IPv6%20line').endpoint).toBe('[2001:db8::10]:443')
  })

  it('decodes vmess base64 JSON', () => {
    const body = base64(JSON.stringify({ add: 'jp.example.test', port: 8443, ps: '日本备用' }))
    expect(linkMeta(`vmess://${body}`)).toEqual({ protocol: 'VMESS', endpoint: 'jp.example.test:8443', remark: '日本备用' })
  })

  it('handles a legacy base64 shadowsocks link', () => {
    const body = base64('aes-256-gcm:secret@hk.example.test:8388')
    expect(linkMeta(`ss://${body}#HK`).endpoint).toBe('hk.example.test:8388')
  })

  it('falls back without throwing on an unparsable value', () => {
    expect(() => linkMeta('not a uri')).not.toThrow()
    expect(linkMeta('')).toEqual({ protocol: '', endpoint: '', remark: '' })
  })
})
