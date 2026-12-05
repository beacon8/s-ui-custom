// Metadata used by the client editor and the QR dialog to tell one line from
// another. It only reads the URI; it never rewrites the value that is copied.

export interface LinkMeta {
  protocol: string
  endpoint: string
  remark: string
}

const decodeBase64Text = (value: string): string => {
  try {
    const normalized = value.replace(/-/g, '+').replace(/_/g, '/')
    const padding = normalized.length % 4 === 0 ? '' : '='.repeat(4 - (normalized.length % 4))
    const binary = atob(normalized + padding)
    const bytes = Uint8Array.from(binary, c => c.charCodeAt(0))
    return new TextDecoder().decode(bytes)
  } catch {
    return ''
  }
}

const decodePart = (value: string): string => {
  try {
    return decodeURIComponent(value)
  } catch {
    return value
  }
}

const protocolLabel = (scheme: string): string => {
  const value = scheme.toLowerCase()
  switch (value) {
    case 'socks': return 'SOCKS5'
    case 'mixed': return 'MIXED'
    case 'ss': return 'SS'
    case 'hysteria2': return 'HY2'
    case 'hysteria': return 'HY'
    default: return value ? value.toUpperCase() : ''
  }
}

const formatEndpoint = (host: string, port: string): string => {
  if (!host) return ''
  const cleanHost = host.startsWith('[') ? host : (/^[0-9a-f:]+$/i.test(host) && host.includes(':') ? `[${host}]` : host)
  return port ? `${cleanHost}:${port}` : cleanHost
}

const hostPortFromText = (text: string): string => {
  // Prefer the authority after the last '@'; a trailing fragment/query must not
  // hide the port.
  const body = text.split('#')[0].split('?')[0]
  const authority = body.lastIndexOf('@') >= 0 ? body.slice(body.lastIndexOf('@') + 1) : body
  const match = authority.match(/(\[[0-9a-fA-F:]+\]|[A-Za-z0-9._-]+):(\d{1,5})/)
  if (!match) return ''
  return formatEndpoint(match[1], match[2])
}

const parseVmess = (uri: string): Partial<LinkMeta> => {
  const decoded = decodeBase64Text(uri.slice('vmess://'.length).split('#')[0])
  if (!decoded) return {}
  try {
    const data = JSON.parse(decoded) as Record<string, unknown>
    return {
      endpoint: formatEndpoint(String(data.add ?? ''), String(data.port ?? '')),
      remark: String(data.ps ?? ''),
    }
  } catch {
    return {}
  }
}

export function linkMeta(uri: string): LinkMeta {
  const value = (uri ?? '').trim()
  if (!value) return { protocol: '', endpoint: '', remark: '' }
  const scheme = (value.split('://')[0] ?? '').toLowerCase()
  const protocol = protocolLabel(scheme)
  let remark = ''

  if (scheme === 'vmess') {
    const parsed = parseVmess(value)
    if (parsed.remark) remark = parsed.remark
    if (parsed.endpoint) return { protocol, endpoint: parsed.endpoint, remark }
  }

  // ss:// carries its authority either as plain userinfo@host:port or as one
  // base64 block, so URL() would mistake the legacy form for a hostname.
  if (scheme === 'ss') {
    const raw = value.slice('ss://'.length)
    if (!remark && raw.includes('#')) remark = decodePart(raw.slice(raw.indexOf('#') + 1))
    let endpoint = hostPortFromText(raw)
    if (!endpoint) {
      endpoint = hostPortFromText(decodeBase64Text(raw.split('#')[0].split('?')[0]))
    }
    if (endpoint) return { protocol, endpoint, remark }
  }

  try {
    const url = new URL(value)
    if (!remark && url.hash) remark = decodePart(url.hash.slice(1))
    let endpoint = ''
    if (url.hostname) {
      endpoint = formatEndpoint(url.hostname, url.port)
    }
    if (endpoint) return { protocol, endpoint, remark }
  } catch {
    // Some hand-written URIs are not URL-parsable.
  }

  const endpoint = hostPortFromText(value)
  if (!remark && value.includes('#')) remark = decodePart(value.slice(value.indexOf('#') + 1))
  return { protocol, endpoint, remark }
}
