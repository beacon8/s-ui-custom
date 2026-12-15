import { describe, it, expect } from 'vitest'
import { createZip, type ZipEntry } from './zip'

const entries = (count: number): ZipEntry[] => Array.from({ length: count }, (_, i) => ({
  name: `e/${i}.bin`,
  data: new Uint8Array(0),
}))

const readU16 = (bytes: Uint8Array, offset: number): number => bytes[offset] | (bytes[offset + 1] << 8)
const readU32 = (bytes: Uint8Array, offset: number): number => (
  bytes[offset] | (bytes[offset + 1] << 8) | (bytes[offset + 2] << 16) | (bytes[offset + 3] << 24)
) >>> 0

const eocd = (bytes: Uint8Array) => {
  for (let i = bytes.length - 22; i >= 0; i--) {
    if (readU32(bytes, i) === 0x06054b50) {
      return {
        entries: readU16(bytes, i + 10),
        centralSize: readU32(bytes, i + 12),
        centralOffset: readU32(bytes, i + 16),
      }
    }
  }
  return null
}

describe('createZip uint16/uint32 boundaries', () => {
  it('writes correct EOCD counts for small archives', () => {
    const zip = createZip(entries(3))
    expect(eocd(zip)?.entries).toBe(3)
  })

  it('rejects 65536 and 100001 entries instead of truncating EOCD to 0/34465', () => {
    expect(() => createZip(entries(65536))).toThrow(/65535|split|volume/i)
    expect(() => createZip(entries(100001))).toThrow(/65535|split|volume/i)
  })

  it('rejects entries whose name or size would overflow the classic ZIP fields', () => {
    const hugeName = { name: 'a'.repeat(65536), data: new Uint8Array(0) }
    expect(() => createZip([hugeName])).toThrow()
    const hugeData = { name: 'x', data: { length: 0x1_0000_0000 } as unknown as Uint8Array }
    expect(() => createZip([hugeData])).toThrow()
    // Two ~2.2GB entries overflow uint32 offsets, caught before touching data.
    const big = { name: 'x', data: { length: 0x9000_0000 } as unknown as Uint8Array }
    expect(() => createZip([big, big, big])).toThrow()
  })
})
