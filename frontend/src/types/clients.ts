import RandomUtil from "@/plugins/randomUtil"

export interface Link {
  type: "local" | "external" | "sub"
  remark?: string
  uri: string
}

export interface Client {
  id?: number
	enable: boolean
	name: string
	config?: Config
	inbounds: number[]
  links?: Link[]
	volume: number
	expiry: number
  up: number
  down: number
  desc: string
  group: string
  remark?: string
  delayStart?: boolean
  autoReset?: boolean
  resetDays?: number
  nextReset?: number
  totalUp?: number
  totalDown?: number
  createdAt?: number
  onlineAt?: number
  maxConns?: number
  // Distinct client IPs the user may use at once (0 = unlimited)
  ipLimit?: number
  upMbps?: number
  downMbps?: number
  // Common credential for the eight shared protocols. Empty means a legacy
  // client that still keeps its per-protocol credentials.
  uuid?: string
  // Dynamic download policy. All four parameters are stored even while the
  // feature is off, so turning it back on does not need the numbers retyped.
  dynamicDownEnabled?: boolean
  dynamicDownThresholdMbps?: number
  dynamicDownTriggerSeconds?: number
  dynamicDownLimitMbps?: number
  dynamicDownLimitSeconds?: number
  // Read-only runtime view: the temporary cap currently in force.
  dynamicDownActive?: boolean
  dynamicDownRemaining?: number
  effectiveDownMbps?: number
  // Exclusive egress binding from GET clients/:id. Missing/null means no
  // managed binding; never write 0/null as an implicit unbind.
  outboundId?: number | null
  // List-only projections from GET clients/page. They are never written back.
  outboundAddress?: OutboundAddressLike | null
  runtime?: ClientRuntime | null
}

// Kept loose so this type file does not import the outbound utility tree.
export interface OutboundAddressLike {
  status: string
  outbound?: string
  address?: string
  port?: number
  type?: string
  reason?: string
  ruleIndex?: number
  final?: boolean
  rule?: unknown
  candidates?: unknown[]
}

// Runtime sample attached to a page row. Nullable: when sessions/09 has not
// supplied a trustworthy identity snapshot the server returns null and the UI
// must show "unavailable", never offline or zero.
export interface ClientRuntime {
  online: boolean
  connections: number
  ips: number
  upBps: number | null
  downBps: number | null
}

export interface ClientBootstrap {
  revision: string
  maintenance: boolean
  lastLog?: string
  subURI: string
  enableTraffic: boolean
  os: string
}

export interface ClientCounts {
  expired: number
  expiring: number
  quota: number
}

export interface ClientPageRow extends Client {
  id: number
  runtime: ClientRuntime | null
}

export interface ClientPageResponse {
  items: ClientPageRow[]
  total: number
  nextCursor: string
  sampledAt: number
  counts: ClientCounts
  // Opaque URL-safe snapshot credential returned by runtime queries
  // (state=online or runtime sort). Absent for static queries/old services.
  runtimeSnapshot?: string
}

export interface ClientRuntimeItem {
  id: number
  runtime: ClientRuntime | null
  up: number
  down: number
  totalUp: number
  totalDown: number
  onlineAt: number
}

export interface ClientRuntimeResponse {
  sampledAt: number
  items: ClientRuntimeItem[]
}

export interface ClientIPItem {
  // Real source prefix as returned by the tracker (never truncated).
  ip: string
  sessions: number
  // Unix seconds.
  since: number
}

export interface ClientIPPage {
  clientId: number
  // Distinct source prefixes for this client (not just this page).
  count: number
  // Client IP limit, 0 = unlimited; not the page size.
  limit: number
  ips: ClientIPItem[]
  nextCursor: string
  // Unix milliseconds.
  sampledAt: number
}

export interface ClientIPsQuery {
  limit?: number
  cursor?: string
}

export type ClientIPsErrorCode = 'UNAUTHORIZED' | 'UNAVAILABLE'

export interface ClientIPsOutcome {
  ok: boolean
  page?: ClientIPPage
  code?: ClientIPsErrorCode
}

export interface ClientSessionInfo {
  // Decimal string; never parse into a JS number (IDs may exceed 2^53).
  id: string
  clientId?: number
  // Opaque URL-safe single-close token bound to this tracker/client/session.
  // Optional for reading pages from older services that do not send it.
  sessionRef?: string
  inbound?: string
  user?: string
  outbound?: string
  network?: string
  source?: string
  client?: string
  destination: string
  domain?: string
  // Optional display field; raw rule/config is never returned.
  rule?: string
  createdAt: number
  up: number
  down: number
}

export interface ClientSessionsPage {
  clientId: number
  items: ClientSessionInfo[]
  total: number
  nextCursor: string
  sampledAt: number
}

export interface ClientSessionsQuery {
  limit?: number
  cursor?: string
}

export interface ClientSessionCloseResult {
  clientId: number
  id: string
  closed: true
}

export type ClientSessionCloseCode = 'SESSION_STALE' | 'UNAVAILABLE' | 'AUTH'

export interface ClientSessionCloseOutcome {
  ok: boolean
  result?: ClientSessionCloseResult
  code?: ClientSessionCloseCode
}

export interface ClientOption {
  value: number | string
  label: string
}

export interface ClientOptionsResponse {
  items: ClientOption[]
  nextCursor: string
}

export interface ClientSelection {
  selectionId: string
  count: number
  expiresAt: number
}

export interface ClientApply {
  state: 'notRequired' | 'pending' | 'applied' | 'failed'
  version?: string
  error?: string
}

export interface ClientWriteResult {
  id: number
  changes: Record<string, unknown>
  apply: ClientApply
}

export interface ClientBatchResult {
  matched: number
  changed: number
  apply: ClientApply
  selection?: ClientSelection
}

export interface ClientExportItem {
  id: number
  name: string
  links: Link[]
  outboundAddress?: OutboundAddressLike | null
}

export interface ClientExportResponse {
  items: ClientExportItem[]
  total: number
  nextCursor: string
}

export type ClientFilterState = 'all' | 'disable' | 'expired' | 'expiring7' | 'online'
export type ClientFilterUsage = 'all' | 'expired' | 'expiring' | 'quota'
export type ClientFilterMatch = 'contains' | 'prefix' | 'exact'
export type ClientSortKey = 'id' | 'enable' | 'name' | 'group' | 'inbounds' | 'address' | 'online' | 'connections' | 'ips' | 'volume' | 'speed' | 'onlineAt' | 'desc' | 'expiry'
export type ClientSortOrder = 'asc' | 'desc'

export interface ClientFilter {
  q?: string
  match?: ClientFilterMatch
  text?: string
  // Absent/null = all groups; '' = ungrouped; '-' = literal group "-".
  group?: string | null
  // Selection-only multi-group filter (exact string values, OR, exclusive with group).
  groups?: string[]
  state?: ClientFilterState
  usage?: ClientFilterUsage
}

export interface ClientTarget {
  ids?: number[]
  selectionId?: string
  excludeIds?: number[]
}

export interface ClientBatchRequest {
  target?: ClientTarget
  action: 'patch' | 'renew' | 'resetUsage' | 'delete' | 'create' | 'rebindOutbounds'
  params: Record<string, unknown>
}

const defaultClient: Client = {
  enable: true,
  name: "",
  config: {},
  inbounds: [],
  links: [],
  volume: 0,
  expiry: 0,
  up: 0,
  down: 0,
  desc: "",
  group: "",
  remark: "",
  delayStart: false,
  autoReset: false,
  resetDays: 0,
  nextReset: 0,
  totalUp: 0,
  totalDown: 0,
  createdAt: 0,
  onlineAt: 0,
  maxConns: 0,
  ipLimit: 0,
  upMbps: 0,
  downMbps: 0,
  uuid: "",
  dynamicDownEnabled: false,
  dynamicDownThresholdMbps: 0,
  dynamicDownTriggerSeconds: 0,
  dynamicDownLimitMbps: 0,
  dynamicDownLimitSeconds: 0,
  dynamicDownActive: false,
  dynamicDownRemaining: 0,
  effectiveDownMbps: 0,
}

// Per-protocol client credentials, keyed by protocol. Which fields a protocol
// carries beyond the name varies, so the rest stays unknown until read.
type Config = {
  [key: string]: {
    name?: string
    username?: string
    [key: string]: unknown
  }
}

export const UNIFIED_CREDENTIAL_PROTOCOLS = [
  "shadowsocks",
  "shadowsocks16",
  "shadowtls",
  "vmess",
  "vless",
  "anytls",
  "trojan",
  "hysteria",
] as const

export const UUID_PATTERN = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/

export function isCanonicalUuid(value: string): boolean {
  return UUID_PATTERN.test(value.trim().toLowerCase())
}

// applyUnifiedUuid writes the one shared credential into the eight protocol
// configs. Names, VLESS Flow, Tuic and Hysteria2 are intentionally untouched.
export function applyUnifiedUuid(configs: Config, uuid: string): Config {
  for (const protocol of UNIFIED_CREDENTIAL_PROTOCOLS) {
    const fields = configs[protocol] ?? (configs[protocol] = {})
    if (protocol === "vmess" || protocol === "vless") {
      fields.uuid = uuid
    } else if (protocol === "hysteria") {
      fields.auth_str = uuid
    } else {
      fields.password = uuid
    }
  }
  return configs
}

export function updateConfigs(configs: Config, newUserName: string): Config {
  for (const key in configs) {
    if (Object.hasOwn(configs, key)) {
      const config = configs[key]
      if (Object.hasOwn(config, "name")) {
        config.name = newUserName
      } else if (Object.hasOwn(config, "username")) {
        config.username = newUserName
      }
    }
  }
  return configs
}

export function shuffleConfigs(configs: Config, key?: string): string | undefined {
  // "Reset all" unifies the eight UUID protocols on one fresh value while
  // still rotating every unrelated protocol. A per-protocol reset stays local.
  if (!key) {
    const uuid = RandomUtil.randomUUID()
    applyUnifiedUuid(configs, uuid)
    for (const k of Object.keys(configs)) {
      if ((UNIFIED_CREDENTIAL_PROTOCOLS as readonly string[]).includes(k)) continue
      switch (k) {
        case "mixed":
        case "socks":
        case "http":
        case "naive":
        case "hysteria2":
          configs[k].password = RandomUtil.randomSeq(10)
          break
        case "snell":
          configs[k].userkey = RandomUtil.randomSeq(32)
          break
        case "tuic":
          configs[k].password = RandomUtil.randomSeq(10)
          configs[k].uuid = RandomUtil.randomUUID()
          break
      }
    }
    return uuid
  }

  switch (key) {
    case "mixed":
    case "socks":
    case "http":
    case "naive":
    case "hysteria2":
      configs[key].password = RandomUtil.randomSeq(10)
      break
    case "shadowtls":
    case "trojan":
    case "anytls":
    case "shadowsocks":
    case "shadowsocks16":
      configs[key].password = RandomUtil.randomUUID()
      break
    case "hysteria":
      configs[key].auth_str = RandomUtil.randomUUID()
      break
    case "snell":
      configs[key].userkey = RandomUtil.randomSeq(32)
      break
    case "tuic":
      configs[key].password = RandomUtil.randomSeq(10)
      configs[key].uuid = RandomUtil.randomUUID()
      break
    case "vmess":
    case "vless":
      configs[key].uuid = RandomUtil.randomUUID()
      break
  }
}

export function randomConfigs(user: string): Config {
  const mixedPassword = RandomUtil.randomSeq(10)
  const uuid = RandomUtil.randomUUID()
  const tuicUuid = RandomUtil.randomUUID()
  const configs: Config = {
    mixed: {
      username: user,
      password: mixedPassword,
    },
    socks: {
      username: user,
      password: mixedPassword,
    },
    http: {
      username: user,
      password: mixedPassword,
    },
    shadowsocks: {
      name: user,
      password: uuid,
    },
    shadowsocks16: {
      name: user,
      password: uuid,
    },
    shadowtls: {
      name: user,
      password: uuid,
    },
    vmess: {
      name: user,
      uuid: uuid,
      alterId: 0,
    },
    vless: {
      name: user,
      uuid: uuid,
      flow: "xtls-rprx-vision",
    },
    anytls: {
      name: user,
      password: uuid,
    },
    trojan: {
      name: user,
      password: uuid,
    },
    naive: {
      username: user,
      password: mixedPassword,
    },
    hysteria: {
      name: user,
      auth_str: uuid,
    },
    snell: {
      name: user,
      userkey: RandomUtil.randomSeq(32),
    },
    tuic: {
      name: user,
      uuid: tuicUuid,
      password: mixedPassword,
    },
    hysteria2: {
      name: user,
      password: mixedPassword,
    },
  }
  return applyUnifiedUuid(configs, uuid)
}

export function createClient<T extends Client>(json?: Partial<T>): Client {
  // structuredClone, and a local name rather than writing one onto the shared
  // default: both would otherwise leak into every client created afterwards.
  const defaultObject: Client = { ...structuredClone(defaultClient), name: RandomUtil.randomSeq(8), ...(json || {}) }

  // Add missing config
  defaultObject.config = { ...randomConfigs(defaultObject.name), ...defaultObject.config }

  // Existing clients must keep their legacy credentials until the operator
  // explicitly unifies them. A new client gets one UUID for the shared group.
  const existing = json?.id !== undefined && Number(json.id) > 0
  if (!existing && !defaultObject.uuid) {
    const candidate = String(defaultObject.config.vmess?.uuid ?? "")
    const uuid = isCanonicalUuid(candidate) ? candidate.toLowerCase() : RandomUtil.randomUUID()
    defaultObject.uuid = uuid
    applyUnifiedUuid(defaultObject.config, uuid)
  }
  return defaultObject
}
