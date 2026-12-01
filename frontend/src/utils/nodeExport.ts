export interface NodeAddress {
  server: string
  serverPort: number
}

export const isValidNodePort = (port: number): boolean =>
  Number.isInteger(port) && port >= 1 && port <= 65535

export const formatNodeHost = (server: string): string => {
  const host = server.trim()
  if (host.startsWith('[') && host.endsWith(']')) return host
  return host.includes(':') ? `[${host}]` : host
}

export const formatNodeAddress = (server: string, port: number): string =>
  `${formatNodeHost(server)}:${port}`

const decodeBase64Text = (value: string): string => {
  const normalized = value.replace(/-/g, '+').replace(/_/g, '/')
  const padding = normalized.length % 4 === 0 ? '' : '='.repeat(4 - (normalized.length % 4))
  const binary = atob(normalized + padding)
  const bytes = Uint8Array.from(binary, c => c.charCodeAt(0))
  return new TextDecoder().decode(bytes)
}

const encodeBase64Text = (value: string): string => {
  const bytes = new TextEncoder().encode(value)
  let binary = ''
  bytes.forEach((byte) => { binary += String.fromCharCode(byte) })
  return btoa(binary)
}

const isVmess = (uri: string): boolean => uri.toLowerCase().startsWith('vmess://')

const parseVmess = (uri: string): Record<string, unknown> | null => {
  try {
    const data = JSON.parse(decodeBase64Text(uri.slice('vmess://'.length)))
    return data && typeof data === 'object' ? data as Record<string, unknown> : null
  } catch {
    return null
  }
}

export const parseNodeAddress = (uri: string): NodeAddress | null => {
  if (isVmess(uri)) {
    const data = parseVmess(uri)
    if (!data) return null
    const server = String(data.add ?? '').trim()
    const serverPort = Number(data.port)
    return server && isValidNodePort(serverPort) ? { server, serverPort } : null
  }
  try {
    const url = new URL(uri)
    const server = url.hostname.replace(/^\[|\]$/g, '')
    const serverPort = Number(url.port || (url.protocol === 'https:' ? 443 : 0))
    return server && isValidNodePort(serverPort) ? { server, serverPort } : null
  } catch {
    return null
  }
}

export const rewriteNodeAddress = (uri: string, server: string, serverPort: number): string => {
  if (isVmess(uri)) {
    const data = parseVmess(uri)
    if (!data) return uri
    data.add = server.trim()
    data.port = String(serverPort)
    return `vmess://${encodeBase64Text(JSON.stringify(data))}`
  }
  try {
    const url = new URL(uri)
    // URL.hostname silently ignores a bare IPv6 literal; brackets are required.
    url.hostname = formatNodeHost(server)
    url.port = String(serverPort)
    return url.toString()
  } catch {
    return uri
  }
}
