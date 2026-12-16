import HttpUtils from '@/plugins/httputil'
import { defineStore } from 'pinia'
import { push } from 'notivue'
import { i18n } from '@/locales'
import { Inbound } from '@/types/inbounds'
import { Client, type ClientBootstrap } from '@/types/clients'
import { Outbound } from '@/types/outbounds'
import { Srv } from '@/types/services'
import { Endpoint } from '@/types/endpoints'
import { Config } from '@/types/config'
import { tls } from '@/types/tls'

// Online tags, by kind. The backend marks each list `omitempty`, so a poll
// with nobody online answers with {} rather than three empty lists. Every
// reader guards accordingly.
export interface Onlines {
  inbound?: string[]
  outbound?: string[]
  user?: string[]
}

export interface OnlineSummaryEntry {
  count: number
  items: string[]
}

export interface OnlineSummary {
  user: OnlineSummaryEntry
  inbound: OnlineSummaryEntry
  outbound: OnlineSummaryEntry
}

export type OnlineSummaryStatus = 'idle' | 'loading' | 'ready' | 'unavailable'

function normalizeOnlineSummaryEntry(raw: unknown): OnlineSummaryEntry | null {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return null
  const entry = raw as Record<string, unknown>
  const count = entry.count
  if (typeof count !== 'number' || !Number.isSafeInteger(count) || count < 0) return null
  if (!Array.isArray(entry.items)) return null
  const items = entry.items.slice(0, 20)
  if (!items.every(item => typeof item === 'string')) return null
  if (items.length > count) return null
  return { count, items: items as string[] }
}

function normalizeOnlineSummary(raw: unknown): OnlineSummary | null {
  if (!raw || typeof raw !== 'object' || Array.isArray(raw)) return null
  const record = raw as Record<string, unknown>
  const user = normalizeOnlineSummaryEntry(record.user)
  const inbound = normalizeOnlineSummaryEntry(record.inbound)
  const outbound = normalizeOnlineSummaryEntry(record.outbound)
  if (!user || !inbound || !outbound) return null
  return { user, inbound, outbound }
}

// Everything the panel keeps in sync with api/load. Only `onlines`,
// `maintenance` and sometimes `lastLog` ride on every poll; the rest is sent
// only when something actually changed since the last one, which is why every
// field here is optional and setNewData tests for presence before assigning.
export interface LoadedData {
  onlines?: Onlines
  // Live routed connection counts by client name. Separate from onlines: an
  // idle but connected client is counted here even without recent traffic.
  connections?: Record<string, number>
  // Distinct client IPs per user, refreshed with connections on every poll.
  ipCounts?: Record<string, number>
  maintenance?: boolean
  lastLog?: string
  subURI?: string
  os?: string
  enableTraffic?: boolean
  config?: Config
  clients?: Client[]
  inbounds?: Inbound[]
  outbounds?: Outbound[]
  services?: Srv[]
  endpoints?: Endpoint[]
  tls?: tls[]
}

// What api/checkUpdate answers with. The server caches the lookup and answers
// with an empty `latest` when GitHub could not be reached. `method` is how this
// installation can take the update: in place under systemd, by pulling the
// image under docker, or by hand from the shell.
export interface UpdateInfo {
  current: string
  latest: string
  url: string
  hasUpdate: boolean
  method: 'systemd' | 'docker' | 'manual'
}

// The duplicate-tag check works on any of the four lists without caring which
// one it was handed.
type Tagged = Inbound | Outbound | Srv | Endpoint

let clientBootstrapSeq = 0
let loadDataSeq = 0
let onlineSummarySeq = 0

const Data = defineStore('Data', {
  state: () => ({ 
    lastLoad: 0,
    // Opaque server revision for the client page. It changes on management
    // writes (even within the same second) and invalidates only the current
    // page; it deliberately does not replace the global clients array.
    clientRevision: '',
    clientBootstrapAt: 0,
    reloadItems: localStorage.getItem("reloadItems")?.split(',')?? <string[]>[],
    subURI: "",
    os: "",
    enableTraffic: false,
    // The core is stopped on purpose. Polled with the rest so every page can
    // say so, not just the one that turned it on.
    maintenance: false,
    // A newer release, looked up once per page load.
    update: <UpdateInfo | null>null,
    updateVisible: false,
    onlines: <Onlines>{inbound: [], outbound: [], user: []},
    onlineSummary: <OnlineSummary | null>null,
    onlineSummaryStatus: <OnlineSummaryStatus>'idle',
    onlineSummaryLastStarted: -1,
    connections: <Record<string, number>>{},
    ipCounts: <Record<string, number>>{},
    config: <Config>{},
    inbounds: <Inbound[]>[],
    outbounds: <Outbound[]>[],
    services: <Srv[]>[],
    endpoints: <Endpoint[]>[],
    clients: <Client[]>[],
    tlsConfigs: <tls[]>[],
  }),
  actions: {
    // Invalidate in-flight route polls so a late response from the previous
    // route cannot overwrite the store after navigating or logging out.
    invalidatePendingLoads() {
      clientBootstrapSeq++
      loadDataSeq++
      onlineSummarySeq++
      this.onlineSummary = null
      this.onlineSummaryStatus = 'idle'
      this.onlineSummaryLastStarted = -1
    },
    invalidateOnlineSummary() {
      onlineSummarySeq++
      this.onlineSummaryLastStarted = -1
    },
    // Bounded homepage online summary. Does not touch legacy Data.onlines or
    // fall back to api/onlines/api/load; older responses are discarded by seq.
    async loadOnlineSummary(dedupe = false) {
      const now = Date.now()
      const elapsed = now - this.onlineSummaryLastStarted
      // The route poll and the home component both use this action with
      // dedupe=true; coalesce same-tick callers while allowing a fresh request
      // after 10s. Direct callers without dedupe always issue their request.
      if (dedupe && this.onlineSummaryLastStarted >= 0 && elapsed >= 0 && elapsed < 2000) return
      this.onlineSummaryLastStarted = now
      const seq = ++onlineSummarySeq
      this.onlineSummaryStatus = 'loading'
      const msg = await HttpUtils.get<unknown>('api/onlineSummary')
      if (seq !== onlineSummarySeq) return
      const summary = msg.success ? normalizeOnlineSummary(msg.obj) : null
      if (!summary) {
        this.onlineSummary = null
        this.onlineSummaryStatus = 'unavailable'
        return
      }
      this.onlineSummary = summary
      this.onlineSummaryStatus = 'ready'
    },
    // Lightweight client-route poll: only revision/maintenance/small globals.
    // Never fetches clients, inbounds, outbounds, config, online or IP maps.
    async loadClientsBootstrap() {
      const seq = ++clientBootstrapSeq
      const msg = await HttpUtils.get<ClientBootstrap>('api/clients/bootstrap')
      if (seq !== clientBootstrapSeq) return
      if (!msg.success || !msg.obj) return
      const obj = msg.obj
      if (typeof obj.revision === 'string') this.clientRevision = obj.revision
      this.maintenance = obj.maintenance ?? false
      this.clientBootstrapAt = Date.now()
      if (obj.lastLog) {
        push.error({
          title: i18n.global.t('error.core'),
          duration: 5000,
          message: obj.lastLog
        })
      }
      if (obj.subURI) this.subURI = obj.subURI
      if (obj.os) this.os = obj.os
      if (Object.hasOwn(obj, 'enableTraffic')) this.enableTraffic = obj.enableTraffic ?? false
    },
    async loadData() {
      const seq = ++loadDataSeq
      const msg = await HttpUtils.get<LoadedData>('api/load', this.lastLoad >0 ? {lu: this.lastLoad} : {} )
      if (seq !== loadDataSeq) return
      if(msg.success) {
        if (msg.obj.onlines) this.onlines = msg.obj.onlines
        if (msg.obj.connections) this.connections = msg.obj.connections
        if (msg.obj.ipCounts) this.ipCounts = msg.obj.ipCounts
        this.maintenance = msg.obj.maintenance ?? false
        if (msg.obj.lastLog) {
          push.error({
            title: i18n.global.t('error.core'),
            duration: 5000,
            message: msg.obj.lastLog
          })
        }
        
        if (msg.obj.config) {
          this.setNewData(msg.obj)
        }
      }
    },
    async checkUpdate() {
      const msg = await HttpUtils.get<UpdateInfo>('api/checkUpdate')
      if (msg.success && msg.obj?.hasUpdate) this.update = msg.obj
    },
    setNewData(data: LoadedData) {
      this.lastLoad = Math.floor((new Date()).getTime()/1000)
      if (data.subURI) this.subURI = data.subURI
      if (data.os) this.os = data.os
      // hasOwn, not truthiness: turning traffic accounting off sends false,
      // which the old test discarded, so the panel kept showing it as on until
      // the page was reloaded.
      if (Object.hasOwn(data, 'enableTraffic')) this.enableTraffic = data.enableTraffic ?? false
      if (Object.hasOwn(data, 'connections')) this.connections = data.connections ?? {}
      if (Object.hasOwn(data, 'ipCounts')) this.ipCounts = data.ipCounts ?? {}
      if (data.config) this.config = data.config
      if (Object.hasOwn(data, 'clients')) this.clients = data.clients ?? []
      if (Object.hasOwn(data, 'inbounds')) this.inbounds = data.inbounds ?? []
      if (Object.hasOwn(data, 'outbounds')) this.outbounds = data.outbounds ?? []
      if (Object.hasOwn(data, 'services')) this.services = data.services ?? []
      if (Object.hasOwn(data, 'endpoints')) this.endpoints = data.endpoints ?? []
      if (Object.hasOwn(data, 'tls')) this.tlsConfigs = data.tls ?? []
    },
    async loadInbounds(ids: number[]): Promise<Inbound[]> {
      const options = ids.length > 0 ? {id: ids.join(",")} : {}
      const msg = await HttpUtils.get<{ inbounds: Inbound[] }>('api/inbounds', options)
      if(msg.success) {
        return msg.obj.inbounds
      }
      return <Inbound[]>[]
    },
    // Detail for QR/code views (kept as a store method so existing callers
    // such as QrCode.vue stay untouched). New client page/modals call the
    // resource detail endpoint directly.
    async loadClients(id: number): Promise<Client> {
      if (!Number.isInteger(Number(id)) || Number(id) <= 0) return <Client>{}
      const msg = await HttpUtils.get<Client>(`api/clients/${Number(id)}`)
      if (msg.success && msg.obj) {
        return msg.obj
      }
      return <Client>{}
    },
    async save (object: string, action: string, data: unknown, initUsers?: number[]): Promise<boolean> {
      const postData = {
        object: object,
        action: action,
        data: JSON.stringify(data, null, 2),
        initUsers: initUsers?.join(',') ?? undefined
      }
      const msg = await HttpUtils.post<LoadedData>('api/save', postData)
      if (msg.success) {
        const objectName = ['tls', 'config'].includes(object) ? object : object.substring(0, object.length - 1)
        push.success({
          title: i18n.global.t('success'),
          duration: 5000,
          message: i18n.global.t('actions.' + action) + " " + i18n.global.t('objects.' + objectName)
        })
        this.setNewData(msg.obj)
      }
      return msg.success
    },
    // Check duplicate client name
    checkClientName (id: number, newName: string): boolean {
      const oldName = id > 0 ? this.clients.findLast(i => i.id == id)?.name : null
      if (newName != oldName && this.clients.findIndex(c => c.name == newName) != -1) {
        push.error({
          message: i18n.global.t('error.dplData') + ": " + i18n.global.t('client.name')
        })
        return true
      }
      return false
    },
    // Check bulk client names
    checkBulkClientNames (names: string[]): boolean {
      const newNames = new Set(names)
      const oldNames = new Set(this.clients.map(c => c.name))
      const allNames = new Set([...oldNames, ...newNames])
      if (newNames.size != names.length || oldNames.size + newNames.size != allNames.size) {
        push.error({
          message: i18n.global.t('error.dplData') + ": " + i18n.global.t('client.name')
        })
        return true
      }
      return false
    },
    // check duplicate tag
    checkTag (object: string, id: number, tag: string): boolean {
      let objects: Tagged[]
      switch (object) {
        case 'inbound':
          objects = this.inbounds
          break
        case 'outbound':
          objects = this.outbounds
          break
        case 'service':
          objects = this.services
          break
        case 'endpoint':
          objects = this.endpoints
          break
        default:
          return false
      }
      const oldObject = id > 0 ? objects.findLast(i => i.id == id) : null
      if (tag != oldObject?.tag && objects.findIndex(i => i.tag == tag) != -1) {
        push.error({
          message: i18n.global.t('error.dplData') + ": " + i18n.global.t('objects.tag')
        })
        return true
      }
      return false
    },
  }
})

export default Data