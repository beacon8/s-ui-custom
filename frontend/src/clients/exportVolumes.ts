import { createZip, type ZipEntry } from '@/utils/zip'

export interface ExportVolumeLimits {
  // Maximum data rows per volume (each volume also carries one XLSX entry).
  maxRows: number
  // Hard cap for the resulting ZIP archive bytes.
  maxBytes: number
  // Total ZIP entries (rows + XLSX); classic ZIP allows at most 65535.
  maxZipEntries: number
}

export const DEFAULT_EXPORT_VOLUME_LIMITS: ExportVolumeLimits = {
  maxRows: 500,
  maxBytes: 64 * 1024 * 1024,
  maxZipEntries: 0xffff,
}

export interface ZipExportVolume<T> {
  index: number
  name: string
  zip: Uint8Array
  rows: T[]
}

export interface ExportVolumeProgress {
  rows: number
  volumes: number
  phase: 'render' | 'volume'
}

export interface ZipVolumeOptions<T> {
  baseName: string
  limits?: Partial<ExportVolumeLimits>
  renderEntry: (row: T) => Promise<Uint8Array>
  buildEntries: (rows: T[], pngs: Uint8Array[], suffix: string) => ZipEntry[]
  isCancelled?: () => boolean
  onProgress?: (progress: ExportVolumeProgress) => void
}

export class ExportCancelledError extends Error {
  code = 'EXPORT_CANCELLED'
  constructor() {
    super('export cancelled')
    this.name = 'ExportCancelledError'
  }
}

interface Payload<T> {
  row: T
  png: Uint8Array
}

function asyncIteratorOf<T>(source: AsyncIterable<T> | Iterable<T>): AsyncIterator<T> {
  if (typeof (source as AsyncIterable<T>)[Symbol.asyncIterator] === 'function') {
    return (source as AsyncIterable<T>)[Symbol.asyncIterator]()
  }
  const iterator = (source as Iterable<T>)[Symbol.iterator]()
  return {
    next: async () => iterator.next(),
    return: iterator.return ? async () => iterator.return!() : undefined,
  }
}

const suffixFor = (multi: boolean, index: number): string =>
  multi ? `-part${String(index).padStart(2, '0')}` : ''

// Stream rows into ZIP volumes. Only the current volume's rows and PNG bytes
// are kept in memory; volumes are emitted (and can be downloaded/released) as
// soon as a row-count/byte bound is reached. Partitioning checks the actual
// stored ZIP size, so every emitted archive respects the byte cap and the
// classic ZIP uint16/uint32 limits.
export async function* zipExportVolumes<T>(
  source: AsyncIterable<T> | Iterable<T>,
  options: ZipVolumeOptions<T>,
): AsyncGenerator<ZipExportVolume<T>> {
  const limits: ExportVolumeLimits = { ...DEFAULT_EXPORT_VOLUME_LIMITS, ...(options.limits ?? {}) }
  if (!Number.isInteger(limits.maxRows) || limits.maxRows < 1) {
    throw new Error('volume maxRows must be a positive integer')
  }
  if (!Number.isFinite(limits.maxBytes) || limits.maxBytes < 2) {
    throw new Error('volume maxBytes must be at least 2 bytes')
  }
  const maxZipEntries = Math.min(
    0xffff,
    Number.isInteger(limits.maxZipEntries) && limits.maxZipEntries > 1 ? limits.maxZipEntries : 0xffff,
  )
  const maxRows = Math.min(limits.maxRows, maxZipEntries - 1)
  const baseName = options.baseName.replace(/\.zip$/i, '')
  const probeSuffix = suffixFor(true, 1)

  const zipFor = (payloads: Payload<T>[], suffix: string): Uint8Array => {
    const entries = options.buildEntries(
      payloads.map(item => item.row),
      payloads.map(item => item.png),
      suffix,
    )
    return createZip(entries)
  }

  const partition = (payloads: Payload<T>[]): Payload<T>[][] => {
    if (payloads.length === 0) return []
    if (payloads.length <= maxRows && zipFor(payloads, probeSuffix).length <= limits.maxBytes) {
      return [payloads]
    }
    if (payloads.length <= 1) {
      throw new Error(`export row exceeds volume byte limit (${limits.maxBytes} bytes)`)
    }
    const middle = Math.ceil(payloads.length / 2)
    return [
      ...partition(payloads.slice(0, middle)),
      ...partition(payloads.slice(middle)),
    ]
  }

  const iterator = asyncIteratorOf(source)
  const current: Payload<T>[] = []
  let currentPngBytes = 0
  let processed = 0
  let emitted = 0

  const flush = function* (payloads: Payload<T>[], finalFlush: boolean): Generator<ZipExportVolume<T>> {
    const groups = partition(payloads)
    for (let i = 0; i < groups.length; i++) {
      if (options.isCancelled?.()) throw new ExportCancelledError()
      const group = groups[i]
      const isLastGroup = finalFlush && i === groups.length - 1
      const multi = emitted > 0 || !finalFlush || !isLastGroup
      const suffix = suffixFor(multi, emitted + 1)
      const zip = zipFor(group, suffix)
      if (zip.length > limits.maxBytes) {
        throw new Error(`export volume exceeds byte limit (${limits.maxBytes} bytes)`)
      }
      const volume: ZipExportVolume<T> = {
        index: emitted + 1,
        name: `${baseName}${suffix}.zip`,
        zip,
        rows: group.map(item => item.row),
      }
      emitted++
      yield volume
      options.onProgress?.({ rows: processed, volumes: emitted, phase: 'volume' })
    }
  }

  try {
    for (;;) {
      if (options.isCancelled?.()) throw new ExportCancelledError()
      const next = await iterator.next()
      if (next.done) break
      if (current.length >= maxRows) {
        yield* flush(current.splice(0, current.length), false)
        currentPngBytes = 0
      }
      const row = next.value
      const png = await options.renderEntry(row)
      if (options.isCancelled?.()) throw new ExportCancelledError()
      if (current.length > 0 && currentPngBytes + png.length > limits.maxBytes) {
        yield* flush(current.splice(0, current.length), false)
        currentPngBytes = 0
      }
      current.push({ row, png })
      currentPngBytes += png.length
      processed++
      options.onProgress?.({ rows: processed, volumes: emitted, phase: 'render' })
    }
    if (current.length) {
      yield* flush(current.splice(0, current.length), true)
    }
  } finally {
    if (typeof iterator.return === 'function') {
      try { await iterator.return() } catch { /* source cleanup must not mask export error */ }
    }
  }
}
