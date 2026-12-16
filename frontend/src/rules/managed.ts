import HttpUtils, { type Msg } from '@/plugins/httputil'

// Read-only projection of client_egress_bindings. These rows describe
// configured bindings only; they do not claim the running core state.
export interface ManagedRouteRuleRow {
  clientId: number
  clientName: string
  outboundId: number
  outboundTag: string
  binding: boolean
}

export interface ManagedRouteRulePage {
  items: ManagedRouteRuleRow[]
  total: number
  page: number
  pageSize: number
}

export interface ManagedRouteRuleQuery {
  q?: string
  page?: number
  pageSize?: number
}

export function managedRouteRulesPath(): string {
  return 'api/config/managed-route-rules'
}

export function buildManagedRouteRuleParams(query: ManagedRouteRuleQuery): Record<string, unknown> {
  const params: Record<string, unknown> = {
    page: query.page && query.page > 0 ? query.page : 1,
    pageSize: query.pageSize && query.pageSize > 0 ? query.pageSize : 20,
  }
  const q = (query.q ?? '').trim()
  if (q) params.q = q
  return params
}

export function getManagedRouteRules(query: ManagedRouteRuleQuery): Promise<Msg<ManagedRouteRulePage>> {
  return HttpUtils.get<ManagedRouteRulePage>(managedRouteRulesPath(), buildManagedRouteRuleParams(query))
}
