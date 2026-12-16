import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { i18n } from '@/locales'
import Data from '@/store/modules/data'
import { installTransport, ok, fail, type TestTransport } from '@/clients/testTransport'
import { saveOutbound } from './save'

const { pushSuccess, pushError } = vi.hoisted(() => ({
  pushSuccess: vi.fn(),
  pushError: vi.fn(),
}))
vi.mock('notivue', () => ({ push: { success: pushSuccess, error: pushError } }))

let transport: TestTransport

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  pushSuccess.mockClear()
  pushError.mockClear()
  transport = installTransport(() => ok({ saved: true }))
})

afterEach(() => {
  transport.restore()
})

const formOf = (raw: unknown): URLSearchParams => new URLSearchParams(typeof raw === 'string' ? raw : '')

describe('outbound save helper', () => {
  it('opts into the saved acknowledgement, preserves the success toast and never writes the global store', async () => {
    Data().outbounds = [{ id: 9, type: 'direct', tag: 'keep-me' } as never]
    const before = Data().outbounds
    const payload = { id: 0, type: 'socks', tag: 'out-a', server: '203.0.113.1', server_port: 1080, password: 'secret' }
    expect(await saveOutbound('new', payload)).toBe(true)
    const calls = transport.find('POST', 'api/save')
    expect(calls).toHaveLength(1)
    const form = formOf(calls[0].data)
    expect(form.get('object')).toBe('outbounds')
    expect(form.get('action')).toBe('new')
    expect(form.get('response')).toBe('saved')
    expect(JSON.parse(form.get('data') ?? '{}')).toEqual(payload)
    expect(pushSuccess).toHaveBeenCalledTimes(1)
    expect(pushSuccess.mock.calls[0][0]).toMatchObject({ title: 'success', message: 'New Outbound' })
    expect(Data().outbounds).toBe(before)
    expect(Data().outbounds.map(o => o.tag)).toEqual(['keep-me'])
    expect(transport.requests.some(r => r.url === 'api/load' || r.url === 'api/outbounds')).toBe(false)
  })

  it('treats a response without saved:true as unconfirmed and does not retry', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/save') return ok({ outbounds: [{ id: 1, tag: 'full-table-response' }] })
      return ok({})
    })
    expect(await saveOutbound('edit', { id: 1, type: 'socks', tag: 'out-a' })).toBe(false)
    expect(transport.find('POST', 'api/save')).toHaveLength(1)
    expect(pushSuccess).not.toHaveBeenCalled()
  })

  it('reports server failure without success, retry or store mutation', async () => {
    Data().outbounds = [{ id: 1, type: 'socks', tag: 'old' } as never]
    const before = Data().outbounds
    transport.setHandler((req) => {
      if (req.url === 'api/save') return fail('save: outbound tag "dup" is already in use')
      return ok({})
    })
    expect(await saveOutbound('new', { id: 0, type: 'socks', tag: 'dup' })).toBe(false)
    expect(transport.find('POST', 'api/save')).toHaveLength(1)
    expect(pushSuccess).not.toHaveBeenCalled()
    expect(pushError).toHaveBeenCalledTimes(1)
    expect(Data().outbounds).toBe(before)
  })

  it('does not retry a lost response and preserves delete action payload', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/save') return { networkError: true, data: null }
      return ok({})
    })
    expect(await saveOutbound('del', 'out-a')).toBe(false)
    const calls = transport.find('POST', 'api/save')
    expect(calls).toHaveLength(1)
    const form = formOf(calls[0].data)
    expect(form.get('action')).toBe('del')
    expect(form.get('response')).toBe('saved')
    expect(JSON.parse(form.get('data') ?? 'null')).toBe('out-a')
    expect(pushSuccess).not.toHaveBeenCalled()
  })
})
