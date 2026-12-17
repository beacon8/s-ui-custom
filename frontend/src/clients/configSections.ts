import HttpUtils, { type Msg } from '@/plugins/httputil'

export type ConfigSectionName = 'dns' | 'route' | 'basics' | 'certificate_providers'

export interface ConfigSectionApply {
  state: 'applied' | 'pending' | 'failed' | 'notRequired' | string
  version?: string
}

export interface ConfigSectionResponse<T = unknown> {
  section: ConfigSectionName
  value: T
  version: string
}

export interface ConfigSectionSaveResponse<T = unknown> extends ConfigSectionResponse<T> {
  apply: ConfigSectionApply
}

const JSON_HEADERS = { 'Content-Type': 'application/json' }

export function configSectionPath(section: ConfigSectionName): string {
  return `api/config/sections/${section}`
}

export function getConfigSection<T = unknown>(section: ConfigSectionName): Promise<Msg<ConfigSectionResponse<T>>> {
  return HttpUtils.get<ConfigSectionResponse<T>>(configSectionPath(section))
}

export function saveConfigSection<T = unknown>(section: ConfigSectionName, value: T, version: string, removedBindingClientIds: number[] = []): Promise<Msg<ConfigSectionSaveResponse<T>>> {
  const body: Record<string, unknown> = { value, version }
  if (removedBindingClientIds.length > 0) body.removedBindingClientIds = removedBindingClientIds
  return HttpUtils.post<ConfigSectionSaveResponse<T>>(configSectionPath(section), body, {
    headers: JSON_HEADERS,
  }, true)
}

export function cloneConfigSectionValue<T>(value: unknown, fallback: T): T {
  if (value === null || value === undefined || typeof value !== 'object' || Array.isArray(value)) {
    return JSON.parse(JSON.stringify(fallback)) as T
  }
  return JSON.parse(JSON.stringify(value)) as T
}

export function isConfigSectionConflict(msg: Msg<unknown>): boolean {
  const obj = msg?.obj as { code?: unknown } | null
  return typeof obj?.code === 'string' && obj.code === 'CONFIG_SECTION_CONFLICT'
}

// Keep the saved/apply distinction visible without adding new locale keys:
// pending uses the existing "saved; waiting to apply", while applied/failed
// explicitly show both the save result and the core apply outcome.
export function configSectionApplyNotice(apply: ConfigSectionApply | undefined, translate: (key: string) => string): string {
  const state = apply?.state ?? ''
  const saved = `${translate('actions.save')} ${translate('success')}`
  if (state === 'pending') return translate('client.applyPendingSaved')
  if (state === 'failed') return `${saved} · ${translate('client.applyFailed')}`
  if (state === 'applied') return `${saved} · ${translate('client.applyApplied')}`
  return `${saved} · ${translate('client.applyNotRequired')}`
}

export function configSectionApplyAlertType(apply: ConfigSectionApply | undefined): 'success' | 'warning' | 'error' {
  if (apply?.state === 'failed') return 'error'
  if (apply?.state === 'pending') return 'warning'
  return 'success'
}
