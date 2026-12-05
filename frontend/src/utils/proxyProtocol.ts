import type { ProxyProtocol, ProxyProtocolMode } from '@/types/inbounds'

export const PROXY_PROTOCOL_DEFAULT_CIDR = '0.0.0.0/0'
export const PROXY_PROTOCOL_DEFAULT_TIMEOUT = 5

const MODES: ProxyProtocolMode[] = ['off', 'strict', 'auto']

// Old rows only stored enabled. enabled=true meant "require a header", which
// is strict mode; enabled=false (or a missing policy) means off. Historical
// rows are never upgraded to auto implicitly.
export function proxyProtocolMode(policy?: ProxyProtocol | null): ProxyProtocolMode {
  if (!policy) return 'off'
  if (policy.mode && MODES.includes(policy.mode)) return policy.mode
  return policy.enabled ? 'strict' : 'off'
}

export function proxyProtocolDefaults(source?: ProxyProtocol | null): ProxyProtocol {
  const mode = proxyProtocolMode(source)
  const timeout = source?.headerTimeout && source.headerTimeout > 0
    ? source.headerTimeout
    : PROXY_PROTOCOL_DEFAULT_TIMEOUT
  return {
    enabled: mode !== 'off',
    mode,
    trustedCidrs: [...(source?.trustedCidrs ?? [])],
    headerTimeout: timeout,
  }
}

// A brand-new TCP inbound starts in auto mode trusting every IPv4 source.
// Only the add form uses this; editing keeps whatever the row already has.
export function newInboundProxyProtocol(): ProxyProtocol {
  return {
    enabled: true,
    mode: 'auto',
    trustedCidrs: [PROXY_PROTOCOL_DEFAULT_CIDR],
    headerTimeout: PROXY_PROTOCOL_DEFAULT_TIMEOUT,
  }
}

export function trustsAllIPv4(cidrs: string[]): boolean {
  return cidrs.some(cidr => cidr.trim() === PROXY_PROTOCOL_DEFAULT_CIDR)
}
