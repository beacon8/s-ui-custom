import api from '@/plugins/api'

export interface RecordedRequest {
  method: string
  url: string
  params: Record<string, unknown>
  headers: Record<string, string>
  data: unknown
  rawData: unknown
}

export interface TransportReply {
  status?: number
  data: unknown
  // Simulates a lost response: rejects with an axios-shaped error carrying no
  // response, so HttpUtils maps it to status undefined (unknown outcome).
  networkError?: boolean
  message?: string
}

export type TransportHandler = (request: RecordedRequest) => TransportReply | Promise<TransportReply>

export interface TestTransport {
  requests: RecordedRequest[]
  setHandler: (handler: TransportHandler) => void
  restore: () => void
  reset: () => void
  find: (method: string, url: string) => RecordedRequest[]
}

function headerMap(headers: unknown): Record<string, string> {
  const out: Record<string, string> = {}
  if (!headers) return out
  const source = headers as { toJSON?: () => Record<string, unknown> } & Record<string, unknown>
  const raw = typeof source.toJSON === 'function' ? source.toJSON() : source
  for (const key of Object.keys(raw)) {
    const value = raw[key]
    if (value === undefined || value === null) continue
    out[key.toLowerCase()] = String(value)
  }
  return out
}

function parseBody(data: unknown): unknown {
  if (typeof data !== 'string') return data ?? null
  try {
    return JSON.parse(data)
  } catch {
    return data
  }
}

// Intercepts at the axios adapter layer so tests exercise the real api/httputil
// pipeline (headers, JSON serialization, duplicate-GET handling, envelope
// unwrapping and error mapping) without any network or production mock.
export function installTransport(initial: TransportHandler): TestTransport {
  const originalAdapter = api.defaults.adapter
  const requests: RecordedRequest[] = []
  let handler: TransportHandler = initial

  api.defaults.adapter = async (config) => {
    const headers = headerMap(config.headers)
    const request: RecordedRequest = {
      method: String(config.method ?? 'get').toUpperCase(),
      url: String(config.url ?? ''),
      params: { ...(config.params ?? {}) },
      headers,
      data: parseBody(config.data),
      rawData: config.data,
    }
    requests.push(request)
    const reply = await handler(request)
    if (reply.networkError) {
      const error = new Error(reply.message ?? 'Network Error') as Error & {
        isAxiosError: boolean
        config: unknown
      }
      error.isAxiosError = true
      error.config = config
      throw error
    }
    const status = reply.status ?? 200
    const response = {
      data: reply.data,
      status,
      statusText: status === 200 ? 'OK' : 'Error',
      headers: { 'content-type': 'application/json' },
      config,
    }
    if (status < 200 || status >= 300) {
      const error = new Error(`Request failed with status code ${status}`) as Error & {
        isAxiosError: boolean
        config: unknown
        response: unknown
      }
      error.isAxiosError = true
      error.config = config
      error.response = response
      throw error
    }
    return response
  }

  return {
    requests,
    setHandler(next) { handler = next },
    restore() {
      api.defaults.adapter = originalAdapter
    },
    reset() { requests.length = 0 },
    find(method, url) {
      return requests.filter(r => r.method === method.toUpperCase() && r.url === url)
    },
  }
}

export function ok<T>(obj: T, msg = ''): TransportReply {
  return { status: 200, data: { success: true, msg, obj } }
}

export function fail<T = unknown>(msg: string, obj: T = null as T, status = 200): TransportReply {
  return { status, data: { success: false, msg, obj } }
}
