// A tiny ZIP writer for the export package. The archive is stored (method 0)
// rather than deflated: PNGs are already compressed, and the XLSX part is a
// few kilobytes, so the CPU and code of a deflate implementation buy nothing.
// File names are UTF-8 (general purpose bit 11) so Chinese client names survive.

export interface ZipEntry {
  name: string
  data: Uint8Array
}

const CRC_TABLE = (() => {
  const table = new Uint32Array(256)
  for (let n = 0; n < 256; n++) {
    let c = n
    for (let k = 0; k < 8; k++) c = c & 1 ? 0xedb88320 ^ (c >>> 1) : c >>> 1
    table[n] = c >>> 0
  }
  return table
})()

export const crc32 = (data: Uint8Array): number => {
  let crc = 0xffffffff
  for (let i = 0; i < data.length; i++) crc = CRC_TABLE[(crc ^ data[i]) & 0xff] ^ (crc >>> 8)
  return (crc ^ 0xffffffff) >>> 0
}

const dosDateTime = (date: Date): { time: number, day: number } => {
  const year = date.getFullYear()
  const time = (date.getHours() << 11) | (date.getMinutes() << 5) | Math.floor(date.getSeconds() / 2)
  const day = ((year - 1980) << 9) | ((date.getMonth() + 1) << 5) | date.getDate()
  return { time, day }
}

// encodeName is a Writer helper: it appends UTF-8 bytes of a ZIP path.
const utf8 = new TextEncoder()

const writeU16 = (view: DataView, offset: number, value: number) => view.setUint16(offset, value, true)
const writeU32 = (view: DataView, offset: number, value: number) => view.setUint32(offset, value >>> 0, true)

const ZIP_MAX_ENTRIES = 0xffff
const ZIP_MAX_U32 = 0xffffffff
const ZIP_MAX_U16 = 0xffff

export const createZip = (entries: ZipEntry[], now = new Date()): Uint8Array => {
  // Classic ZIP (without ZIP64) stores counts in uint16 and offsets/sizes in
  // uint32. Fail loudly before writing truncated EOCD fields; callers must
  // split large exports into safe volumes.
  if (entries.length > ZIP_MAX_ENTRIES) {
    throw new Error(`ZIP entry count ${entries.length} exceeds ${ZIP_MAX_ENTRIES}; split into volumes`)
  }
  let checkedOffset = 0
  let checkedCentralSize = 0
  for (const entry of entries) {
    const encodedName = utf8.encode(entry.name)
    if (encodedName.length > ZIP_MAX_U16) {
      throw new Error('ZIP entry name exceeds 65535 UTF-8 bytes')
    }
    const dataSize = entry.data?.length
    if (typeof dataSize !== 'number' || !Number.isInteger(dataSize) || dataSize < 0 || dataSize > ZIP_MAX_U32) {
      throw new Error('ZIP entry data size exceeds uint32')
    }
    const localSize = 30 + encodedName.length + dataSize
    const centralSize = 46 + encodedName.length
    checkedOffset += localSize
    checkedCentralSize += centralSize
    if (checkedOffset > ZIP_MAX_U32 || checkedCentralSize > ZIP_MAX_U32) {
      throw new Error('ZIP archive exceeds uint32 size/offset limits; split into volumes')
    }
  }
  if (checkedOffset + checkedCentralSize + 22 > ZIP_MAX_U32) {
    throw new Error('ZIP archive exceeds uint32 size/offset limits; split into volumes')
  }
  const { time, day } = dosDateTime(now)
  const localParts: Uint8Array[] = []
  const centralParts: Uint8Array[] = []
  let offset = 0
  let centralSize = 0

  for (const entry of entries) {
    const name = utf8.encode(entry.name)
    const crc = crc32(entry.data)
    const local = new Uint8Array(30 + name.length)
    const localView = new DataView(local.buffer)
    writeU32(localView, 0, 0x04034b50)
    writeU16(localView, 4, 20) // version needed
    writeU16(localView, 6, 0x0800) // UTF-8 names
    writeU16(localView, 8, 0) // stored
    writeU16(localView, 10, time)
    writeU16(localView, 12, day)
    writeU32(localView, 14, crc)
    writeU32(localView, 18, entry.data.length)
    writeU32(localView, 22, entry.data.length)
    writeU16(localView, 26, name.length)
    writeU16(localView, 28, 0)
    local.set(name, 30)
    localParts.push(local, entry.data)

    const central = new Uint8Array(46 + name.length)
    const centralView = new DataView(central.buffer)
    writeU32(centralView, 0, 0x02014b50)
    writeU16(centralView, 4, 20) // version made by
    writeU16(centralView, 6, 20) // version needed
    writeU16(centralView, 8, 0x0800)
    writeU16(centralView, 10, 0)
    writeU16(centralView, 12, time)
    writeU16(centralView, 14, day)
    writeU32(centralView, 16, crc)
    writeU32(centralView, 20, entry.data.length)
    writeU32(centralView, 24, entry.data.length)
    writeU16(centralView, 28, name.length)
    writeU16(centralView, 30, 0) // extra
    writeU16(centralView, 32, 0) // comment
    writeU16(centralView, 34, 0) // disk
    writeU16(centralView, 36, 0) // internal attrs
    writeU32(centralView, 38, 0) // external attrs
    writeU32(centralView, 42, offset)
    central.set(name, 46)
    centralParts.push(central)
    centralSize += central.length

    offset += local.length + entry.data.length
  }

  const end = new Uint8Array(22)
  const endView = new DataView(end.buffer)
  writeU32(endView, 0, 0x06054b50)
  writeU16(endView, 4, 0)
  writeU16(endView, 6, 0)
  writeU16(endView, 8, entries.length)
  writeU16(endView, 10, entries.length)
  writeU32(endView, 12, centralSize)
  writeU32(endView, 16, offset)
  writeU16(endView, 20, 0)

  const total = offset + centralSize + end.length
  const out = new Uint8Array(total)
  let cursor = 0
  for (const part of [...localParts, ...centralParts, end]) {
    out.set(part, cursor)
    cursor += part.length
  }
  return out
}
