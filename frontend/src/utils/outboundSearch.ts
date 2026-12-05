export type SearchableOutbound = Record<string, unknown>

// A query is matched against the tag, server address and port. Multiple
// whitespace-separated terms must all match at least one of those fields.
export function matchesOutboundSearch(outbound: SearchableOutbound, query: string): boolean {
  const terms = query.trim().toLowerCase().split(/\s+/).filter(Boolean)
  if (terms.length === 0) return true
  const fields = [outbound.tag, outbound.server, outbound.server_port]
    .filter((value) => value !== undefined && value !== null)
    .map((value) => String(value).toLowerCase())
  return terms.every((term) => fields.some((field) => field.includes(term)))
}

// A batch query is parsed once, on apply, so the per-row filter never splits
// the same text again: each returned row is already its list of lowercase
// terms. Blank rows disappear and repeated rows are kept once, in input order.
export function parseBatchOutboundSearch(input: string): string[][] {
  const seen = new Set<string>()
  const rows: string[][] = []
  for (const line of input.split(/\r?\n/)) {
    const terms = line.trim().toLowerCase().split(/\s+/).filter(Boolean)
    if (terms.length === 0) continue
    const key = terms.join(' ')
    if (seen.has(key)) continue
    seen.add(key)
    rows.push(terms)
  }
  return rows
}

// Rows are a union: any row matching is enough. Within one row every term has
// to match somewhere, the same rule the single-line search uses.
export function matchesOutboundBatchSearch(outbound: SearchableOutbound, rows: string[][]): boolean {
  if (rows.length === 0) return true
  const fields = [outbound.tag, outbound.server, outbound.server_port]
    .filter((value) => value !== undefined && value !== null)
    .map((value) => String(value).toLowerCase())
  return rows.some((terms) => terms.every((term) => fields.some((field) => field.includes(term))))
}
