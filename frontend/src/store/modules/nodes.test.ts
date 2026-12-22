import { beforeEach, describe, expect, it, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { ACTIVE_NODE_STORAGE_KEY, isReservedHubApiPath } from '@/types/nodes'
import useNodesStore from '@/store/modules/nodes'
import Data from '@/store/modules/data'
import api from '@/plugins/api'
import HttpUtils from '@/plugins/httputil'

vi.mock('@/router', () => ({
  default: { push: vi.fn(), currentRoute: { value: { path: '/' } } },
}))

vi.mock('notivue', () => ({
  push: { error: vi.fn(), success: vi.fn(), warning: vi.fn() },
}))

describe('multi-node fleet store and proxy guards', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
    sessionStorage.clear()
    vi.restoreAllMocks()
  })

  it('keeps reserved hub endpoints local and allows business routes to be proxied', () => {
    expect(isReservedHubApiPath('api/login')).toBe(true)
    expect(isReservedHubApiPath('api/logout')).toBe(true)
    expect(isReservedHubApiPath('api/nodes')).toBe(true)
    expect(isReservedHubApiPath('api/nodes/1/history')).toBe(true)
    expect(isReservedHubApiPath('api/users')).toBe(true)
    expect(isReservedHubApiPath('api/addToken')).toBe(true)
    expect(isReservedHubApiPath('api/deleteToken')).toBe(true)
    expect(isReservedHubApiPath('api/changePass')).toBe(true)

    expect(isReservedHubApiPath('api/status')).toBe(false)
    expect(isReservedHubApiPath('api/clients/page')).toBe(false)
    expect(isReservedHubApiPath('api/outbounds/page')).toBe(false)
    expect(isReservedHubApiPath('api/save')).toBe(false)
    expect(isReservedHubApiPath('api/onlineSummary')).toBe(false)
  })

  it('persists active node selection and resets Data store on switch', () => {
    const nodes = useNodesStore()
    const data = Data()
    data.subURI = 'https://local.example/sub'
    data.maintenance = true

    nodes.selectNode('42')
    expect(nodes.activeNodeId).toBe('42')
    expect(nodes.isRemote).toBe(true)
    expect(sessionStorage.getItem(ACTIVE_NODE_STORAGE_KEY)).toBe('42')
    expect(data.subURI).toBe('')
    expect(data.maintenance).toBe(false)

    nodes.selectNode('local')
    expect(nodes.activeNodeId).toBe('local')
    expect(nodes.isRemote).toBe(false)
    expect(sessionStorage.getItem(ACTIVE_NODE_STORAGE_KEY)).toBeNull()
  })

  it('does not log out hub admin on upstream auth or offline proxy errors', async () => {
    const router = (await import('@/router')).default
    const nodes = useNodesStore()
    nodes.selectNode('7')

    vi.spyOn(api, 'get').mockRejectedValueOnce({
      response: {
        status: 502,
        headers: { 'x-sui-proxy-error': 'upstream_auth' },
        data: {
          success: false,
          msg: 'upstream node authentication failed',
          obj: { code: 'UPSTREAM_AUTH_FAILED', upstreamStatus: 401 },
        },
      },
    })

    const res1 = await HttpUtils.get('api/clients/page')
    expect(res1.success).toBe(false)
    expect(res1.status).toBe(502)
    expect(nodes.proxyError?.code).toBe('UPSTREAM_AUTH_FAILED')
    expect(router.push).not.toHaveBeenCalledWith('/login')

    vi.spyOn(api, 'get').mockRejectedValueOnce({
      response: {
        status: 503,
        headers: { 'x-sui-proxy-error': 'node_offline' },
        data: {
          success: false,
          msg: 'node offline',
          obj: { code: 'NODE_OFFLINE' },
        },
      },
    })

    const res2 = await HttpUtils.get('api/status')
    expect(res2.success).toBe(false)
    expect(res2.status).toBe(503)
    expect(nodes.proxyError?.code).toBe('NODE_OFFLINE')
    expect(router.push).not.toHaveBeenCalledWith('/login')
  })
})
