import { describe, expect, it } from 'vitest'
import {
  assignPngNames,
  buildExportXlsx,
  displayWidth,
  formatSocksCell,
  isValidSocksHost,
  nodeCredential,
  normalizeSocksHost,
  outboundIpText,
  parseSocksLink,
  sanitizeFileName,
  type ExportRow,
  type ExportSheetRow,
  type SheetHeaders,
} from './clientExport'

const b64 = (value: string): string => btoa(value)

const headers: SheetHeaders = {
  name: '名称',
  ip: 'IP',
  socks: 'SOCKS链接',
  credential: 'UUID/Password',
  nodeLink: '节点链接',
  linkWithProtocol: protocol => `链接(${protocol})`,
}

const sheetRow = (overrides: Partial<ExportSheetRow> = {}): ExportSheetRow => ({
  clientName: 'LN1127-JP-001',
  ip: '43.230.55.68',
  socks: 'jp.example.com:31768:demo001:demoPass',
  credential: '2306225e-1bef-4fbd-942a-09adf9575ff5',
  link: 'vless://2306225e-1bef-4fbd-942a-09adf9575ff5@as-pro.example.com:30206?type=tcp#LN1127-JP-001',
  ...overrides,
})

describe('nodeCredential', () => {
  it('reads the VLESS UUID from the link', () => {
    expect(nodeCredential('vless://2306225e-1bef-4fbd-942a-09adf9575ff5@host:443?type=tcp#n'))
      .toBe('2306225e-1bef-4fbd-942a-09adf9575ff5')
  })

  it('decodes a percent-encoded password', () => {
    expect(nodeCredential('trojan://p%40ss%3Aword@host:443#n')).toBe('p@ss:word')
    expect(nodeCredential('anytls://uuid-style-password@host:443#n')).toBe('uuid-style-password')
  })

  it('reads the vmess id from base64 JSON', () => {
    const payload = b64(JSON.stringify({ v: '2', id: '60804ec7-252f-466a-b9fd-3093df77d4fb', add: 'h', port: '443' }))
    expect(nodeCredential(`vmess://${payload}`)).toBe('60804ec7-252f-466a-b9fd-3093df77d4fb')
  })

  it('keeps every password segment of Shadowsocks links', () => {
    expect(nodeCredential(`ss://${b64('aes-256-gcm:plainPass')}@host:8388#n`)).toBe('plainPass')
    expect(nodeCredential(`ss://${b64('2022-blake3-aes-128-gcm:inboundKey:clientKey')}@host:8388#n`))
      .toBe('inboundKey:clientKey')
  })

  it('reads hysteria auth and the TUIC UUID', () => {
    expect(nodeCredential('hysteria://host:443?auth=authStr&security=tls#n')).toBe('authStr')
    expect(nodeCredential('tuic://uuid-id:password@host:443#n')).toBe('uuid-id')
  })

  it('returns an empty string instead of throwing on malformed links', () => {
    expect(nodeCredential('vmess://not-base64')).toBe('')
    expect(nodeCredential('not a link')).toBe('')
  })
})

describe('SOCKS entries', () => {
  it('parses a socks5 link', () => {
    expect(parseSocksLink('socks5://demo001:demoPass@jp.example.com:31768#socks-hk')).toEqual({
      host: 'jp.example.com',
      port: 31768,
      username: 'demo001',
      password: 'demoPass',
      label: 'socks-hk',
    })
  })

  it('parses an IPv6 socks5 link and formats it back with brackets', () => {
    const entry = parseSocksLink('socks5://u:p@[2001:db8::10]:1080#socks-v6')
    expect(entry).not.toBeNull()
    expect(formatSocksCell('2001:db8::10', entry!)).toBe('[2001:db8::10]:1080:u:p')
  })

  it('normalizes a pasted panel URL to its host', () => {
    expect(normalizeSocksHost('https://panel.example.com:2095/app/')).toBe('panel.example.com')
    expect(normalizeSocksHost('panel.example.com:2095')).toBe('panel.example.com')
    expect(normalizeSocksHost('[2001:db8::10]:2095')).toBe('2001:db8::10')
  })

  it('validates domains, IPv4 and IPv6', () => {
    expect(isValidSocksHost('jp.example.com')).toBe(true)
    expect(isValidSocksHost('203.0.113.10')).toBe(true)
    expect(isValidSocksHost('2001:db8::10')).toBe(true)
    expect(isValidSocksHost('bad host')).toBe(false)
    expect(isValidSocksHost('a/b')).toBe(false)
  })

  it('formats host:port:user:pass with IPv6 brackets', () => {
    expect(formatSocksCell('jp.example.com', {
      host: 'jp.example.com', port: 31768, username: 'demo001', password: 'demoPass', label: 'x',
    })).toBe('jp.example.com:31768:demo001:demoPass')
  })
})

describe('outboundIpText', () => {
  const labels = { direct: '直连', multi: '多出口', split: '按规则分流', unbound: '未绑定' }
  it('uses the address for ok and the localized status otherwise', () => {
    expect(outboundIpText({ status: 'ok', address: '43.230.55.68' }, labels)).toBe('43.230.55.68')
    expect(outboundIpText({ status: 'direct' }, labels)).toBe('直连')
    expect(outboundIpText({ status: 'multi' }, labels)).toBe('多出口')
    expect(outboundIpText({ status: 'split' }, labels)).toBe('按规则分流')
    expect(outboundIpText({ status: 'unbound' }, labels)).toBe('未绑定')
    expect(outboundIpText({ status: 'none' }, labels)).toBe('—')
    expect(outboundIpText(null, labels)).toBe('—')
  })
})

describe('file names', () => {
  it('cleans path separators and keeps a readable base', () => {
    expect(sanitizeFileName('LN/1127:JP*001')).toBe('LN_1127_JP_001')
    expect(sanitizeFileName('   ')).toBe('client')
    expect(sanitizeFileName('CON')).toBe('_CON')
  })

  it('appends protocol, inbound and a stable sequence to duplicates', () => {
    const rows: Array<Pick<ExportRow, 'clientName' | 'protocol' | 'inboundTag'>> = [
      { clientName: 'LN1127-JP-001', protocol: 'vless', inboundTag: 'line-a' },
      { clientName: 'LN1127-JP-001', protocol: 'vless', inboundTag: 'line-a' },
      { clientName: 'LN1127-JP-001', protocol: 'vless', inboundTag: 'line-b' },
      { clientName: 'ln1127-jp-001', protocol: 'vmess', inboundTag: 'line-c' },
    ]
    expect(assignPngNames(rows)).toEqual([
      'LN1127-JP-001.png',
      'LN1127-JP-001-vless.png',
      'LN1127-JP-001-vless-line-b.png',
      'ln1127-jp-001-vmess.png',
    ])
  })

  it('is unique even when cleaned names collide', () => {
    const rows = [
      { clientName: 'a/b', protocol: 'vless', inboundTag: 'x' },
      { clientName: 'a:b', protocol: 'vless', inboundTag: 'x' },
      { clientName: 'a?b', protocol: 'vless', inboundTag: 'x' },
    ]
    const names = assignPngNames(rows)
    expect(new Set(names.map(name => name.toLowerCase())).size).toBe(3)
  })
})

describe('column widths', () => {
  it('counts Chinese characters as two columns', () => {
    expect(displayWidth('名称')).toBe(4)
    expect(displayWidth('LN-001')).toBe(6)
    expect(displayWidth('链接(VLESS)')).toBe(11)
  })
})

describe('xlsx export', () => {
  it('writes a text workbook with the expected headers, full links and widths', () => {
    const longLink = `vless://uuid@host:30206?${'x'.repeat(300)}#客户/名称`
    const bytes = buildExportXlsx([
      sheetRow({ clientName: '001客户', socks: 'jp.example.com:31768:demo001:demoPass', link: longLink }),
      sheetRow({ clientName: 'LN1127-JP-002', credential: '00804ec7-252f-466a-b9fd-3093df77d4fb' }),
    ], headers, 'vless')
    const text = new TextDecoder().decode(bytes)
    expect(text.startsWith('PK\u0003\u0004')).toBe(true)
    expect(text).toContain('链接(VLESS)')
    expect(text).toContain('SOCKS链接')
    expect(text).toContain('uuid@host:30206')
    expect(text).toContain('客户/名称')
    expect(text).toContain('width="110"')
    // Leading zeros survive because the cell is an inline string.
    expect(text).toContain('00804ec7-252f-466a-b9fd-3093df77d4fb')
    expect(text).toContain('t="inlineStr"')
    expect(text).toContain('numFmtId="49"')
  })

  it('uses the unified node-link header for a mixed export', () => {
    const bytes = buildExportXlsx([sheetRow()], headers, null)
    const text = new TextDecoder().decode(bytes)
    expect(text).toContain('节点链接')
    expect(text).not.toContain('链接(VLESS)')
  })
})
