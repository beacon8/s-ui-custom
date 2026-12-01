import { isValidSocksHost, normalizeSocksHost } from './clientExport'

// Panel-wide history of relay hosts shown in the node export dialog. The JSON
// stored in settings is an array; every entry carries an admin note so two
// lines that share an address family (or a provider) can be told apart.

export interface RelayAddressEntry {
  address: string
  remark: string
  lastUsedAt: number
}

export const RELAY_LIBRARY_LIMIT = 100

const cleanAddress = (value: unknown): string => normalizeSocksHost(String(value ?? ''))

const cleanEntry = (value: unknown): RelayAddressEntry | null => {
  if (!value || typeof value !== 'object') return null
  const raw = value as Record<string, unknown>
  const address = cleanAddress(raw.address)
  if (!address || !isValidSocksHost(address)) return null
  const lastUsedAt = Number(raw.lastUsedAt)
  return {
    address,
    remark: String(raw.remark ?? '').trim().slice(0, 80),
    lastUsedAt: Number.isFinite(lastUsedAt) && lastUsedAt > 0 ? Math.floor(lastUsedAt) : 0,
  }
}

const dedupe = (entries: RelayAddressEntry[]): RelayAddressEntry[] => {
  const byAddress = new Map<string, RelayAddressEntry>()
  for (const entry of entries) {
    const key = entry.address.toLowerCase()
    const existing = byAddress.get(key)
    if (!existing) {
      byAddress.set(key, { ...entry })
      continue
    }
    byAddress.set(key, {
      address: existing.address,
      remark: existing.remark || entry.remark,
      lastUsedAt: Math.max(existing.lastUsedAt, entry.lastUsedAt),
    })
  }
  return Array.from(byAddress.values())
    .sort((a, b) => b.lastUsedAt - a.lastUsedAt || a.address.localeCompare(b.address))
    .slice(0, RELAY_LIBRARY_LIMIT)
}

export const parseRelayLibrary = (raw: unknown): RelayAddressEntry[] => {
  if (typeof raw !== 'string' || !raw.trim()) return []
  try {
    const parsed = JSON.parse(raw) as unknown
    if (!Array.isArray(parsed)) return []
    return dedupe(parsed.map(cleanEntry).filter((entry): entry is RelayAddressEntry => entry !== null))
  } catch {
    return []
  }
}

// mergeRelayUsage records the addresses of a finished export. Existing remarks
// survive, duplicate spellings (case, brackets, :port) collapse to one entry,
// and a new address starts with an empty remark the admin can fill in.
export const mergeRelayUsage = (
  library: RelayAddressEntry[],
  addresses: string[],
  now: number,
): RelayAddressEntry[] => {
  const entries = dedupe(library)
  const byAddress = new Map(entries.map(entry => [entry.address.toLowerCase(), entry]))
  for (const value of addresses) {
    const address = cleanAddress(value)
    if (!address || !isValidSocksHost(address)) continue
    const key = address.toLowerCase()
    const existing = byAddress.get(key)
    if (existing) {
      existing.lastUsedAt = now
      continue
    }
    const entry: RelayAddressEntry = { address, remark: '', lastUsedAt: now }
    byAddress.set(key, entry)
    entries.push(entry)
  }
  return dedupe(entries)
}

export const upsertRelayAddress = (
  library: RelayAddressEntry[],
  value: string,
  remark: string,
  now: number,
): RelayAddressEntry[] => {
  const address = cleanAddress(value)
  if (!address || !isValidSocksHost(address)) return dedupe(library)
  const entries = dedupe(library)
  const existing = entries.find(entry => entry.address.toLowerCase() === address.toLowerCase())
  if (existing) {
    existing.remark = remark.trim().slice(0, 80)
    existing.lastUsedAt = Math.max(existing.lastUsedAt, now)
    return dedupe(entries)
  }
  entries.push({ address, remark: remark.trim().slice(0, 80), lastUsedAt: now })
  return dedupe(entries)
}

export const removeRelayAddress = (library: RelayAddressEntry[], address: string): RelayAddressEntry[] =>
  library.filter(entry => entry.address.toLowerCase() !== address.toLowerCase())

export const relayOptionLabel = (entry: RelayAddressEntry): string =>
  entry.remark ? `${entry.remark} · ${entry.address}` : entry.address

export const findRelayEntry = (
  library: RelayAddressEntry[],
  address: string,
): RelayAddressEntry | undefined => {
  const normalized = cleanAddress(address).toLowerCase()
  if (!normalized) return undefined
  return library.find(entry => entry.address.toLowerCase() === normalized)
}
