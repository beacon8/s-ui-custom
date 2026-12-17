import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { fail, installTransport, ok, type TestTransport, type TransportReply, type RecordedRequest } from '@/clients/testTransport'
import { setAuthenticated, clearAuthenticated } from '@/plugins/auth'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import router from '@/router'
import { registerLegacyPollRoute } from '@/router/legacyPollFixture'
import Rules from './Rules.vue'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

const routeSection = (rules: Array<Record<string, unknown>> = [
  { action: 'route', outbound: 'manual-one', domain_suffix: ['one.example'] },
  { action: 'route', outbound: 'manual-two', domain_suffix: ['two.example'] },
]) => ok({
  section: 'route',
  version: 'r1',
  value: {
    final: 'direct',
    rules,
    rule_set: [],
  },
})

const managedRow = (clientId: number, clientName: string, outboundId: number, outboundTag: string) => ({
  clientId,
  clientName,
  outboundId,
  outboundTag,
  binding: true,
})

const managedPage = (items: ReturnType<typeof managedRow>[], total = items.length, page = 1, pageSize = 10) =>
  ok({ items, total, page, pageSize })

const usRows = (count: number) => Array.from({ length: count }, (_, index) => {
  const id = String(index + 1).padStart(3, '0')
  return managedRow(index + 1, `US-${id}`, 100 + index, `out-US-${id}`)
})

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
const ruleRows = () => wrapper!.findAll('tbody tr.ant-table-row')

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

describe('Rules generated managed route rows', () => {
  it('shows six generated route rows after sniff/hijack-dns in the shared rules table with count 8', async () => {
    transport.setHandler((req: RecordedRequest) => {
      if (req.url === 'api/clients/bootstrap') return ok({ revision: 'r', maintenance: false })
      if (req.url === 'api/config/sections/route') return routeSection([{ action: 'sniff' }, { action: 'hijack-dns' }])
      if (req.url === 'api/config/managed-route-rules') return managedPage(usRows(6))
      return ok({})
    })
    await openRules()
    expect(wrapper!.find('[data-testid="managed-rules"]').exists()).toBe(false)
    expect(wrapper!.find('.rules-tab.active').text()).toContain('Rules (8)')
    expect(wrapper!.get('.rules-search-count').text()).toBe('8 / 8')
    expect(managedRequests()).toHaveLength(1)
    expect(managedRequests()[0].params).toMatchObject({ page: 1, pageSize: 10 })

    const rows = ruleRows()
    expect(rows).toHaveLength(8)
    expect(rows.map(row => row.text())).toEqual([
      expect.stringContaining('sniff'),
      expect.stringContaining('hijack-dns'),
      expect.stringMatching(/route.*out-US-001.*Clients: US-001/),
      expect.stringMatching(/route.*out-US-002.*Clients: US-002/),
      expect.stringMatching(/route.*out-US-003.*Clients: US-003/),
      expect.stringMatching(/route.*out-US-004.*Clients: US-004/),
      expect.stringMatching(/route.*out-US-005.*Clients: US-005/),
      expect.stringMatching(/route.*out-US-006.*Clients: US-006/),
    ])
    expect(rows[0].attributes('draggable')).toBe('true')
    expect(rows[1].attributes('draggable')).toBe('true')
    for (const row of rows.slice(2)) {
      expect(row.attributes('draggable')).toBeUndefined()
      expect(row.attributes('data-managed-row')).toBeTruthy()
      expect(row.findAll('button').length).toBe(4)
      expect(row.text()).not.toContain(i18n.global.t('rule.managed.badge'))
    }
    rows.slice(0, 2).forEach(row => {
      expect(row.findAll('button').length).toBe(4)
    })
    // Manual editing state remains manual-only.
    const vm = wrapper!.vm as unknown as Record<string, any>
    expect(vm.rules.map((rule: { action?: string }) => rule.action)).toEqual(['sniff', 'hijack-dns'])
  })

  it('searches clients/outbounds server-side and pages the shared table without loading all managed pages', async () => {
    const all = usRows(25)
    transport.setHandler((req: RecordedRequest) => {
      if (req.url === 'api/clients/bootstrap') return ok({ revision: 'r', maintenance: false })
      if (req.url === 'api/config/sections/route') return routeSection([{ action: 'sniff' }, { action: 'hijack-dns' }])
      if (req.url === 'api/config/managed-route-rules') {
        const q = String(req.params.q ?? '').trim().toLowerCase()
        const matched = q
          ? all.filter(row => row.clientName.toLowerCase().includes(q) || row.outboundTag.toLowerCase().includes(q))
          : all
        const pageSize = Number(req.params.pageSize ?? 10)
        const page = Number(req.params.page ?? 1)
        return managedPage(matched.slice((page - 1) * pageSize, page * pageSize), matched.length, page, pageSize)
      }
      return ok({})
    })
    const vm = await openRules()
    expect(managedRequests()).toHaveLength(1)
    expect(managedRequests()[0].params).toMatchObject({ page: 1, pageSize: 10 })
    expect(wrapper!.get('.rules-tab.active').text()).toContain('Rules (27)')
    expect(wrapper!.get('.rules-search-count').text()).toBe('27 / 27')
    expect(ruleRows()).toHaveLength(10)
    expect(ruleRows()[0].text()).toContain('sniff')
    expect(ruleRows()[2].text()).toContain('US-001')
    expect(ruleRows()[9].text()).toContain('US-008')

    vm.onRuleTableChange({ current: 2, pageSize: 10 })
    await settle()
    expect(managedRequests().map(req => req.params.page)).toEqual([1, 2])
    expect(managedRequests().every(req => !('cursor' in req.params) && req.params.q === undefined)).toBe(true)
    expect(ruleRows()).toHaveLength(10)
    expect(ruleRows()[0].text()).toContain('US-009')
    expect(ruleRows()[9].text()).toContain('US-018')

    vm.managedSearch = 'out-US-025'
    await new Promise(resolve => setTimeout(resolve, 280))
    await settle()
    expect(managedRequests().at(-1)?.params).toMatchObject({ q: 'out-US-025', page: 1, pageSize: 10 })
    expect(ruleRows()).toHaveLength(1)
    expect(ruleRows()[0].text()).toContain('US-025')
    expect(ruleRows()[0].text()).toContain('out-US-025')
    expect(wrapper!.get('.rules-search-count').text()).toBe('1 / 27')

    vm.search = ''
    await new Promise(resolve => setTimeout(resolve, 280))
    await settle()
    expect(managedRequests().at(-1)?.params).toMatchObject({ page: 1, pageSize: 10 })
    expect(managedRequests().at(-1)?.params.q).toBeUndefined()
    expect(ruleRows()).toHaveLength(10)
    expect(ruleRows()[0].text()).toContain('sniff')
    expect(ruleRows()[2].text()).toContain('US-001')

    vm.onRuleTableChange({ current: 3, pageSize: 20 })
    await settle()
    expect(managedRequests().at(-1)?.params).toMatchObject({ page: 1, pageSize: 20 })
    const pages = managedRequests().map(req => `${req.params.page}/${req.params.pageSize}`)
    expect(pages).not.toContain('3/10')
    expect(managedRequests().some(req => Number(req.params.page) > 2 && Number(req.params.pageSize) === 10)).toBe(false)
  })

  it('keeps manual editing order and saves without mixing in generated rules', async () => {
    const vm = await openRules() as unknown as Record<string, any>
    vm.moveRule(1, -1)
    await settle()
    expect(vm.rules.map((rule: { outbound?: string }) => rule.outbound)).toEqual(['manual-two', 'manual-one'])

    vm.showRuleModal(0)
    await settle()
    vm.saveRuleModal({ action: 'route', outbound: 'manual-edit', domain_suffix: ['edit.example'] })
    await settle()
    expect(vm.rules.map((rule: { outbound?: string }) => rule.outbound)).toEqual(['manual-edit', 'manual-one'])
    expect(ruleRows().some(row => row.text().includes('manual-edit'))).toBe(true)

    let resolveSave: ((reply: TransportReply) => void) | undefined
    transport.setHandler((req: RecordedRequest) => {
      if (req.method === 'POST' && req.url === 'api/config/sections/route') {
        return new Promise<TransportReply>(resolve => { resolveSave = resolve })
      }
      if (req.url === 'api/config/managed-route-rules') {
        return managedPage([managedRow(1, 'alice', 11, 'socks-a')])
      }
      if (req.url === 'api/config/sections/route') return routeSection()
      if (req.url === 'api/clients/bootstrap') return ok({ revision: 'r', maintenance: false })
      return ok({})
    })
    const saving = vm.saveConfig()
    await settle()
    expect(transport.find('POST', 'api/config/sections/route')).toHaveLength(1)
    const saved = transport.find('POST', 'api/config/sections/route')[0].data as { value: { rules: Array<Record<string, unknown>> } }
    expect(saved.value.rules.map(rule => rule.outbound)).toEqual(['manual-edit', 'manual-one'])
    expect(saved.value.rules.every(rule => !('auth_user' in rule))).toBe(true)
    expect(saved.value.rules.some(rule => String(rule.outbound).startsWith('socks-'))).toBe(false)
    resolveSave!(ok({ section: 'route', value: saved.value, version: 'r2', apply: { state: 'applied' } }))
    await saving
    await settle()
    expect(vm.rules.map((rule: { outbound?: string }) => rule.outbound)).toEqual(['manual-edit', 'manual-one'])
    expect(ruleRows().some(row => row.attributes('data-managed-row'))).toBe(true)
    expect(ruleRows().filter(row => row.attributes('draggable') === 'true')).toHaveLength(2)
  })

  it('edits, reorders and deletes imported route rows and persists them like manual rules', async () => {
    let manualRules: Array<Record<string, unknown>> = [
      { action: 'sniff' },
      { action: 'hijack-dns' },
      { action: 'route', outbound: 'manual-one', domain_suffix: ['one.example'] },
      { action: 'route', outbound: 'manual-two', domain_suffix: ['two.example'] },
    ]
    let managed = usRows(6)
    let version = 1
    transport.setHandler((req: RecordedRequest) => {
      if (req.url === 'api/clients/bootstrap') return ok({ revision: 'r', maintenance: false })
      if (req.url === 'api/config/sections/route' && req.method === 'GET') {
        return ok({ section: 'route', version: `r${version}`, value: { final: 'direct', rules: manualRules, rule_set: [] } })
      }
      if (req.url === 'api/config/sections/route' && req.method === 'POST') {
        const data = req.data as { value: { rules: Array<Record<string, unknown>> }, removedBindingClientIds?: number[] }
        manualRules = data.value.rules
        const removed = new Set(data.removedBindingClientIds ?? [])
        managed = managed.filter(row => !removed.has(row.clientId))
        version++
        return ok({ section: 'route', version: `r${version}`, value: { final: 'direct', rules: manualRules, rule_set: [] }, apply: { state: 'applied' } })
      }
      if (req.url === 'api/config/managed-route-rules') return managedPage(managed)
      return ok({})
    })
    const vm = await openRules()
    expect(ruleRows()).toHaveLength(10)
    const byText = (needle: string) => wrapper!.findAll('tbody tr.ant-table-row').find(row => row.text().includes(needle))!
    const rowRecord = (needle: string) => vm.displayedRuleRows.find((row: Record<string, unknown>) => {
      const users = Array.isArray(row.auth_user) ? row.auth_user.join(',') : row.auth_user
      return String(users ?? '').includes(needle) || String(row.outbound ?? '').includes(needle)
    })

    // Cancel leaves the managed row unchanged and does not create pending edits.
    vm.showManagedRuleModal(rowRecord('out-US-001'))
    await settle()
    vm.closeRuleModal()
    await settle()
    expect(vm.managedEdits).toEqual({})
    expect(vm.managedRemoved).toEqual({})
    expect(byText('out-US-001').text()).toContain('US-001')

    // Edit match condition and outbound.
    vm.showManagedRuleModal(rowRecord('out-US-001'))
    await settle()
    vm.saveRuleModal({ auth_user: ['US-001'], domain_suffix: ['edited.example'], action: 'route', outbound: 'out-edit' })
    await settle()
    expect(byText('US-001').text()).toContain('edited.example')
    expect(byText('US-001').text()).toContain('out-edit')

    // Move US-006 down past the first manual rule; it becomes an explicit rule.
    vm.moveRuleRow(rowRecord('out-US-006'), 1)
    await settle()
    const order = wrapper!.findAll('tbody tr.ant-table-row').map(row => row.text())
    const manualPos = order.findIndex(text => text.includes('manual-one'))
    const movedPos = order.findIndex(text => text.includes('out-US-006'))
    expect(manualPos).toBeGreaterThan(0)
    expect(movedPos).toBeGreaterThan(manualPos)

    // Delete a still-generated imported row from the draft, then save all once.
    vm.removeRuleRow(rowRecord('out-US-003'))
    await settle()
    expect(vm.stateChange).toBe(true)
    const saving = vm.saveConfig()
    await settle()
    await saving
    await settle()
    const posts = transport.find('POST', 'api/config/sections/route')
    expect(posts).toHaveLength(1)
    const body = posts[0].data as { value: { rules: Array<Record<string, unknown>> }, removedBindingClientIds: number[] }
    expect(body.removedBindingClientIds).toEqual(expect.arrayContaining([1, 3, 6]))
    expect(body.value.rules.map(rule => rule.outbound ?? rule.action)).toEqual([
      'sniff', 'hijack-dns', 'out-edit', 'manual-one', 'out-US-006', 'manual-two',
    ])
    expect(body.value.rules.some(rule => rule.outbound === 'out-US-003')).toBe(false)
    expect(vm.managedEdits).toEqual({})
    expect(vm.managedRemoved).toEqual({})
    expect(ruleRows()).toHaveLength(9)
    expect(ruleRows().some(row => row.text().includes('US-003'))).toBe(false)

    // Reload the page from the updated server state: edits survive, untouched
    // imported bindings remain present and nothing is duplicated.
    wrapper!.unmount()
    wrapper = undefined
    const reloaded = await openRules()
    expect(reloaded.rules.map((rule: Record<string, unknown>) => rule.outbound ?? rule.action)).toEqual([
      'sniff', 'hijack-dns', 'out-edit', 'manual-one', 'out-US-006', 'manual-two',
    ])
    expect(ruleRows()).toHaveLength(9)
    expect(ruleRows().some(row => row.text().includes('edited.example') && row.text().includes('out-edit'))).toBe(true)
    expect(ruleRows().some(row => row.text().includes('US-002'))).toBe(true)
    expect(ruleRows().some(row => row.text().includes('US-005'))).toBe(true)
    expect(ruleRows().some(row => row.text().includes('US-003'))).toBe(false)
  })

  it('keeps pending managed edits and server state intact when saving fails', async () => {
    const vm = await openRules()
    const record = vm.displayedRuleRows.find((row: Record<string, unknown>) => row.__managed && row.__bindingTag === 'socks-a')
    vm.showManagedRuleModal(record)
    await settle()
    vm.saveRuleModal({ auth_user: ['alice'], domain_suffix: ['failed.example'], action: 'route', outbound: 'out-edit' })
    await settle()
    transport.setHandler((req: RecordedRequest) => {
      if (req.url === 'api/clients/bootstrap') return ok({ revision: 'r', maintenance: false })
      if (req.url === 'api/config/sections/route' && req.method === 'GET') return routeSection()
      if (req.url === 'api/config/sections/route' && req.method === 'POST') return fail('save failed')
      if (req.url === 'api/config/managed-route-rules') return managedPage([managedRow(1, 'alice', 11, 'socks-a')])
      return ok({})
    })
    await vm.saveConfig()
    await settle()
    expect(vm.errorMessage).toBe('save failed')
    expect(vm.managedEdits[1]).toMatchObject({ domain_suffix: ['failed.example'], outbound: 'out-edit' })
    expect(ruleRows().some(row => row.text().includes('failed.example'))).toBe(true)
  })
})
