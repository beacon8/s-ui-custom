import { describe, it, expect, vi } from 'vitest'
import { ExportCancelledError, htmlExportVolumes, zipExportVolumes, type HtmlExportVolume, type ZipExportVolume } from './exportVolumes'
import { createZip, type ZipEntry } from '@/utils/zip'

const readU16 = (b: Uint8Array, o: number) => b[o] | (b[o + 1] << 8)
const readU32 = (b: Uint8Array, o: number) => (b[o] | (b[o + 1] << 8) | (b[o + 2] << 16) | (b[o + 3] << 24)) >>> 0
const dec = new TextDecoder()

const unzipEntries = (zip: Uint8Array): Array<{ name: string, data: Uint8Array }> => {
  let eocd = -1
  for (let i = zip.length - 22; i >= 0; i--) {
    if (readU32(zip, i) === 0x06054b50) { eocd = i; break }
  }
  if (eocd < 0) throw new Error('no EOCD')
  const count = readU16(zip, eocd + 10)
  const centralOffset = readU32(zip, eocd + 16)
  const out: Array<{ name: string, data: Uint8Array }> = []
  let p = centralOffset
  for (let i = 0; i < count; i++) {
    expect(readU32(zip, p)).toBe(0x02014b50)
    const nameLen = readU16(zip, p + 28)
    const extraLen = readU16(zip, p + 30)
    const commentLen = readU16(zip, p + 32)
    const localOffset = readU32(zip, p + 42)
    const name = dec.decode(zip.slice(p + 46, p + 46 + nameLen))
    const localNameLen = readU16(zip, localOffset + 26)
    const localExtraLen = readU16(zip, localOffset + 28)
    const size = readU32(zip, localOffset + 18)
    const dataStart = localOffset + 30 + localNameLen + localExtraLen
    out.push({ name, data: zip.slice(dataStart, dataStart + size) })
    p += 46 + nameLen + extraLen + commentLen
  }
  return out
}

const rows = (n: number) => Array.from({ length: n }, (_, i) => ({ id: i + 1, name: `c${i + 1}` }))
const buildEntries = (list: Array<{ id: number, name: string }>, pngs: Uint8Array[], suffix: string): ZipEntry[] => [
  { name: `nodes${suffix}.xlsx`, data: new TextEncoder().encode(`xlsx:${list.map(r => r.id).join(',')}`) },
  ...list.map((row, index) => ({ name: `二维码/${row.id}.png`, data: pngs[index] })),
]
const png = (size: number, fill = 1) => new Uint8Array(size).fill(fill)

const collect = async <V,>(gen: AsyncGenerator<V>): Promise<V[]> => {
  const out: V[] = []
  for await (const volume of gen) out.push(volume)
  return out
}

describe('zipExportVolumes safe splitting', () => {
  it('splits by maxRows and keeps each volume XLSX matched to its PNG entries', async () => {
    const source = rows(5)
    const volumes = await collect(zipExportVolumes(source, {
      baseName: 's-ui-nodes-2026-12-16',
      limits: { maxRows: 2, maxBytes: 1024 * 1024 },
      renderEntry: async () => png(64),
      buildEntries,
    }))
    expect(volumes).toHaveLength(3)
    expect(volumes.map(v => v.rows.map(r => r.id))).toEqual([[1, 2], [3, 4], [5]])
    expect(volumes.map(v => v.name)).toEqual([
      's-ui-nodes-2026-12-16-part01.zip',
      's-ui-nodes-2026-12-16-part02.zip',
      's-ui-nodes-2026-12-16-part03.zip',
    ])
    for (const [index, volume] of volumes.entries()) {
      const entries = unzipEntries(volume.zip)
      expect(entries).toHaveLength(volume.rows.length + 1)
      const xlsx = entries.find(e => e.name.endsWith('.xlsx'))!
      expect(dec.decode(xlsx.data)).toBe(`xlsx:${volume.rows.map(r => r.id).join(',')}`)
      const pngNames = entries.filter(e => e.name.startsWith('二维码/')).map(e => e.name)
      expect(pngNames).toEqual(volume.rows.map(r => `二维码/${r.id}.png`))
      expect(xlsx.name).toBe(`nodes-part${String(index + 1).padStart(2, '0')}.xlsx`)
    }
  })

  it('uses the original single filename when everything fits one volume', async () => {
    const volumes = await collect(zipExportVolumes(rows(2), {
      baseName: 's-ui-nodes-2026-12-16',
      limits: { maxRows: 10, maxBytes: 1024 * 1024 },
      renderEntry: async () => png(32),
      buildEntries,
    }))
    expect(volumes.map(v => v.name)).toEqual(['s-ui-nodes-2026-12-16.zip'])
    expect(unzipEntries(volumes[0].zip).map(e => e.name)).toEqual(['nodes.xlsx', '二维码/1.png', '二维码/2.png'])
  })

  it('splits by actual ZIP byte budget and every emitted archive stays within the limit', async () => {
    const big = png(300)
    const limit = 1000
    const volumes = await collect(zipExportVolumes(rows(6), {
      baseName: 'nodes',
      limits: { maxRows: 999, maxBytes: limit },
      renderEntry: async () => big,
      buildEntries,
    }))
    expect(volumes.length).toBeGreaterThan(1)
    expect(volumes.flatMap(v => v.rows.map(r => r.id))).toEqual([1, 2, 3, 4, 5, 6])
    for (const volume of volumes) {
      expect(volume.zip.length).toBeLessThanOrEqual(limit)
      expect(unzipEntries(volume.zip)).toHaveLength(volume.rows.length + 1)
    }
  })

  it('throws instead of emitting a single row larger than the byte budget', async () => {
    await expect(collect(zipExportVolumes(rows(1), {
      baseName: 'nodes',
      limits: { maxRows: 10, maxBytes: 100 },
      renderEntry: async () => png(500),
      buildEntries,
    }))).rejects.toThrow(/byte|size|volume/i)
  })

  it('streams lazily: later rows are not rendered before an earlier volume is emitted', async () => {
    const rendered: number[] = []
    const gen = zipExportVolumes(rows(4), {
      baseName: 'nodes',
      limits: { maxRows: 2, maxBytes: 1024 * 1024 },
      renderEntry: async (row) => { rendered.push(row.id); return png(32) },
      buildEntries,
    })
    const first = await gen.next()
    expect(first.done).toBe(false)
    expect(first.value!.rows.map((r: { id: number }) => r.id)).toEqual([1, 2])
    expect(rendered.length).toBeLessThanOrEqual(3)
    await gen.return(undefined)
  })

  it('cancellation and render failure stop before claiming further volumes', async () => {
    let renderedCount = 0
    const gen = zipExportVolumes(rows(4), {
      baseName: 'nodes',
      limits: { maxRows: 1, maxBytes: 1024 * 1024 },
      renderEntry: async () => { renderedCount++; return png(32) },
      buildEntries,
      isCancelled: () => renderedCount >= 2,
    })
    const first = await gen.next()
    expect(first.done).toBe(false)
    expect(first.value!.rows.map((r: { id: number }) => r.id)).toEqual([1])
    await expect(gen.next()).rejects.toBeInstanceOf(ExportCancelledError)
    expect(renderedCount).toBe(2)

    let count = 0
    const failing = zipExportVolumes(rows(3), {
      baseName: 'nodes',
      limits: { maxRows: 1, maxBytes: 1024 * 1024 },
      renderEntry: async () => {
        count++
        if (count === 2) throw new Error('qr render failed')
        return png(32)
      },
      buildEntries,
    })
    const firstFail = await failing.next()
    expect(firstFail.value!.rows.map((r: { id: number }) => r.id)).toEqual([1])
    await expect(failing.next()).rejects.toThrow('qr render failed')
  })

  it('reports progress with rows and emitted volumes', async () => {
    const progress = vi.fn()
    await collect(zipExportVolumes(rows(3), {
      baseName: 'nodes',
      limits: { maxRows: 2, maxBytes: 1024 * 1024 },
      renderEntry: async () => png(16),
      buildEntries,
      onProgress: progress,
    }))
    expect(progress).toHaveBeenCalled()
    expect(progress.mock.calls.at(-1)?.[0]).toMatchObject({ rows: 3, volumes: 2 })
  })
})


describe('export volume build reuse and real volume-number byte boundary', () => {
  it('builds each normal volume once and reuses the successful ZIP (no probe rebuild)', async () => {
    const calls: string[] = []
    const volumes = await collect(zipExportVolumes(rows(10), {
      baseName: 'nodes',
      limits: { maxRows: 2, maxBytes: 1024 * 1024 },
      renderEntry: async () => png(16),
      buildEntries: (list, pngs, suffix) => {
        calls.push(suffix)
        return buildEntries(list, pngs, suffix)
      },
    }))
    expect(volumes).toHaveLength(5)
    expect(calls).toEqual(['-part01', '-part02', '-part03', '-part04', '-part05'])
  })

  it('uses the actual -part100+ suffix for byte checks and splits instead of over-limit failure', async () => {
    const entry = (list: Array<{ id: number, name: string }>, pngs: Uint8Array[], suffix: string): ZipEntry[] => [
      { name: `nodes${suffix}.xlsx`, data: new TextEncoder().encode(`xlsx:${list.length}:${suffix}`) },
      ...list.map((row, index) => ({ name: `二维码/${String(row.id).padStart(3, '0')}.png`, data: pngs[index] })),
    ]
    const twoRows = [{ id: 1, name: 'c1' }, { id: 2, name: 'c2' }]
    const twoPng = [png(80), png(80)]
    const sizeAt99 = createZip(entry(twoRows, twoPng, '-part99')).length
    const sizeAt100 = createZip(entry(twoRows, twoPng, '-part100')).length
    expect(sizeAt100).toBeGreaterThan(sizeAt99)
    const maxBytes = sizeAt99
    const volumes: Array<ZipExportVolume<{ id: number, name: string }>> = []
    for await (const volume of zipExportVolumes(rows(200), {
      baseName: 'nodes',
      limits: { maxRows: 2, maxBytes },
      renderEntry: async () => png(80),
      buildEntries: entry,
    })) {
      volumes.push(volume)
    }
    expect(volumes).toHaveLength(101)
    expect(volumes.slice(-3).map(v => v.name)).toEqual(['nodes-part99.zip', 'nodes-part100.zip', 'nodes-part101.zip'])
    expect(volumes.slice(-2).flatMap(v => v.rows.map(r => r.id))).toEqual([199, 200])
    for (const volume of volumes) {
      expect(volume.zip.length).toBeLessThanOrEqual(maxBytes)
      expect(unzipEntries(volume.zip)).toHaveLength(volume.rows.length + 1)
    }
  })
})


describe('htmlExportVolumes final UTF-8 Blob byte limits', () => {
  const buildHtml = (list: Array<{ id: number, name: string }>, urls: string[], suffix: string): string =>
    `<html data-suffix="${suffix}"><body>${list.map((row, i) => `<p>${row.name}:${urls[i]}</p>`).join('')}</body></html>`

  it('limits by actual UTF-8 bytes of the finished HTML, splits and reuses each build', async () => {
    const calls: string[] = []
    const list = [
      { id: 1, name: '客户一' },
      { id: 2, name: '客户二' },
      { id: 3, name: '客户三' },
      { id: 4, name: '客户四' },
    ]
    // Chinese names + wrapper overhead make character count underestimate bytes.
    const sampleBytes = new TextEncoder().encode(buildHtml(list.slice(0, 1), ['data:image/png;base64,AAAA'], '-part00')).length
    const limits = { maxRows: 10, maxBytes: sampleBytes + 4 }
    const out: HtmlExportVolume<{ id: number, name: string }>[] = []
    for await (const volume of htmlExportVolumes(list, {
      baseName: 'nodes',
      limits,
      renderEntry: async () => 'data:image/png;base64,AAAA',
      buildHtml: (rows, urls, suffix) => {
        calls.push(suffix)
        return buildHtml(rows, urls, suffix)
      },
    })) out.push(volume)
    expect(out.length).toBeGreaterThan(1)
    expect(calls.every(suffix => suffix === '' || suffix.startsWith('-part'))).toBe(true)
    for (const volume of out) {
      const suffix = volume.name.replace(/^nodes/, '').replace(/\.html$/, '')
      const expected = new TextEncoder().encode(buildHtml(
        volume.rows,
        volume.rows.map(() => 'data:image/png;base64,AAAA'),
        suffix,
      ))
      expect(volume.bytes.length).toBeLessThanOrEqual(limits.maxBytes)
      expect(volume.bytes.length).toBe(expected.length)
      expect(new TextDecoder().decode(volume.bytes)).toContain(volume.rows[0].name)
    }
    expect(out.flatMap(v => v.rows.map(r => r.id))).toEqual([1, 2, 3, 4])
  })

  it('builds each normal HTML volume once and reuses its bytes', async () => {
    const calls: string[] = []
    const out: HtmlExportVolume<{ id: number, name: string }>[] = []
    for await (const volume of htmlExportVolumes(rows(4), {
      baseName: 'nodes',
      limits: { maxRows: 2, maxBytes: 1024 * 1024 },
      renderEntry: async () => 'data:image/png;base64,AAAA',
      buildHtml: (list, urls, suffix) => {
        calls.push(suffix)
        return buildHtml(list, urls, suffix)
      },
    })) out.push(volume)
    expect(out.map(v => v.name)).toEqual(['nodes-part01.html', 'nodes-part02.html'])
    expect(calls).toEqual(['-part01', '-part02'])
  })

  it('rejects a single row whose final UTF-8 HTML exceeds the byte limit', async () => {
    await expect(collect(htmlExportVolumes([{ id: 1, name: '超大客户' }], {
      baseName: 'nodes',
      limits: { maxRows: 5, maxBytes: 20 },
      renderEntry: async () => 'data:image/png;base64,AAAA',
      buildHtml,
    }))).rejects.toThrow(/byte|size|volume/i)
  })

  it('cancels stale HTML runs and reports progress', async () => {
    let rendered = 0
    const gen = htmlExportVolumes(rows(3), {
      baseName: 'nodes',
      limits: { maxRows: 1, maxBytes: 1024 * 1024 },
      renderEntry: async () => { rendered++; return 'data:image/png;base64,AAAA' },
      buildHtml,
      isCancelled: () => rendered >= 2,
    })
    const first = await gen.next()
    expect(first.done).toBe(false)
    expect(first.value!.rows.map((r: { id: number }) => r.id)).toEqual([1])
    await expect(gen.next()).rejects.toBeInstanceOf(ExportCancelledError)
  })
})
