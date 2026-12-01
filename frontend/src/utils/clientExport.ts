import type { OutboundAddressEntry } from './outboundAddress'
import { buildXlsx, type XlsxColumn } from './xlsx'

// Shared, pure pieces of the XLSX + QR ZIP export. The modal owns the reactive
// rows; everything here is deterministic so the order, credentials, file names
// and workbook can be unit tested without a browser.

export interface SocksEntry {
  host: string
  port: number
  username: string
  password: string
  label: string
}

export interface ExportRow {
  key: string
  clientId: number
  clientName: string
  inboundTag: string
  protocol: string
  uri: string
  server: string
  serverPort: number
  credential: string
}

export interface ExportSheetRow {
  clientName: string
  ip: string
  socks: string
  credential: string
  link: string
}

const decodeBase64Text = (value: string): string => {
  const normalized = value.replace(/-/g, '+').replace(/_/g, '/')
  const padding = normalized.length % 4 === 0 ? '' : '='.repeat(4 - (normalized.length % 4))
  const binary = atob(normalized + padding)
  const bytes = Uint8Array.from(binary, c => c.charCodeAt(0))
  return new TextDecoder().decode(bytes)
}

const decodeUrlPart = (value: string): string => {
  try {
    return decodeURIComponent(value)
  } catch {
    return value
  }
}

export const protocolOfUri = (uri: string): string => {
  const scheme = uri.split('://')[0]?.toLowerCase() ?? ''
  return scheme || 'node'
}

// nodeCredential returns the credential that is actually in use for this node
// link. Reading it back from the final link (which was generated from the
// client config by util/genLink.go) keeps historical clients, custom passwords
// and Shadowsocks 2022's combined password consistent with what is exported.
export const nodeCredential = (uri: string): string => {
  const scheme = protocolOfUri(uri)
  try {
    if (scheme === 'vmess') {
      const body = decodeBase64Text(uri.slice('vmess://'.length))
      const data = JSON.parse(body) as Record<string, unknown>
      return String(data.id ?? '')
    }
    if (scheme === 'ss') {
      const body = uri.slice('ss://'.length).split('#')[0].split('?')[0]
      const at = body.lastIndexOf('@')
      if (at < 0) return ''
      const decoded = decodeBase64Text(decodeUrlPart(body.slice(0, at)))
      const fields = decoded.split(':')
      return fields.length > 1 ? fields.slice(1).join(':') : ''
    }
    if (scheme === 'http2' || scheme === 'http2://') {
      const body = decodeBase64Text(uri.slice('http2://'.length))
      const at = body.lastIndexOf('@')
      const userInfo = at >= 0 ? body.slice(0, at) : body
      const colon = userInfo.indexOf(':')
      return colon >= 0 ? userInfo.slice(colon + 1) : ''
    }
    const url = new URL(uri)
    if (scheme === 'hysteria') return url.searchParams.get('auth') ?? ''
    // TUIC authenticates with uuid:password, but the UUID is the identity the
    // column is named after; every other protocol's secret is its password.
    if (scheme === 'tuic' || scheme === 'vless') return decodeUrlPart(url.username)
    if (url.password) return decodeUrlPart(url.password)
    return decodeUrlPart(url.username)
  } catch {
    return ''
  }
}

export const parseSocksLink = (uri: string): SocksEntry | null => {
  if (protocolOfUri(uri) !== 'socks5') return null
  try {
    const url = new URL(uri)
    const host = url.hostname.replace(/^\[|\]$/g, '')
    const port = Number(url.port)
    if (!host || !Number.isInteger(port) || port < 1 || port > 65535) return null
    return {
      host,
      port,
      username: decodeUrlPart(url.username),
      password: decodeUrlPart(url.password),
      label: decodeUrlPart(uri.split('#')[1] ?? '') || host,
    }
  } catch {
    return null
  }
}

export const normalizeSocksHost = (input: string): string => {
  let value = input.trim()
  value = value.replace(/^[a-z][a-z0-9+.-]*:\/\//i, '')
  value = value.split('/')[0].split('?')[0].split('#')[0]
  if (value.startsWith('[')) {
    const end = value.indexOf(']')
    if (end > 0) value = value.slice(1, end)
  } else if ((value.match(/:/g) ?? []).length === 1) {
    value = value.slice(0, value.indexOf(':'))
  }
  return value.replace(/^\[|\]$/g, '').trim()
}

export const isValidSocksHost = (host: string): boolean => {
  if (!host || /\s/.test(host)) return false
  if (host.includes(':')) return /^[0-9a-fA-F:.]+$/.test(host) && (host.match(/:/g) ?? []).length >= 2
  if (host === 'localhost') return true
  return /^(?=.{1,253}$)([a-zA-Z0-9_](?:[a-zA-Z0-9_-]{0,61}[a-zA-Z0-9_])?\.)*[a-zA-Z0-9_](?:[a-zA-Z0-9_-]{0,61}[a-zA-Z0-9_])?$/.test(host)
}

export const formatSocksCell = (host: string, entry: SocksEntry): string => {
  const formatted = host.includes(':') ? `[${host}]` : host
  return `${formatted}:${entry.port}:${entry.username}:${entry.password}`
}

export const outboundIpText = (entry: OutboundAddressEntry | null | undefined, labels: {
  direct: string
  multi: string
  split: string
  unbound: string
}): string => {
  switch (entry?.status) {
    case 'ok':
      return entry.address ?? ''
    case 'direct':
      return labels.direct
    case 'multi':
      return labels.multi
    case 'split':
      return labels.split
    case 'unbound':
      return labels.unbound
    default:
      return '—'
  }
}

const WINDOWS_RESERVED = /^(con|prn|aux|nul|com[1-9]|lpt[1-9])$/i

const INVALID_FILE_CHARS = '/\\:*?"<>|'

const cleanFileName = (name: string): string => Array.from(name)
  .map(character => {
    const code = character.codePointAt(0) ?? 0
    return code < 0x20 || INVALID_FILE_CHARS.includes(character) ? '_' : character
  })
  .join('')

export const sanitizeFileName = (name: string): string => {
  const cleaned = cleanFileName(name)
    .replace(/[. ]+$/g, '')
    .trim()
    .slice(0, 120)
  if (!cleaned) return 'client'
  return WINDOWS_RESERVED.test(cleaned) ? `_${cleaned}` : cleaned
}

// assignPngNames gives every exported row a stable, unique PNG name. A duplicate
// client name gets the protocol, then the inbound label, then a sequence number;
// comparison is case-insensitive because the archive may be unpacked on a
// case-insensitive file system.
export const assignPngNames = (rows: Array<Pick<ExportRow, 'clientName' | 'protocol' | 'inboundTag'>>): string[] => {
  const used = new Set<string>()
  return rows.map((row, index) => {
    const base = sanitizeFileName(row.clientName)
    const candidates = [
      base,
      `${base}-${sanitizeFileName(row.protocol)}`,
      `${base}-${sanitizeFileName(row.protocol)}-${sanitizeFileName(row.inboundTag)}`,
      `${base}-${index + 1}`,
    ]
    let name = candidates.find(candidate => !used.has(candidate.toLowerCase())) ?? `${base}-${index + 1}`
    let suffix = 2
    while (used.has(name.toLowerCase())) {
      name = `${base}-${index + 1}-${suffix}`
      suffix += 1
    }
    used.add(name.toLowerCase())
    return `${name}.png`
  })
}

const isWideCodePoint = (code: number): boolean =>
  (code >= 0x1100 && code <= 0x115f) ||
  code === 0x2329 || code === 0x232a ||
  (code >= 0x2e80 && code <= 0xa4cf && code !== 0x303f) ||
  (code >= 0xac00 && code <= 0xd7a3) ||
  (code >= 0xf900 && code <= 0xfaff) ||
  (code >= 0xfe10 && code <= 0xfe19) ||
  (code >= 0xfe30 && code <= 0xfe6f) ||
  (code >= 0xff00 && code <= 0xff60) ||
  (code >= 0xffe0 && code <= 0xffe6) ||
  (code >= 0x20000 && code <= 0x3fffd)

export const displayWidth = (value: string): number => {
  let width = 0
  for (const character of value) width += isWideCodePoint(character.codePointAt(0) ?? 0) ? 2 : 1
  return width
}

export const fittedWidth = (values: string[], min: number, max: number): number => {
  const longest = values.reduce((widest, value) => Math.max(widest, displayWidth(value)), 0)
  return Math.max(min, Math.min(max, longest + 2))
}

export interface SheetHeaders {
  name: string
  ip: string
  socks: string
  credential: string
  nodeLink: string
  linkWithProtocol: (protocol: string) => string
}

export const buildExportXlsx = (rows: ExportSheetRow[], headers: SheetHeaders, protocol: string | null): Uint8Array => {
  const linkHeader = protocol ? headers.linkWithProtocol(protocol.toUpperCase()) : headers.nodeLink
  const columns: XlsxColumn[] = [
    { header: headers.name, width: fittedWidth([headers.name, ...rows.map(row => row.clientName)], 12, 30) },
    { header: headers.ip, width: fittedWidth([headers.ip, ...rows.map(row => row.ip)], 8, 24) },
    { header: headers.socks, width: fittedWidth([headers.socks, ...rows.map(row => row.socks)], 24, 60) },
    { header: headers.credential, width: fittedWidth([headers.credential, ...rows.map(row => row.credential)], 18, 40) },
    { header: linkHeader, width: 110 },
  ]
  const data = rows.map(row => [row.clientName, row.ip, row.socks, row.credential, row.link])
  return buildXlsx(columns, data)
}
