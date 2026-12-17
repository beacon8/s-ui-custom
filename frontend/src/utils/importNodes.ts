// One pasted line, ready to become the node object the API accepts. Blank
// lines are dropped but counted, so an error can still say "line 7" for what
// the operator sees in the textarea.
export interface ImportNodeLine {
  raw?: string
  uri?: string
  line: number
}

export function classifyNodeLines(text: string): ImportNodeLine[] {
  const lines: ImportNodeLine[] = []
  text.split('\n').forEach((value, index) => {
    const line = value.trim()
    if (line === '') return
    if (line.includes('://')) lines.push({ uri: line, line: index + 1 })
    else lines.push({ raw: line, line: index + 1 })
  })
  return lines
}

// The group shown before anything is submitted. It is the same natural-number
// interval the backend writes (US-2-11 for ten members starting at 2).
export function importGroupName(prefix: string, startId: number, count: number): string {
  if (prefix.trim() === '' || count <= 0) return ''
  return `${prefix.trim()}-${startId}-${startId + count - 1}`
}

// Chinese UI copy for import issue/error codes. Keep the stable API code and
// conflict value untouched; other locales keep the server's original message.
const importNodesErrorZh: Record<string, string> = {
  PREFIX_REQUIRED: '前缀不能为空',
  PREFIX_INVALID: '前缀格式无效，最多 32 个字符且只能包含字母、数字、下划线、点和连字符',
  START_ID_INVALID: '起始编号超出允许范围',
  ID_WIDTH_INVALID: '编号宽度超出允许范围',
  DEFAULT_PROTOCOL_INVALID: '默认协议只能是 SOCKS5 或 HTTP',
  NODES_REQUIRED: '至少填写一个节点',
  NODES_TOO_MANY: '单批节点数量超过上限',
  NODE_INVALID: '节点配置无效',
  CLIENT_NAME_TOO_LONG: '生成的客户名称超过 64 个字符',
  DUPLICATE_CLIENT_NAME: '两个节点生成了相同的客户名称',
  CLIENT_NAME_CONFLICT: '客户名称已被占用',
  OUTBOUND_TAG_CONFLICT: '出站标签已被占用',
  ENDPOINT_TAG_CONFLICT: '端点标签已被占用',
  CLIENT_INVALID: '客户端配置无效',
  INBOUNDS_REQUIRED: '请至少选择一个入站',
  INBOUND_NOT_FOUND: '所选入站不存在',
  INBOUND_NO_TAG: '所选入站没有标签，无法关联',
  INBOUND_NO_USER: '所选入站不支持按客户身份匹配，无法生成独立路由',
  DEFAULTS_VOLUME_AMBIGUOUS: '不能同时提交 volume 和 volumeGiB',
  DEFAULTS_VOLUME_INVALID: '流量额度无效',
  DEFAULTS_EXPIRY_INVALID: '到期时间不能为负数',
  DEFAULTS_RESET_DAYS_INVALID: '重置天数不能为负数',
  DEFAULTS_MAX_CONNS_INVALID: '最大连接数不能为负数',
  DEFAULTS_IP_LIMIT_INVALID: 'IP 限制不能为负数',
  DEFAULTS_RATE_INVALID: '速率限制超出允许范围',
  DEFAULTS_CONFIG_UNKNOWN: '共享配置包含未知的协议键',
  DEFAULTS_CONFIG_IDENTITY: '共享配置不能设置单客户身份字段',
  DEFAULTS_LINK_INVALID: '共享链接配置无效',
  NODE_EMPTY: '节点内容不能为空',
  NODE_REPRESENTATION: '节点只能使用一种表示方式（结构化字段、原始行或分享链接）',
  NODE_FORMAT: '节点格式无效，无法解析',
  NODE_URI_UNSUPPORTED: '不支持的分享链接协议',
  CONFIG_INVALID: '生成的配置无效',
  DB_ERROR: '数据库操作失败，请稍后重试',
  DB_BUSY: '数据库繁忙，请稍后重试',
  INTERNAL: '导入处理失败，请稍后重试',
  VALIDATION_FAILED: '批次未创建，请先修正以下问题。',
  IDEMPOTENCY_CONFLICT: '提交内容与之前的请求冲突，请刷新后重试',
  BATCH_DATA_MISSING: '导入批次数据缺失',
  BATCH_NOT_FOUND: '找不到对应的导入批次',
  BATCH_FORBIDDEN: '无权访问该导入批次',
  BATCH_CORRUPT: '导入批次数据已损坏，无法读取',
  BATCH_STATUS_UNSAVED: '批次已提交，但内核状态保存失败，请重新应用',
  CORE_APPLY_FAILED: '批次已提交，但应用到内核失败，请重新应用',
  COMMIT_UNCERTAIN: '提交结果无法确认，请先检查数据，不要重复提交',
  DEPENDENCY_UNAVAILABLE: '依赖服务当前不可用，请稍后重试',
  UNAUTHORIZED: '登录状态已失效，请重新登录',
  BAD_REQUEST: '请求参数无效',
  NETWORK: '网络请求失败，请检查连接后重试',
}

export function localizeImportErrorCode(code: string | undefined, fallback: string, locale: string): string {
  if (locale !== 'zhHans') return fallback
  const key = (code ?? '').trim().toUpperCase()
  return importNodesErrorZh[key] ?? '导入失败，请稍后重试。'
}
