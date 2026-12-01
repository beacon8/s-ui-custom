import { actionKeys } from '@/types/rules'

// Labels used by the route editor. Keeping this list here means the table and
// the editor describe the same condition in the same words.
const conditionLabelKeys: Record<string, string> = {
  inbound: 'pages.inbounds',
  auth_user: 'pages.clients',
  ip_version: 'rule.ipVer',
  network: 'network',
  protocol: 'protocol',
  domain: 'rule.domain',
  domain_suffix: 'rule.domainSufix',
  domain_keyword: 'rule.domainKw',
  domain_regex: 'rule.domainRgx',
  ip_cidr: 'rule.ip',
  ip_is_private: 'rule.privateIp',
  port: 'rule.port',
  port_range: 'rule.portRange',
  source_ip_cidr: 'rule.srcCidr',
  source_ip_is_private: 'rule.srcPrivateIp',
  source_port: 'rule.srcPort',
  source_port_range: 'rule.srcPortRange',
  rule_set: 'rule.ruleset',
  preferred_by: 'rule.preferredBy',
  interface_address: 'rule.interfaceAddr',
  network_interface_address: 'rule.networkInterfaceAddr',
  default_interface_address: 'rule.defaultInterfaceAddr',
}

const skipKeys = new Set(['type', 'mode', 'rules', ...actionKeys])

type Translate = (key: string) => string

const valueText = (value: unknown): string => {
  if (Array.isArray(value)) return value.join(', ')
  if (typeof value === 'boolean') return ''
  if (value == null) return ''
  return String(value)
}

const summarizeSimple = (rule: Record<string, unknown>, t: Translate): string => {
  const parts: string[] = []
  for (const key of Object.keys(rule)) {
    if (skipKeys.has(key) || key.startsWith('__')) continue
    const label = t(conditionLabelKeys[key] ?? key)
    const value = valueText(rule[key])
    parts.push(value ? `${label}: ${value}` : label)
  }
  return parts.join(' · ')
}

// Logical rules carry their own sub-rules. Show the mode and every sub-rule,
// while simple rules show the condition labels with their configured values.
export const summarizeRule = (rule: Record<string, unknown>, t: Translate): string => {
  const subRules = Array.isArray(rule.rules) ? rule.rules as Record<string, unknown>[] : []
  if (subRules.length > 0) {
    const mode = String(rule.mode ?? 'and').toUpperCase()
    const parts = subRules.map(sub => summarizeSimple(sub, t)).filter(Boolean)
    return parts.length ? `${mode}: ${parts.join(' + ')}` : t('rule.noConditions')
  }
  return summarizeSimple(rule, t) || t('rule.noConditions')
}
