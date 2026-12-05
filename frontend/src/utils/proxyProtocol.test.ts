import { describe, expect, it } from 'vitest'
import type { ProxyProtocol } from '@/types/inbounds'
import {
  PROXY_PROTOCOL_DEFAULT_CIDR,
  newInboundProxyProtocol,
  proxyProtocolDefaults,
  proxyProtocolMode,
  trustsAllIPv4,
} from './proxyProtocol'

describe('proxy protocol modes', () => {
  it('treats a missing policy as off', () => {
    expect(proxyProtocolMode(undefined)).toBe('off')
    expect(proxyProtocolMode(null)).toBe('off')
  })

  it('maps the legacy boolean to strict/off', () => {
    expect(proxyProtocolMode({ enabled: true, trustedCidrs: ['10.0.0.0/8'], headerTimeout: 5 })).toBe('strict')
    expect(proxyProtocolMode({ enabled: false, trustedCidrs: [], headerTimeout: 5 })).toBe('off')
  })

  it('prefers an explicit mode over the legacy boolean', () => {
    expect(proxyProtocolMode({ enabled: true, mode: 'auto', trustedCidrs: [], headerTimeout: 5 })).toBe('auto')
    expect(proxyProtocolMode({ enabled: false, mode: 'off', trustedCidrs: [], headerTimeout: 5 })).toBe('off')
  })

  it('keeps trusted CIDRs and timeout when normalizing', () => {
    const policy: ProxyProtocol = {
      enabled: true,
      mode: 'auto',
      trustedCidrs: ['192.0.2.0/24', '2001:db8::/32'],
      headerTimeout: 9,
    }
    expect(proxyProtocolDefaults(policy)).toEqual(policy)
    expect(proxyProtocolDefaults(policy).trustedCidrs).not.toBe(policy.trustedCidrs)
  })

  it('falls back to five seconds without a usable timeout', () => {
    expect(proxyProtocolDefaults({ enabled: false, trustedCidrs: [], headerTimeout: 0 }).headerTimeout).toBe(5)
  })

  it('creates new inbounds in auto mode trusting all IPv4', () => {
    expect(newInboundProxyProtocol()).toEqual({
      enabled: true,
      mode: 'auto',
      trustedCidrs: [PROXY_PROTOCOL_DEFAULT_CIDR],
      headerTimeout: 5,
    })
  })

  it('detects 0.0.0.0/0 with surrounding whitespace', () => {
    expect(trustsAllIPv4([' 0.0.0.0/0 '])).toBe(true)
    expect(trustsAllIPv4(['10.0.0.0/8'])).toBe(false)
    expect(trustsAllIPv4([])).toBe(false)
  })
})
