import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { reactive } from 'vue'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import Data from '@/store/modules/data'
import Tls from './Tls.vue'
import { installTransport, ok, fail, type TestTransport, type TransportReply } from '@/clients/testTransport'
import { push } from 'notivue'
import type { Config } from '@/types/config'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))
vi.mock('vue-router', async (importOriginal) => {
  const actual = await importOriginal<typeof import('vue-router')>()
  return {
    ...actual,
    useRoute: () => ({ query: {} }),
    useRouter: () => ({ currentRoute: { value: { query: {} } }, push: vi.fn() }),
  }
})

let transport: TestTransport
let wrapper: ReturnType<typeof mount> | null = null

const settle = async () => {
  await flushPromises()
  await new Promise(resolve => setTimeout(resolve, 0))
  await flushPromises()
}

const initialProviders = [
  { type: 'acme', tag: 'p-one', domain: ['one.example'], email: 'a@example.com', data_directory: 'acme-one' },
  { type: 'acme', tag: 'p-two', domain: ['two.example'], email: 'a@example.com', data_directory: 'acme-two' },
]

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  vi.mocked(push.error).mockClear()
  vi.mocked(push.success).mockClear()
  transport = installTransport(() => ok({}))
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
  transport.restore()
})

const mountTls = () => {
  wrapper = mount(Tls, {
    global: { plugins: [antd, i18n], stubs: { TlsVue: true, CertProviderVue: true, AppIcon: true, DocLink: true } },
    attachTo: document.body,
  })
  return wrapper
}

const saveButton = (w: ReturnType<typeof mount>) => {
  const button = w.findAll('button').find(item => item.text().trim() === 'Save')
  expect(button).toBeTruthy()
  return button!
}

describe('Tls.vue certificate_providers section draft', () => {
  it('loads the provider section and refreshes the bounded TLS page after a save acknowledgement', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/tls/page') return ok({ items: [], inbounds: [], total: 0 })
      if (req.method === 'GET' && req.url === 'api/config/sections/certificate_providers') {
        return ok({ section: 'certificate_providers', value: initialProviders, version: 'prov-v1' })
      }
      if (req.method === 'POST' && req.url === 'api/config/sections/certificate_providers') {
        const value = (req.data as { value: unknown }).value
        return ok({ section: 'certificate_providers', value, version: 'prov-v2', apply: { state: 'applied', version: '3' } })
      }
      if (req.method === 'POST' && req.url === 'api/save') return ok({ saved: true })
      return ok({})
    })
    const w = mountTls()
    await settle()
    expect(transport.find('GET', 'api/config/sections/certificate_providers')).toHaveLength(1)
    expect(transport.requests.some(r => r.url === 'api/load')).toBe(false)
    const vm = w.vm as unknown as Record<string, any>
    expect(vm.providers).toHaveLength(2)
    expect(saveButton(w).attributes('disabled')).toBeDefined()

    vm.providers[0].tag = 'p-one-edited'
    await settle()
    await saveButton(w).trigger('click')
    await settle()
    const posts = transport.find('POST', 'api/config/sections/certificate_providers')
    expect(posts).toHaveLength(1)
    expect((posts[0].data as { version: string }).version).toBe('prov-v1')
    expect((posts[0].data as { value: any[] }).value).toHaveLength(2)
    expect((posts[0].data as { value: any[] }).value[0].tag).toBe('p-one-edited')
    expect(posts[0].data).not.toHaveProperty('config')
    expect(vm.providersVersion).toBe('prov-v2')
    expect(vm.providerNotice).toBe('Save success · Applied')
    expect(transport.requests.some(r => r.url === 'api/save')).toBe(false)

    await vm.saveModal({ id: 1, name: 'tls-entity', server: {}, client: {} })
    const writes = transport.find('POST', 'api/save')
    expect(writes).toHaveLength(1)
    const form = new URLSearchParams(String(writes[0].data))
    expect(form.get('object')).toBe('tls')
    expect(form.get('action')).toBe('edit')
    expect(form.get('response')).toBe('tlsSaved')
    expect(transport.find('GET', 'api/tls/page')).toHaveLength(2)
  })

  it('keeps provider draft on edit/delete/clone failures and never fakes success', async () => {
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/config/sections/certificate_providers') {
        return ok({ section: 'certificate_providers', value: initialProviders, version: 'prov-v1' })
      }
      if (req.method === 'POST' && req.url === 'api/config/sections/certificate_providers') {
        return fail('config section certificate_providers changed since it was loaded; reload the section and retry', { code: 'CONFIG_SECTION_CONFLICT', field: 'version' })
      }
      return ok({})
    })
    const w = mountTls()
    await settle()
    const vm = w.vm as unknown as Record<string, any>

    vm.providers[0].tag = 'p-edit-fail'
    await settle()
    await saveButton(w).trigger('click')
    await settle()
    expect(vm.providers[0].tag).toBe('p-edit-fail')
    expect(vm.providersVersion).toBe('prov-v1')
    expect(vm.providerError).toContain('changed since it was loaded')
    expect(vi.mocked(push.success)).not.toHaveBeenCalled()
    expect(vi.mocked(push.error)).toHaveBeenCalled()

    await vm.delProvider(0)
    await settle()
    expect(vm.providers).toHaveLength(1)
    expect(vm.providers[0].tag).toBe('p-two')
    expect(vm.providersVersion).toBe('prov-v1')
    expect(vi.mocked(push.success)).not.toHaveBeenCalled()

    await vm.cloneProvider(0)
    await settle()
    expect(vm.providers).toHaveLength(2)
    expect(vm.providers[1].tag).toBe('p-two-copy')
    expect(vm.providersVersion).toBe('prov-v1')
    expect(transport.find('POST', 'api/config/sections/certificate_providers')).toHaveLength(3)
    expect(transport.requests.some(r => r.url === 'api/save')).toBe(false)
    expect(vi.mocked(push.success)).not.toHaveBeenCalled()
  })

  it('preserves in-flight provider edits after the save response', async () => {
    let resolveSave: ((reply: TransportReply) => void) | null = null
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/config/sections/certificate_providers') {
        return ok({ section: 'certificate_providers', value: initialProviders, version: 'prov-v1' })
      }
      if (req.method === 'POST' && req.url === 'api/config/sections/certificate_providers') {
        return new Promise<TransportReply>(resolve => { resolveSave = resolve })
      }
      return ok({})
    })
    const w = mountTls()
    await settle()
    const vm = w.vm as unknown as Record<string, any>
    vm.providers[0].tag = 'p-one-first'
    await settle()
    await saveButton(w).trigger('click')
    for (let i = 0; i < 20 && transport.find('POST', 'api/config/sections/certificate_providers').length === 0; i++) {
      await new Promise(resolve => setTimeout(resolve, 5))
    }
    expect(resolveSave).toBeTruthy()
    vm.providers[0].tag = 'p-one-during'
    await settle()
    resolveSave!(ok({ section: 'certificate_providers', value: [{ ...initialProviders[0], tag: 'p-one-first' }, initialProviders[1]], version: 'prov-v2', apply: { state: 'applied', version: '2' } }))
    await settle()
    expect(vm.providers[0].tag).toBe('p-one-during')
    expect(vm.providersVersion).toBe('prov-v2')
    expect(saveButton(w).attributes('disabled')).toBeUndefined()
  })

  it('does not clear existing config when providers load fails and retries on the same page', async () => {
    const existing = { certificate_providers: initialProviders } as unknown as Config
    Data().setNewData({ config: existing })
    let gets = 0
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/config/sections/certificate_providers') {
        gets++
        if (gets === 1) return fail('providers unavailable')
        return ok({ section: 'certificate_providers', value: [initialProviders[0]], version: 'prov-retry-v1' })
      }
      return ok({})
    })
    const w = mountTls()
    await settle()
    const vm = w.vm as unknown as Record<string, any>
    expect((Data().config as any).certificate_providers).toEqual(initialProviders)
    expect(vm.providerReady).toBe(false)
    expect(vm.providerError).toContain('providers unavailable')
    expect(w.findAll('button').some(item => item.text().trim() === 'Save')).toBe(false)
    vm.showProviderModal(-1)
    expect(vm.providerModal.visible).toBe(false)
    await vm.saveProviderModal(initialProviders[0])
    expect(await vm.saveProviders()).toBe(false)
    expect(transport.find('POST', 'api/config/sections/certificate_providers')).toHaveLength(0)
    expect(transport.requests.some(r => r.url === 'api/save')).toBe(false)
    expect(vi.mocked(push.error)).toHaveBeenCalled()
    const refresh = w.findAll('.tls-section')[1].findAll('button').find(item => item.text().trim() === i18n.global.t('ui.dbAdmin.refresh'))
    expect(refresh).toBeTruthy()
    await refresh!.trigger('click')
    await settle()
    expect(vm.providerReady).toBe(true)
    expect(vm.providersVersion).toBe('prov-retry-v1')
    expect(vm.providers).toHaveLength(1)
    expect(saveButton(w).attributes('disabled')).toBeDefined()
    expect((Data().config as any).certificate_providers).toEqual(initialProviders)
  })

  it('blocks provider editing while the first GET is pending but keeps TLS entity CRUD usable', async () => {
    let resolveLoad: ((reply: TransportReply) => void) | null = null
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/config/sections/certificate_providers') {
        return new Promise<TransportReply>(resolve => { resolveLoad = resolve })
      }
      if (req.method === 'POST' && req.url === 'api/save') return ok({ saved: true })
      return ok({})
    })
    const w = mountTls()
    await settle()
    const vm = w.vm as unknown as Record<string, any>
    expect(vm.providerReady).toBe(false)
    expect(w.findAll('button').some(item => item.text().trim() === 'Save')).toBe(false)
    expect(await vm.saveProviders()).toBe(false)
    vm.showProviderModal(-1)
    expect(vm.providerModal.visible).toBe(false)
    await vm.cloneProvider(0)
    await vm.delProvider(0)
    expect(transport.find('POST', 'api/config/sections/certificate_providers')).toHaveLength(0)
    // TLS entity CRUD stays independently usable while providers are not ready.
    await vm.saveModal({ id: 1, name: 'tls-during-provider-load', server: {}, client: {} })
    expect(transport.find('POST', 'api/save')).toHaveLength(1)
    expect(resolveLoad).toBeTruthy()
    resolveLoad!(ok({ section: 'certificate_providers', value: [initialProviders[0]], version: 'prov-v1' }))
    await settle()
    expect(vm.providerReady).toBe(true)
    expect(vm.providers).toHaveLength(1)
    expect(saveButton(w).attributes('disabled')).toBeDefined()
  })

  it('rejects malformed provider array responses instead of normalizing them to an empty writable draft', async () => {
    const responses: TransportReply[] = [
      ok({ section: 'certificate_providers', value: null, version: 'bad-v1' }),
      ok({ section: 'certificate_providers', value: { tag: 'not-array' }, version: 'bad-v2' }),
      ok({ section: 'certificate_providers', value: [1], version: 'bad-v3' }),
      ok({ section: 'certificate_providers', value: [], version: '   ' }),
      ok({ section: 'certificate_providers', value: [], version: 'good-v1' }),
    ]
    let request = 0
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/config/sections/certificate_providers') {
        return responses[Math.min(request++, responses.length - 1)]
      }
      return ok({})
    })
    const w = mountTls()
    await settle()
    const vm = w.vm as unknown as Record<string, any>
    for (let i = 0; i < 4; i++) {
      expect(vm.providerReady).toBe(false)
      expect(vm.providerError).not.toBe('')
      expect(w.findAll('button').some(item => item.text().trim() === 'Save')).toBe(false)
      expect(await vm.saveProviders()).toBe(false)
      expect(transport.find('POST', 'api/config/sections/certificate_providers')).toHaveLength(0)
      const refresh = w.findAll('.tls-section')[1].findAll('button').find(item => item.text().trim() === i18n.global.t('ui.dbAdmin.refresh'))
      expect(refresh).toBeTruthy()
      await refresh!.trigger('click')
      await settle()
    }
    expect(vm.providerReady).toBe(true)
    expect(vm.providersVersion).toBe('good-v1')
    expect(vm.providers).toEqual([])
    expect(transport.find('POST', 'api/config/sections/certificate_providers')).toHaveLength(0)
  })

  it.each(['reopened', 'edited'])('keeps a %s provider modal open after its pending save returns', async (action) => {
    let resolveSave: ((reply: TransportReply) => void) | null = null
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/config/sections/certificate_providers') {
        return ok({ section: 'certificate_providers', value: [initialProviders[0]], version: 'prov-v1' })
      }
      if (req.method === 'POST' && req.url === 'api/config/sections/certificate_providers') {
        return new Promise<TransportReply>(resolve => { resolveSave = resolve })
      }
      return ok({})
    })
    const w = mountTls()
    await settle()
    const vm = w.vm as unknown as Record<string, any>
    vm.showProviderModal(0)
    expect(vm.providerModal.visible).toBe(true)
    const submitted = reactive({ ...initialProviders[0], tag: 'p-old-save' })
    const oldSave = vm.saveProviderModal(submitted)
    await settle()
    expect(resolveSave).toBeTruthy()
    if (action === 'reopened') {
      vm.closeProviderModal()
      await settle()
      vm.showProviderModal(-1)
    } else {
      submitted.tag = 'p-new-input'
    }
    const index = action === 'reopened' ? -1 : 0
    expect(vm.providerModal.visible).toBe(true)
    expect(vm.providerModal.index).toBe(index)
    resolveSave!(ok({ section: 'certificate_providers', value: [{ ...initialProviders[0], tag: 'p-old-save' }], version: 'prov-v2', apply: { state: 'applied', version: '2' } }))
    await oldSave
    await settle()
    expect(vm.providerModal.visible).toBe(true)
    expect(vm.providerModal.index).toBe(index)
    expect(vm.providers[0].tag).toBe(action === 'edited' ? 'p-new-input' : 'p-old-save')
    expect(vm.providersVersion).toBe('prov-v2')
  })
})
