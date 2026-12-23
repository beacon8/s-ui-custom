export type NodeRole = 'primary' | 'secondary' | 'external'
export type NodeConnectMode = 'agent' | 'pull'
export type NodeCapability = 'panel' | 'monitor' | 'relay'

export interface NodeMetricsSnapshot {
  timestamp: number
  hostname: string
  os: string
  arch: string
  appVersion: string
  coreVersion: string
  coreRunning: boolean
  coreUptime: number
  bootTime: number
  uptimeSeconds: number
  cpuPercent: number
  cpuCores: number
  cpuModel: string
  memUsed: number
  memTotal: number
  diskUsed: number
  diskTotal: number
  netUpBps: number
  netDownBps: number
  netSentTotal: number
  netRecvTotal: number
  egressIpv4: string
  egressIpv6: string
  egressUpdatedAt: number
  localIpv4: string[]
  localIpv6: string[]
  clientsTotal: number
  clientsOnline: number
  inboundsTotal: number
  outboundsTotal: number
  sessionsActive: number
}

export interface NodeMetricPoint {
  ts: number
  cpu: number
  mem: number
  upBps: number
  downBps: number
}

export interface ManagedNodeView {
  id: number
  role?: NodeRole
  nodeKey: string
  name: string
  groupName: string
  region: string
  connectMode: NodeConnectMode
  capability: NodeCapability
  apiUrl: string
  skipTlsVerify: boolean
  displayEgressIp: string
  remark: string
  sortOrder: number
  enabled: boolean
  createdAt: number
  updatedAt: number
  lastSeenAt: number
  online: boolean
  connectedAt: number
  snapshot?: NodeMetricsSnapshot
  hasSecret: boolean
  hasApiToken: boolean
}

export interface NodeListResponse {
  nodes: ManagedNodeView[]
  local: NodeMetricsSnapshot | null
  localRole?: NodeRole
}

export interface InstallCommands {
  monitor: string
  relay: string
  panelEnv: string
  panelSystemd?: string
  monitorSystemd?: string
  uninstallAgent?: string
}

export interface HubLinkStatus {
  source: 'env' | 'file' | 'db' | 'none'
  envControlled: boolean
  overriddenByEnv?: boolean
  enabled: boolean
  hubUrl: string
  nodeKey: string
  hasSecret: boolean
  insecure: boolean
  connected: boolean
  connectedAt: number
  lastError: string
}

export interface NodeSecretResult {
  node: ManagedNodeView
  secret?: string
  installCommands?: InstallCommands
}

export interface NodeCreatePayload {
  name: string
  groupName?: string
  region?: string
  connectMode: NodeConnectMode
  capability: NodeCapability
  apiUrl?: string
  apiToken?: string
  skipTlsVerify?: boolean
  displayEgressIp?: string
  remark?: string
  sortOrder?: number
  enabled?: boolean
}

export interface NodeUpdatePayload {
  name?: string
  groupName?: string
  region?: string
  capability?: NodeCapability
  apiUrl?: string
  apiToken?: string
  skipTlsVerify?: boolean
  displayEgressIp?: string
  remark?: string
  sortOrder?: number
  enabled?: boolean
}

export const ACTIVE_NODE_STORAGE_KEY = 'sui_active_node_id'

export function isReservedHubApiPath(rawUrl?: string): boolean {
  if (!rawUrl) return true
  const pathOnly = rawUrl.split('?')[0].replace(/^\.?\//, '')
  if (!pathOnly.startsWith('api/')) return true
  const rel = pathOnly.slice(3) // keep leading slash e.g. /nodes
  if (
    rel === '/login'
    || rel === '/logout'
    || rel === '/nodes'
    || rel.startsWith('/nodes/')
    || rel === '/fleetBackups'
    || rel.startsWith('/fleetBackups/')
    || rel === '/users'
    || rel === '/addToken'
    || rel === '/deleteToken'
    || rel === '/changePass'
  ) {
    return true
  }
  return false
}
