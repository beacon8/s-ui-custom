import api from './api'
import { i18n } from '@/locales'
import router from '@/router'
import { push } from 'notivue'
import { clearAuthenticated } from './auth'
import Data from '@/store/modules/data'
import useNodesStore from '@/store/modules/nodes'
import axios from 'axios'
import type { AxiosRequestConfig } from 'axios'

// The envelope every endpoint answers with. What rides in `obj` depends on the
// endpoint, so it is unknown until a caller names it: HttpUtils.get<Foo>(url).
export interface Msg<T = unknown> {
  success: boolean
  msg: string
  obj: T
  // HTTP status when the request was answered with a rejection body. Old
  // callers ignore it; newer client-resource callers use it to tell auth and
  // business conflicts apart.
  status?: number
}

// What a rejected request carries. A request can fail before it ever reaches
// the server, so nothing below the error itself is guaranteed to be there.
interface RequestError {
  response?: {
    status?: number
    headers?: Record<string, string | undefined>
    data?: {
      success?: boolean
      msg?: string
      obj?: unknown
    }
  }
}

// An answer that carries no object, for the cases that never produced one.
function _objectlessMsg<T>(success: boolean, msg: string, status?: number): Msg<T> {
  const msgObject: Msg<T> = { success: success, msg: msg, obj: null as unknown as T }
  if (status !== undefined) msgObject.status = status
  return msgObject
}

// sessionExpired reports whether a failed request means the session is gone.
// The status code is the authority; the string match is kept so a frontend
// newer than its backend still recognises the old 200-with-a-message answer.
function _sessionExpired(status: number | undefined, msg: string | undefined): boolean {
  return status === 401 || status === 403 || msg === "Invalid login"
}

function _handleMsg(msg: unknown): void {
  if (!isMsg(msg)) {
    return
  }
  if(msg.msg){
    if (!msg.success && _sessionExpired(undefined, msg.msg)) {
      push.error({
        title: i18n.global.t('invalidLogin'),
      })
      logout()
      return
    }
    if (msg.success) {
      push.success({
        message: i18n.global.t('success') + ": " + i18n.global.t('actions.' + msg.msg),
      })
    } else {
      push.error({
        title: i18n.global.t('failed'),
        message: msg.msg
      })
    }
  }
}

export const logout = async () => {
  try {
    await HttpUtils.get('api/logout')
  } catch {
    // The session is unusable either way; there is nothing to recover.
  } finally {
    // Always, whatever the server said. Leaving the flag set would bounce the
    // user straight back into a panel that cannot load anything, and leaving
    // the store populated would show the next account the previous one's data
    // for a moment.
    clearAuthenticated()
    Data().$reset()
    router.push('/login')
  }
}

function _respToMsg<T>(resp: { data: unknown, status?: number }): Msg<T> {
  const data = resp.data
  if (data == null) {
    return _objectlessMsg<T>(true, "")
  } else if (isMsg(data)) {
    if (Object.hasOwn(data, 'success')) {
        const msg: Msg<T> = { success: data.success, msg: data.msg, obj: (data.obj || null) as T }
        if (resp.status !== undefined) msg.status = resp.status
        return msg
    } else {
        return data as Msg<T>
    }
  } else {
    return _objectlessMsg<T>(false, `unknown data: ${String(data)}`)
  }
}

function isMsg(obj: unknown): obj is Msg {
  return obj !== null && typeof obj === 'object'
    && Object.hasOwn(obj as object,'success')
    && Object.hasOwn(obj as object,'msg')
    && Object.hasOwn(obj as object, 'obj')
}

// Business failures (conflicts, unsupported dependencies, expired selections)
// still answer with the {success,msg,obj} envelope, often on a non-2xx status.
// Keep that envelope instead of collapsing it to "AxiosError", so the caller
// can show obj.code and bounded failure details. Old callers only ever saw a
// false result and still do.
const PROXY_ERROR_CODES = new Set([
  'NODE_OFFLINE',
  'UPSTREAM_AUTH_FAILED',
  'NODE_MONITOR_ONLY',
  'NODE_DISABLED',
  'PROXY_LOOP',
  'UPSTREAM_ERROR',
])

function _extractProxyErrorCode(err: RequestError): string | null {
  const hdr = err?.response?.headers?.['x-sui-proxy-error']
  if (hdr) return hdr.toUpperCase()
  const obj = err?.response?.data?.obj
  if (obj && typeof obj === 'object' && 'code' in obj) {
    const code = String((obj as Record<string, unknown>).code ?? '')
    if (PROXY_ERROR_CODES.has(code)) return code
  }
  return null
}

function _errorToMsg<T>(e: unknown): Msg<T> | null {
  if (axios.isCancel(e)) {
    return _objectlessMsg<T>(false, "")
  }
  const err = e as RequestError
  const status = err?.response?.status
  const proxyCode = _extractProxyErrorCode(err)
  if (proxyCode) {
    const rawMsg = err?.response?.data?.msg || proxyCode
    try {
      const nodesStore = useNodesStore()
      if (proxyCode === 'NODE_OFFLINE' || proxyCode === 'UPSTREAM_AUTH' || proxyCode === 'UPSTREAM_AUTH_FAILED' || proxyCode === 'NODE_MONITOR_ONLY') {
        nodesStore.setProxyError(proxyCode === 'UPSTREAM_AUTH' ? 'UPSTREAM_AUTH_FAILED' : proxyCode, rawMsg)
      }
    } catch {
      // ignore if pinia is not active in unit tests
    }
    return {
      success: false,
      msg: rawMsg,
      obj: (err?.response?.data?.obj ?? { code: proxyCode }) as T,
      status,
    }
  }
  if (_sessionExpired(status, err?.response?.data?.msg)) {
    push.error({ title: i18n.global.t('invalidLogin') })
    logout()
    return _objectlessMsg<T>(false, "Invalid login", status)
  }
  const body = err?.response?.data
  if (body && typeof body === 'object' && isMsg(body)) {
    const msg: Msg<T> = { success: body.success ?? false, msg: body.msg ?? '', obj: (body.obj || null) as T }
    if (status !== undefined) msg.status = status
    return msg
  }
  if (body && typeof body === 'object' && typeof body.msg === 'string') {
    return _objectlessMsg<T>(false, body.msg, status)
  }
  return _objectlessMsg<T>(false, String(e), status)
}

// Shared request path for get/post/patch/delete. It deliberately keeps the
// old get/post options/silent arguments untouched.
async function request<T>(
  method: 'get' | 'post' | 'patch' | 'delete',
  url: string,
  data: object | null | undefined,
  options: AxiosRequestConfig | undefined,
  silent: boolean,
): Promise<Msg<T>> {
  let msg: Msg<T>
  try {
    let resp
    if (method === 'get') {
      resp = await api.get(url, { params: data ?? {}, ...(options ?? {}) })
    } else if (method === 'delete') {
      resp = await api.delete(url, options)
    } else {
      resp = await api.request({ method, url, data: data ?? undefined, ...(options ?? {}) })
    }
    msg = _respToMsg<T>(resp)
  } catch (e: unknown) {
    const failed = _errorToMsg<T>(e)
    if (!failed) {
      msg = _objectlessMsg<T>(false, "")
    } else {
      msg = failed
    }
  }
  if (!silent) _handleMsg(msg)
  return msg
}

const HttpUtils = {
  async get<T = unknown>(url: string, data: object = {}, options: object = {}): Promise<Msg<T>> {
    return request<T>('get', url, data, options as AxiosRequestConfig, false)
  },
  // `silent` keeps the per-request success toast out of bulk loops; the
  // caller shows one summary instead of N identical notifications.
  async post<T = unknown>(url: string, data: object | null, options: AxiosRequestConfig | undefined = undefined, silent = false): Promise<Msg<T>> {
    return request<T>('post', url, data, options, silent)
  },
  async patch<T = unknown>(url: string, data: object | null, options: AxiosRequestConfig | undefined = undefined, silent = false): Promise<Msg<T>> {
    return request<T>('patch', url, data, options, silent)
  },
  async delete<T = unknown>(url: string, options: AxiosRequestConfig | undefined = undefined, silent = false): Promise<Msg<T>> {
    return request<T>('delete', url, null, options, silent)
  },
}

export default HttpUtils
