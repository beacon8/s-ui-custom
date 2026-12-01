import { describe, expect, it } from 'vitest'
import { summarizeRule } from './ruleSummary'

const t = (key: string): string => ({
  'pages.clients': '用户管理',
  'pages.inbounds': '入站管理',
  'rule.domainSufix': '域名后缀',
  'protocol': '协议',
  'rule.privateIp': '匹配非公开 IP',
  'rule.noConditions': '尚未添加匹配条件',
}[key] ?? key)

describe('summarizeRule', () => {
  it('shows labels and values instead of a condition count', () => {
    expect(summarizeRule({ auth_user: ['WdkM3DF6'], action: 'route', outbound: 'socks-s28' }, t))
      .toBe('用户管理: WdkM3DF6')
  })

  it('summarizes multiple simple conditions and boolean switches', () => {
    expect(summarizeRule({
      protocol: ['dns'],
      ip_is_private: true,
      domain_suffix: ['example.com'],
    }, t)).toBe('协议: dns · 匹配非公开 IP · 域名后缀: example.com')
  })

  it('summarizes logical sub-rules with their mode', () => {
    expect(summarizeRule({
      type: 'logical',
      mode: 'or',
      rules: [{ protocol: ['dns'] }, { domain_suffix: ['example.com'] }],
      action: 'route',
      outbound: 'direct',
    }, t)).toBe('OR: 协议: dns + 域名后缀: example.com')
  })

  it('falls back to an explicit empty-condition label', () => {
    expect(summarizeRule({ action: 'sniff' }, t)).toBe('尚未添加匹配条件')
  })
})
