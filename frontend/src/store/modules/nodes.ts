import { defineStore } from 'pinia'
import HttpUtils from '@/plugins/httputil'
import Data from '@/store/modules/data'
import {
  ACTIVE_NODE_STORAGE_KEY,
  type ManagedNodeView,
  type NodeCreatePayload,
  type NodeListResponse,
  type NodeMetricPoint,
  type NodeMetricsSnapshot,
  type NodeSecretResult,
  type NodeUpdatePayload,
} from '@/types/nodes'

function readSavedActiveNode(): string {
  try {
    if (typeof sessionStorage === 'undefined') return 'local'
    const raw = sessionStorage.getItem(ACTIVE_NODE_STORAGE_KEY)
    return raw && raw.trim() !== '' ? raw.trim() : 'local'
  } catch {
    return 'local'
  }
}

function saveActiveNode(id: string): void {
  try {
    if (typeof sessionStorage === 'undefined') return
    if (!id || id === 'local') {
      sessionStorage.removeItem(ACTIVE_NODE_STORAGE_KEY)
    } else {
      sessionStorage.setItem(ACTIVE_NODE_STORAGE_KEY, id)
    }
  } catch {
    // ignore storage errors
  }
}

export const useNodesStore = defineStore('Nodes', {
  state: () => ({
    activeNodeId: readSavedActiveNode() as string,
    nodes: [] as ManagedNodeView[],
    local: null as NodeMetricsSnapshot | null,
    loading: false,
    loaded: false,
    proxyError: null as { code: string; message: string } | null,
    switchSeq: 0,
  }),
  getters: {
    isRemote(state): boolean {
      return state.activeNodeId !== 'local' && state.activeNodeId !== ''
    },
    activeNode(state): ManagedNodeView | null {
      if (state.activeNodeId === 'local') return null
      return state.nodes.find((n) => String(n.id) === state.activeNodeId) ?? null
    },
    manageableNodes(state): ManagedNodeView[] {
      return state.nodes.filter((n) => n.enabled && n.capability !== 'monitor')
    },
    groups(state): string[] {
      const set = new Set<string>()
      for (const n of state.nodes) {
        if (n.groupName) set.add(n.groupName)
      }
      return Array.from(set).sort()
    },
    activeNodeEgress(state): string {
      if (state.activeNodeId === 'local') return state.local?.egressIpv4 || state.local?.egressIpv6 || ''
      const node = state.nodes.find((n) => String(n.id) === state.activeNodeId)
      if (!node) return ''
      return node.displayEgressIp || node.snapshot?.egressIpv4 || node.snapshot?.egressIpv6 || ''
    },
  },
  actions: {
    async fetchNodes(): Promise<boolean> {
      this.loading = true
      try {
        const msg = await HttpUtils.get<NodeListResponse>('api/nodes')
        if (msg.success && msg.obj) {
          this.nodes = Array.isArray(msg.obj.nodes) ? msg.obj.nodes : []
          this.local = msg.obj.local ?? null
          this.loaded = true
          // If the saved active node no longer exists or became monitor-only, keep notice or fall back cleanly.
          if (this.activeNodeId !== 'local') {
            const target = this.nodes.find((n) => String(n.id) === this.activeNodeId)
            if (!target) {
              this.selectNode('local')
            } else if (target.online && this.proxyError?.code === 'NODE_OFFLINE') {
              this.proxyError = null
            }
          }
          return true
        }
        return false
      } finally {
        this.loading = false
      }
    },
    selectNode(nodeId: string | number): void {
      const next = nodeId === 'local' || nodeId === '' || nodeId == null ? 'local' : String(nodeId)
      if (next === this.activeNodeId && !this.proxyError) return
      this.activeNodeId = next
      saveActiveNode(next)
      this.proxyError = null
      this.switchSeq++
      // Clear cached business data so the current page cleanly reloads from the new target.
      const dataStore = Data()
      dataStore.invalidatePendingLoads()
      dataStore.$reset()
    },
    setProxyError(code: string, message: string): void {
      this.proxyError = { code, message }
    },
    clearProxyError(): void {
      this.proxyError = null
    },
    async createNode(payload: NodeCreatePayload) {
      const msg = await HttpUtils.post<NodeSecretResult>('api/nodes', payload, {
        headers: { 'Content-Type': 'application/json' },
      }, true)
      if (msg.success) {
        await this.fetchNodes()
      }
      return msg
    },
    async updateNode(id: number, payload: NodeUpdatePayload) {
      const msg = await HttpUtils.patch<ManagedNodeView>(`api/nodes/${id}`, payload, {
        headers: { 'Content-Type': 'application/json' },
      }, true)
      if (msg.success) {
        await this.fetchNodes()
      }
      return msg
    },
    async deleteNode(id: number) {
      const msg = await HttpUtils.delete(`api/nodes/${id}`, undefined, true)
      if (msg.success) {
        if (this.activeNodeId === String(id)) {
          this.selectNode('local')
        }
        await this.fetchNodes()
      }
      return msg
    },
    async rotateSecret(id: number) {
      const msg = await HttpUtils.post<NodeSecretResult>(`api/nodes/${id}/rotateSecret`, {}, undefined, true)
      if (msg.success) {
        await this.fetchNodes()
      }
      return msg
    },
    async refreshEgress(id: number) {
      return await HttpUtils.post(`api/nodes/${id}/refreshEgress`, {}, undefined, true)
    },
    async testNode(id: number) {
      const msg = await HttpUtils.post<NodeMetricsSnapshot>(`api/nodes/${id}/test`, {}, undefined, true)
      if (msg.success) {
        await this.fetchNodes()
      }
      return msg
    },
    async fetchHistory(id: number): Promise<NodeMetricPoint[]> {
      const msg = await HttpUtils.get<NodeMetricPoint[]>(`api/nodes/${id}/history`)
      if (msg.success && Array.isArray(msg.obj)) {
        return msg.obj
      }
      return []
    },
  },
})

export default useNodesStore
