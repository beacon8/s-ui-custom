import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import Data from '@/store/modules/data'
import Basics from './Basics.vue'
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

const basicsSection = {
  log: { level: 'info' },
  ntp: { enabled: true, server: 'time.example' },
  experimental: { cache_file: { enabled: false } },
  http_clients: [{ tag: 'shared' }],
}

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

const mountBasics = () => {
  wrapper = mount(Basics, {
    global: { plugins: [antd, i18n], stubs: { Dial: true, HttpClientVue: true, DocLink: true, AppIcon: true } },
    attachTo: document.body,
  })
  return wrapper
}

const saveButton = (w: ReturnType<typeof mount>) => {
  const button = w.findAll('button').find(item => item.text().trim() === 'Save')
  expect(button).toBeTruthy()
  return button!
}

describe('Basics.vue owned section draft and atomic patch save', () => {
  it('loads only basics+version, sends only edited keys, and preserves in-flight edits', async () => {
    let resolveSave: ((reply: TransportReply) => void) | null = null
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/config/sections/basics') {
        return ok({ section: 'basics', value: basicsSection, version: 'basics-v1' })
      }
      if (req.method === 'POST' && req.url === 'api/config/sections/basics') {
        return new Promise<TransportReply>(resolve => { resolveSave = resolve })
      }
      return ok({})
    })
    const w = mountBasics()
    await settle()
    expect(transport.find('GET', 'api/config/sections/basics')).toHaveLength(1)
    expect(transport.requests.some(r => r.url === 'api/load')).toBe(false)
    const vm = w.vm as unknown as Record<string, any>
    expect(vm.basicsVersion).toBe('basics-v1')
    expect(saveButton(w).attributes('disabled')).toBeDefined()

    // Polling store replacement must not overwrite the local basics draft.
    Data().setNewData({ config: { ...basicsSection, log: { level: 'polluted' } } as unknown as Config })
    await settle()
    expect(vm.appConfig.log.level).toBe('info')

    vm.appConfig.log.level = 'debug'
    await settle()
    expect(saveButton(w).attributes('disabled')).toBeUndefined()
    await saveButton(w).trigger('click')
    for (let i = 0; i < 20 && transport.find('POST', 'api/config/sections/basics').length === 0; i++) {
      await new Promise(resolve => setTimeout(resolve, 5))
    }
    const posts = transport.find('POST', 'api/config/sections/basics')
    expect(posts).toHaveLength(1)
    expect(posts[0].data).toEqual({ version: 'basics-v1', value: { log: { level: 'debug' } } })
    expect(resolveSave).toBeTruthy()

    // Edit while the save is in flight; response must update baseline/version
    // without clobbering the newer draft edit.
    vm.appConfig.log.output = '/var/log/during-save.log'
    await settle()
    const submittedSaved = { log: { level: 'debug' }, ntp: basicsSection.ntp, experimental: basicsSection.experimental, http_clients: basicsSection.http_clients }
    resolveSave!(ok({ section: 'basics', value: submittedSaved, version: 'basics-v2', apply: { state: 'pending', version: '7' } }))
    await settle()
    expect(vm.appConfig.log.output).toBe('/var/log/during-save.log')
    expect(vm.appConfig.log.level).toBe('debug')
    expect(vm.basicsVersion).toBe('basics-v2')
    expect(vm.saveNotice).toBe('Saved; waiting to apply')
    expect(saveButton(w).attributes('disabled')).toBeUndefined()
    expect(transport.requests.some(r => r.url === 'api/save')).toBe(false)
  })

  it('keeps the draft and old version on conflict, with no fake success or legacy fallback', async () => {
    let saveResponse: TransportReply = fail('config section basics changed since it was loaded; reload the section and retry', { code: 'CONFIG_SECTION_CONFLICT', field: 'version' })
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/config/sections/basics') {
        return ok({ section: 'basics', value: basicsSection, version: 'basics-v1' })
      }
      if (req.method === 'POST' && req.url === 'api/config/sections/basics') return saveResponse
      return ok({})
    })
    const w = mountBasics()
    await settle()
    const vm = w.vm as unknown as Record<string, any>
    vm.appConfig.log.level = 'warn'
    await settle()
    await saveButton(w).trigger('click')
    await settle()
    const posts = transport.find('POST', 'api/config/sections/basics')
    expect(posts).toHaveLength(1)
    expect((posts[0].data as { version: string }).version).toBe('basics-v1')
    expect(vm.appConfig.log.level).toBe('warn')
    expect(vm.basicsVersion).toBe('basics-v1')
    expect(vm.errorMessage).toContain('changed since it was loaded')
    expect(w.text()).toContain('changed since it was loaded')
    expect(vm.saveNotice).toBe('')
    expect(vi.mocked(push.success)).not.toHaveBeenCalled()
    expect(vi.mocked(push.error)).toHaveBeenCalled()
    expect(transport.requests.some(r => r.url === 'api/save')).toBe(false)
  })

  it('does not clear existing config on load failure and allows retry on the same page', async () => {
    const existing = { log: { level: 'error' } } as unknown as Config
    Data().setNewData({ config: existing })
    let gets = 0
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/config/sections/basics') {
        gets++
        if (gets === 1) return fail('section unavailable')
        return ok({ section: 'basics', value: { log: { level: 'warn' } }, version: 'basics-retry-v1' })
      }
      return ok({})
    })
    const w = mountBasics()
    await settle()
    const vm = w.vm as unknown as Record<string, any>
    expect(Data().config).toEqual(existing)
    expect(vm.sectionReady).toBe(false)
    expect(vm.errorMessage).toContain('section unavailable')
    expect(w.find('.ant-collapse').exists()).toBe(false)
    expect(w.findAll('button').some(item => item.text().trim() === 'Save')).toBe(false)
    vm.appConfig.log.level = 'debug'
    await vm.saveConfig()
    expect(transport.find('POST', 'api/config/sections/basics')).toHaveLength(0)
    expect(transport.requests.some(r => r.url === 'api/save')).toBe(false)
    expect(vi.mocked(push.error)).toHaveBeenCalled()

    const refresh = w.findAll('button').find(item => item.text().trim() === i18n.global.t('ui.dbAdmin.refresh'))
    expect(refresh).toBeTruthy()
    await refresh!.trigger('click')
    await settle()
    expect(vm.sectionReady).toBe(true)
    expect(vm.basicsVersion).toBe('basics-retry-v1')
    expect(vm.appConfig.log.level).toBe('warn')
    expect(saveButton(w).attributes('disabled')).toBeDefined()
    expect(Data().config).toEqual(existing)
  })

  it('blocks editing and submission until the initial GET returns, then loads valid data', async () => {
    let resolveLoad: ((reply: TransportReply) => void) | null = null
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/config/sections/basics') {
        return new Promise<TransportReply>(resolve => { resolveLoad = resolve })
      }
      return ok({})
    })
    const w = mountBasics()
    await settle()
    const vm = w.vm as unknown as Record<string, any>
    expect(w.find('.ant-collapse').exists()).toBe(false)
    expect(vm.sectionReady).toBe(false)
    expect(w.findAll('button').some(item => item.text().trim() === 'Save')).toBe(false)
    await vm.saveConfig()
    vm.enableNtp = true
    expect(vm.appConfig.ntp.enabled).toBeUndefined()
    expect(transport.find('POST', 'api/config/sections/basics')).toHaveLength(0)
    expect(resolveLoad).toBeTruthy()
    resolveLoad!(ok({ section: 'basics', value: { log: { level: 'info' } }, version: 'basics-v1' }))
    await settle()
    expect(vm.sectionReady).toBe(true)
    expect(vm.basicsVersion).toBe('basics-v1')
    expect(vm.appConfig.log.level).toBe('info')
    const logPanel = w.findAll('.ant-collapse-header').find(item => item.text().includes(i18n.global.t('basic.log.title')))
    expect(logPanel).toBeTruthy()
    await logPanel!.trigger('click')
    const output = w.get('input:not([type="search"])')
    expect(saveButton(w).attributes('disabled')).toBeDefined()
    await output.setValue('after-load.log')
    expect(vm.appConfig.log.output).toBe('after-load.log')
    expect(saveButton(w).attributes('disabled')).toBeUndefined()
  })

  it('rejects malformed basics responses (missing version or bad shape) without enabling edits, then retries', async () => {
    const responses: TransportReply[] = [
      ok({ section: 'basics', value: { log: { level: 'debug' } }, version: '   ' }),
      ok({ section: 'basics', value: { log: ['not-object'] }, version: 'bad-v1' }),
      ok({ section: 'basics', value: null, version: 'bad-v2' }),
      ok({ section: 'basics', value: { log: { level: 'warn' } }, version: 'good-v1' }),
    ]
    let request = 0
    transport.setHandler((req) => {
      if (req.method === 'GET' && req.url === 'api/config/sections/basics') {
        return responses[Math.min(request++, responses.length - 1)]
      }
      return ok({})
    })
    const w = mountBasics()
    await settle()
    const vm = w.vm as unknown as Record<string, any>
    for (let i = 0; i < 3; i++) {
      expect(vm.sectionReady).toBe(false)
      expect(vm.errorMessage).not.toBe('')
      expect(w.find('.ant-collapse').exists()).toBe(false)
      expect(transport.find('POST', 'api/config/sections/basics')).toHaveLength(0)
      const refresh = w.findAll('button').find(item => item.text().trim() === i18n.global.t('ui.dbAdmin.refresh'))
      expect(refresh).toBeTruthy()
      await refresh!.trigger('click')
      await settle()
    }
    expect(vm.sectionReady).toBe(true)
    expect(vm.basicsVersion).toBe('good-v1')
    expect(vm.appConfig.log.level).toBe('warn')
    expect(transport.find('POST', 'api/config/sections/basics')).toHaveLength(0)
  })
})
