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

  const zipFor = (payloads: Payload<T>[], suffix: string): Uint8Array => {
    const entries = options.buildEntries(
      payloads.map(item => item.row),
      payloads.map(item => item.png),
      suffix,
    )
    return createZip(entries)
  }

  // Partition multi-volume groups sequentially with the REAL volume number so
  // suffix length changes at 99->100 are measured accurately. Each successful
  // group ZIP is built once and reused for yielding.
  const partitionMulti = function* (
    payloads: Payload<T>[],
    nextIndex: { value: number },
  ): Generator<{ payloads: Payload<T>[], suffix: string, zip: Uint8Array }> {
    if (!payloads.length) return
    if (options.isCancelled?.()) throw new ExportCancelledError()
    if (payloads.length <= maxRows) {
      const start = nextIndex.value
      const suffix = suffixFor(true, start)
      const zip = zipFor(payloads, suffix)
      if (zip.length <= limits.maxBytes) {
        nextIndex.value = start + 1
        yield { payloads, suffix, zip }
        return
      }
      if (payloads.length <= 1) {
        throw new Error(`export row exceeds volume byte limit (${limits.maxBytes} bytes)`)
      }
    }
    const middle = Math.ceil(payloads.length / 2)
    yield* partitionMulti(payloads.slice(0, middle), nextIndex)
    yield* partitionMulti(payloads.slice(middle), nextIndex)
  }

  const iterator = asyncIteratorOf(source)
  const current: Payload<T>[] = []
  let currentPngBytes = 0
  let processed = 0
  let emitted = 0

  const flush = function* (payloads: Payload<T>[], finalFlush: boolean): Generator<ZipExportVolume<T>> {
    if (!payloads.length) return
    if (finalFlush && emitted === 0 && payloads.length <= maxRows) {
      if (options.isCancelled?.()) throw new ExportCancelledError()
      const singleZip = zipFor(payloads, '')
      if (singleZip.length <= limits.maxBytes) {
        emitted = 1
        yield {
          index: 1,
          name: `${baseName}.zip`,
          zip: singleZip,
          rows: payloads.map(item => item.row),
        }
        options.onProgress?.({ rows: processed, volumes: emitted, phase: 'volume' })
        return
      }
      if (payloads.length <= 1) {
        throw new Error(`export row exceeds volume byte limit (${limits.maxBytes} bytes)`)
      }
    }
    const nextIndex = { value: emitted + 1 }
    for (const built of partitionMulti(payloads, nextIndex)) {
      if (options.isCancelled?.()) throw new ExportCancelledError()
      if (built.zip.length > limits.maxBytes) {
        throw new Error(`export volume exceeds byte limit (${limits.maxBytes} bytes)`)
      }
      const volume: ZipExportVolume<T> = {
        index: emitted + 1,
        name: `${baseName}${built.suffix}.zip`,
        zip: built.zip,
        rows: built.payloads.map(item => item.row),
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

export interface HtmlExportVolume<T> {
  index: number
  name: string
  // Exact UTF-8 encoded bytes of the finished HTML document (what the Blob is
  // built from), so byte limits reflect the real output rather than character
  // counts or data-URL lengths alone.
  bytes: Uint8Array
  rows: T[]
}

export interface HtmlVolumeOptions<T> {
  baseName: string
  limits?: Partial<ExportVolumeLimits>
  renderEntry: (row: T) => Promise<string>
  buildHtml: (rows: T[], urls: string[], suffix: string) => string
  isCancelled?: () => boolean
  onProgress?: (progress: ExportVolumeProgress) => void
}

interface HtmlPayload<T> {
  row: T
  url: string
}

// Stream HTML export volumes with a final UTF-8 Blob byte budget. Each normal
// volume is built once and its bytes reused; a single row that cannot fit is
// rejected explicitly with an upper-bound error instead of emitting oversize
// HTML. Suffixes use the real volume number (including the 99->100 length
// change) and are measured in the final encoded document.
export async function* htmlExportVolumes<T>(
  source: AsyncIterable<T> | Iterable<T>,
  options: HtmlVolumeOptions<T>,
): AsyncGenerator<HtmlExportVolume<T>> {
  const limits: ExportVolumeLimits = { ...DEFAULT_EXPORT_VOLUME_LIMITS, ...(options.limits ?? {}) }
  if (!Number.isInteger(limits.maxRows) || limits.maxRows < 1) {
    throw new Error('volume maxRows must be a positive integer')
  }
  if (!Number.isFinite(limits.maxBytes) || limits.maxBytes < 2) {
    throw new Error('volume maxBytes must be at least 2 bytes')
  }
  const baseName = options.baseName.replace(/\.html$/i, '')
  const encoder = new TextEncoder()

  const buildBytes = (payloads: HtmlPayload<T>[], suffix: string): Uint8Array => {
    const html = options.buildHtml(
      payloads.map(item => item.row),
      payloads.map(item => item.url),
      suffix,
    )
    return encoder.encode(html)
  }

  const partitionMulti = function* (
    payloads: HtmlPayload<T>[],
    nextIndex: { value: number },
  ): Generator<{ payloads: HtmlPayload<T>[], suffix: string, bytes: Uint8Array }> {
    if (!payloads.length) return
    if (options.isCancelled?.()) throw new ExportCancelledError()
    if (payloads.length <= limits.maxRows) {
      const start = nextIndex.value
      const suffix = suffixFor(true, start)
      const bytes = buildBytes(payloads, suffix)
      if (bytes.length <= limits.maxBytes) {
        nextIndex.value = start + 1
        yield { payloads, suffix, bytes }
        return
      }
      if (payloads.length <= 1) {
        throw new Error(`export HTML row exceeds volume byte limit (${limits.maxBytes} bytes)`)
      }
    }
    const middle = Math.ceil(payloads.length / 2)
    yield* partitionMulti(payloads.slice(0, middle), nextIndex)
    yield* partitionMulti(payloads.slice(middle), nextIndex)
  }

  const iterator = asyncIteratorOf(source)
  const current: HtmlPayload<T>[] = []
  let currentUrlChars = 0
  let processed = 0
  let emitted = 0

  const flush = function* (payloads: HtmlPayload<T>[], finalFlush: boolean): Generator<HtmlExportVolume<T>> {
    if (!payloads.length) return
    if (finalFlush && emitted === 0 && payloads.length <= limits.maxRows) {
      if (options.isCancelled?.()) throw new ExportCancelledError()
      const bytes = buildBytes(payloads, '')
      if (bytes.length <= limits.maxBytes) {
        emitted = 1
        yield {
          index: 1,
          name: `${baseName}.html`,
          bytes,
          rows: payloads.map(item => item.row),
        }
        options.onProgress?.({ rows: processed, volumes: emitted, phase: 'volume' })
        return
      }
      if (payloads.length <= 1) {
        throw new Error(`export HTML row exceeds volume byte limit (${limits.maxBytes} bytes)`)
      }
    }
    const nextIndex = { value: emitted + 1 }
    for (const built of partitionMulti(payloads, nextIndex)) {
      if (options.isCancelled?.()) throw new ExportCancelledError()
      if (built.bytes.length > limits.maxBytes) {
        throw new Error(`export HTML volume exceeds byte limit (${limits.maxBytes} bytes)`)
      }
      const volume: HtmlExportVolume<T> = {
        index: emitted + 1,
        name: `${baseName}${built.suffix}.html`,
        bytes: built.bytes,
        rows: built.payloads.map(item => item.row),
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
      if (current.length >= limits.maxRows) {
        yield* flush(current.splice(0, current.length), false)
        currentUrlChars = 0
      }
      const row = next.value
      const url = await options.renderEntry(row)
      if (options.isCancelled?.()) throw new ExportCancelledError()
      if (current.length > 0 && currentUrlChars + url.length > limits.maxBytes) {
        yield* flush(current.splice(0, current.length), false)
        currentUrlChars = 0
      }
      current.push({ row, url })
      currentUrlChars += url.length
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
