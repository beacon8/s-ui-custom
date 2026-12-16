import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { installTransport, ok, type TestTransport, type TransportReply, type RecordedRequest } from '@/clients/testTransport'
import { setAuthenticated, clearAuthenticated } from '@/plugins/auth'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import router from '@/router'
import { registerLegacyPollRoute } from '@/router/legacyPollFixture'
import Rules from './Rules.vue'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

const routeSection = () => ok({
  section: 'route',
  version: 'r1',
  value: {
    final: 'direct',
    rules: [
      { action: 'route', outbound: 'manual-one', domain_suffix: ['one.example'] },
      { action: 'route', outbound: 'manual-two', domain_suffix: ['two.example'] },
    ],
    rule_set: [],
  },
})

const managedRow = (clientId: number, clientName: string, outboundId: number, outboundTag: string, effective = true) => ({
  clientId,
  clientName,
  outboundId,
  outboundTag,
  binding: true,
  effective,
  ruleIndex: effective ? clientId + 2 : 0,
  rule: { auth_user: [clientName], action: 'route', outbound: outboundTag },
})

const managedPage = (items: ReturnType<typeof managedRow>[], total = items.length, page = 1, pageSize = 10) =>
  ok({ items, total, page, pageSize, effectiveAvailable: true })

let transport: TestTransport
let wrapper: VueWrapper | undefined
let removeLegacyRoute: () => void

const settle = async () => {
  await flushPromises()
  await new Promise(resolve => setTimeout(resolve, 0))
  await flushPromises()
}

const openRules = async () => {
  await router.push('/rules')
  wrapper = mount(Rules, { global: { plugins: [antd, i18n, router], stubs: { DocLink: true, AppIcon: true } } })
  await settle()
  return wrapper.vm as unknown as Record<string, any>
}

const managedRequests = () => transport.find('GET', 'api/config/managed-route-rules')

beforeEach(() => {
  removeLegacyRoute = registerLegacyPollRoute(router)
  localStorage.clear()
  setActivePinia(createPinia())
  i18n.global.locale.value = 'en'
  setAuthenticated()
  transport = installTransport((req: RecordedRequest) => {
    if (req.url === 'api/clients/bootstrap') return ok({ revision: 'r', maintenance: false })
    if (req.url === 'api/config/sections/route' && req.method === 'GET') return routeSection()
    if (req.url === 'api/config/sections/route' && req.method === 'POST') {
      const data = req.data as { value: { rules: Array<{ outbound?: string }> } }
      return ok({ section: 'route', value: data.value, version: 'r2', apply: { state: 'applied' } })
    }
    if (req.url === 'api/config/managed-route-rules') {
      return managedPage([managedRow(1, 'alice', 11, 'socks-a'), managedRow(2, 'bob', 12, 'socks-b')])
    }
    return ok({})
  })
})

afterEach(async () => {
  wrapper?.unmount()
  wrapper = undefined
  clearAuthenticated()
  await router.push('/login')
  removeLegacyRoute()
  transport.restore()
  vi.unstubAllGlobals()
})

describe('Rules managed route rules', () => {
  it('shows managed rules read-only with binding and effective badges next to manual rules', async () => {
    await openRules()
    const section = wrapper!.get('[data-testid="managed-rules"]')
    const text = section.text()
    expect(text).toContain(i18n.global.t('rule.managed.title'))
    expect(text).toContain(i18n.global.t('rule.managed.badge'))
    expect(text).toContain('alice')
    expect(text).toContain('socks-a')
    expect(text).toContain('bob')
    expect(text).toContain('socks-b')
    expect(text).toContain(i18n.global.t('rule.managed.bound'))
    expect(text).toContain(i18n.global.t('rule.managed.effectiveOn'))
    expect(text).not.toContain(i18n.global.t('rule.managed.effectiveOff'))
    // Managed rows are not draggable and expose no edit/delete/move controls.
    expect(section.findAll('tr[draggable="true"]')).toHaveLength(0)
    expect(section.findAll('button[aria-label]')).toHaveLength(0)
    // Manual rules stay editable and ordered.
    const vm = wrapper!.vm as unknown as Record<string, any>
    expect(vm.rules.map((rule: { outbound?: string }) => rule.outbound)).toEqual(['manual-one', 'manual-two'])
    expect(wrapper!.text()).toContain('manual-one')
  })

  it('searches server-side, paginates with pageSize and refreshes rebound/deleted rows', async () => {
    await openRules()
    expect(managedRequests()).toHaveLength(1)
    expect(managedRequests()[0].params).toMatchObject({ page: 1, pageSize: 10 })

    const vm = wrapper!.vm as unknown as Record<string, any>
    vm.managedSearch = 'alice'
    await new Promise(resolve => setTimeout(resolve, 280))
    await settle()
    expect(managedRequests().at(-1)?.params).toMatchObject({ q: 'alice', page: 1, pageSize: 10 })

    vm.onManagedTableChange({ current: 2, pageSize: 1 })
    await settle()
    expect(managedRequests().at(-1)?.params).toMatchObject({ q: 'alice', page: 1, pageSize: 1 })

    vm.onManagedTableChange({ current: 2, pageSize: 1 })
    await settle()
    expect(managedRequests().at(-1)?.params).toMatchObject({ q: 'alice', page: 2, pageSize: 1 })

    vm.onManagedTableChange({ current: 2, pageSize: 20 })
    await settle()
    expect(managedRequests().at(-1)?.params).toMatchObject({ q: 'alice', page: 1, pageSize: 20 })

    transport.setHandler((req: RecordedRequest) => {
      if (req.url === 'api/clients/bootstrap') return ok({ revision: 'r', maintenance: false })
      if (req.url === 'api/config/sections/route') return routeSection()
      if (req.url === 'api/config/managed-route-rules') {
        return managedPage([managedRow(1, 'alice', 13, 'socks-c')], 1, 1, 20)
      }
      return ok({})
    })
    await wrapper!.get('[data-testid="managed-rules-refresh"]').trigger('click')
    await settle()
    expect(managedRequests().at(-1)?.params).toMatchObject({ q: 'alice', page: 1, pageSize: 20 })
    expect(wrapper!.get('[data-testid="managed-rules"]').text()).toContain('socks-c')
    expect(wrapper!.get('[data-testid="managed-rules"]').text()).not.toContain('socks-b')
  })

  it('keeps manual editing order and saves without mixing in managed rules', async () => {
    const vm = await openRules() as unknown as Record<string, any>
    vm.moveRule(1, -1)
    await settle()
    expect(vm.rules.map((rule: { outbound?: string }) => rule.outbound)).toEqual(['manual-two', 'manual-one'])

    vm.showRuleModal(0)
    await settle()
    vm.saveRuleModal({ action: 'route', outbound: 'manual-edit', domain_suffix: ['edit.example'] })
    await settle()
    expect(vm.rules.map((rule: { outbound?: string }) => rule.outbound)).toEqual(['manual-edit', 'manual-one'])

    let resolveSave: ((reply: TransportReply) => void) | undefined
    transport.setHandler((req: RecordedRequest) => {
      if (req.method === 'POST' && req.url === 'api/config/sections/route') {
        return new Promise<TransportReply>(resolve => { resolveSave = resolve })
      }
      if (req.url === 'api/config/managed-route-rules') {
        return managedPage([managedRow(1, 'alice', 11, 'socks-a')])
      }
      return routeSection()
    })
    const saving = vm.saveConfig()
    await settle()
    expect(transport.find('POST', 'api/config/sections/route')).toHaveLength(1)
    const saved = transport.find('POST', 'api/config/sections/route')[0].data as { value: { rules: Array<Record<string, unknown>> } }
    expect(saved.value.rules.map(rule => rule.outbound)).toEqual(['manual-edit', 'manual-one'])
    expect(saved.value.rules.every(rule => !('auth_user' in rule))).toBe(true)
    resolveSave!(ok({ section: 'route', value: saved.value, version: 'r2', apply: { state: 'applied' } }))
    await saving
    await settle()
    // Managed view is still a separate read-only query, not part of manual rows.
    expect(vm.rules.map((rule: { outbound?: string }) => rule.outbound)).toEqual(['manual-edit', 'manual-one'])
  })
})
