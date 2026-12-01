import { describe, expect, it } from 'vitest'
import {
  findRelayEntry,
  mergeRelayUsage,
  parseRelayLibrary,
  relayOptionLabel,
  removeRelayAddress,
  upsertRelayAddress,
} from './relayAddresses'

describe('parseRelayLibrary', () => {
  it('reads valid entries and keeps remarks', () => {
    const parsed = parseRelayLibrary(JSON.stringify([
      { address: 'relay-hk.example.com', remark: '香港中转', lastUsedAt: 100 },
      { address: '203.0.113.10', remark: '', lastUsedAt: 50 },
    ]))
    expect(parsed).toEqual([
      { address: 'relay-hk.example.com', remark: '香港中转', lastUsedAt: 100 },
      { address: '203.0.113.10', remark: '', lastUsedAt: 50 },
    ])
  })

  it('returns an empty list for broken or non-array values', () => {
    expect(parseRelayLibrary('not json')).toEqual([])
    expect(parseRelayLibrary('{}')).toEqual([])
    expect(parseRelayLibrary('')).toEqual([])
  })

  it('drops invalid hosts and collapses duplicates', () => {
    const parsed = parseRelayLibrary(JSON.stringify([
      { address: 'relay.example.com', remark: 'A', lastUsedAt: 10 },
      { address: 'RELAY.example.com:2095', remark: 'B', lastUsedAt: 20 },
      { address: 'bad host', remark: 'x', lastUsedAt: 30 },
    ]))
    expect(parsed).toEqual([{ address: 'relay.example.com', remark: 'A', lastUsedAt: 20 }])
  })
})

describe('mergeRelayUsage', () => {
  it('adds new addresses and updates the last-used time in place', () => {
    const merged = mergeRelayUsage([
      { address: 'old.example.com', remark: '旧线路', lastUsedAt: 1 },
    ], ['new.example.com', 'old.example.com'], 100)
    expect(merged).toEqual([
      { address: 'new.example.com', remark: '', lastUsedAt: 100 },
      { address: 'old.example.com', remark: '旧线路', lastUsedAt: 100 },
    ])
  })

  it('keeps an existing remark when the same address is used again', () => {
    const merged = mergeRelayUsage([
      { address: 'relay.example.com', remark: '香港中转', lastUsedAt: 1 },
    ], ['[relay.example.com]:2095'], 5)
    expect(merged[0].remark).toBe('香港中转')
  })

  it('caps the library so a long-lived panel cannot grow without bound', () => {
    const many = Array.from({ length: 120 }, (_, index) => ({
      address: `relay-${index}.example.com`,
      remark: '',
      lastUsedAt: index + 1,
    }))
    const merged = mergeRelayUsage(many, [], 0)
    expect(merged).toHaveLength(100)
    expect(merged[0].address).toBe('relay-119.example.com')
  })
})

describe('library editing helpers', () => {
  it('updates an existing remark or appends a new address', () => {
    const base = [{ address: 'a.example.com', remark: '', lastUsedAt: 1 }]
    expect(upsertRelayAddress(base, 'a.example.com', '香港', 2)[0].remark).toBe('香港')
    expect(upsertRelayAddress(base, 'b.example.com', '日本', 3)).toHaveLength(2)
  })

  it('removes case-insensitively and finds by normalized host', () => {
    const library = [
      { address: 'relay.example.com', remark: '香港', lastUsedAt: 1 },
      { address: 'jp.example.com', remark: '日本', lastUsedAt: 2 },
    ]
    expect(findRelayEntry(library, 'RELAY.example.com')?.remark).toBe('香港')
    expect(removeRelayAddress(library, 'RELAY.example.com')).toEqual([library[1]])
  })

  it('labels options with the remark first', () => {
    expect(relayOptionLabel({ address: 'relay.example.com', remark: '香港', lastUsedAt: 1 }))
      .toBe('香港 · relay.example.com')
    expect(relayOptionLabel({ address: 'relay.example.com', remark: '', lastUsedAt: 1 }))
      .toBe('relay.example.com')
  })
})
