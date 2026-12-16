import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest'
import { mount, flushPromises } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import { push } from 'notivue'
import OutboundReplaceIp from '@/layouts/modals/OutboundReplaceIp.vue'
import Outbounds from './Outbounds.vue'
import Data from '@/store/modules/data'
import { installTransport, ok, type TestTransport } from '@/clients/testTransport'
import type { OutboundListRow, OutboundPageResponse } from '@/outbounds/api'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))
vi.mock('vue-router', async (importOriginal) => {
  const actual = await importOriginal<typeof import('vue-router')>()
  return {
    ...actual,
    useRouter: () => ({ currentRoute: { value: { query: {} } }, push: vi.fn() }),
  }
})

const row = (id: number, extra: Partial<OutboundListRow> = {}): OutboundListRow => ({
  id,
  type: 'socks',
  tag: `out-${id}`,
  server: `203.0.113.${id}`,
  server_port: 1080,
  ...extra,
})

const pageResponse = (items: OutboundListRow[], extra: Partial<OutboundPageResponse> = {}): OutboundPageResponse => ({
  items,
  total: items.length,
  nextCursor: '',
  counts: { total: 25, testable: 23, selectable: 2, filteredTestable: 23, filteredSelectable: 2 },
  revision: 'o:1:25:25:id:asc::10:1:',
  ...extra,
})

let transport: TestTransport
let wrapper: ReturnType<typeof mount> | null = null
let page2Rows: OutboundListRow[] = []
let pageCalls: Array<Record<string, unknown>> = []

beforeEach(() => {
  vi.useRealTimers()
  setActivePinia(createPinia())
  localStorage.clear()
  i18n.global.locale.value = 'en'
  pageCalls = []
  page2Rows = [row(11, { tag: 'out-11' }), row(12, { tag: 'out-12', type: 'block' })]
  transport = installTransport((req) => {
    if (req.url === 'api/outbounds/page') {
      pageCalls.push(req.params)
      if (req.params.page === 2) return ok(pageResponse(page2Rows, { total: 25 }))
      return ok(pageResponse([row(1), row(2, { type: 'block', tag: 'out-block' })], { total: 25 }))
    }
    if (req.method === 'GET' && req.url === 'api/outbounds/1') {
      return ok({ id: 1, type: 'socks', tag: 'out-1', server: '203.0.113.1', server_port: 1080, username: 'secret-user', password: 'secret-pass' })
    }
    if (req.method === 'POST' && req.url === 'api/outbounds/onlines') {
      return ok({ online: [] })
    }
    if (req.method === 'POST' && req.url === 'api/outbounds/options') {
      return ok({ items: [], nextCursor: '' })
    }
    if (req.method === 'POST' && req.url === 'api/save') {
      return ok({ saved: true })
    }
    if (req.method === 'POST' && req.url === 'api/outbounds/selection') {
      return ok({
        scope: req.data && (req.data as { scope?: string }).scope === 'selectable' ? 'selectable' : 'testable',
        items: [row(1), row(2, { type: 'http', tag: 'out-http' }), row(3, { tag: 'out-3' })],
        total: 3,
        revision: 'sel-1',
      })
    }
    return ok({})
  })
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  transport.restore()
})

const settle = async () => {
  await flushPromises()
  await new Promise(resolve => setTimeout(resolve, 0))
  await flushPromises()
}

const mountPage = async (stubReplace = true) => {
  wrapper = mount(Outbounds, {
    attachTo: document.body,
    global: {
      plugins: [antd, i18n],
      stubs: {
        OutboundVue: {
          name: 'OutboundVue',
          props: ['id', 'visible', 'data', 'tags'],
          template: '<div class="outbound-modal-stub" :data-id="id" :data-visible="visible" :data-tags="(tags || []).join(\',\')">{{ data }}</div>',
        },
        OutboundReplaceIp: stubReplace,
        ...(stubReplace ? {} : { teleport: true }),
        OutboundBulk: true,
        Stats: true,
        Sessions: true,
        UrlTestTarget: true,
        AppIcon: true,
      },
    },
  })
  await settle()
}

describe('Outbounds.vue real server page wiring', () => {
  it('loads one bounded page and turns pages through the server endpoint', async () => {
    await mountPage()
    expect(transport.find('GET', 'api/outbounds/page')).toHaveLength(1)
    expect(pageCalls[0]).toMatchObject({ limit: 10, sort: 'id', order: 'asc' })
    expect(transport.requests.some(r => r.url === 'api/load')).toBe(false)
    expect(wrapper!.text()).toContain('out-1')
    expect(wrapper!.text()).toContain('25 / 25')

    await wrapper!.find('.ant-pagination-item-2').trigger('click')
    await settle()
    expect(pageCalls.at(-1)).toMatchObject({ limit: 10, page: 2, sort: 'id', order: 'asc' })
    expect(wrapper!.text()).toContain('out-11')
    expect(wrapper!.text()).toContain('out-12')
  })

  it('retains a cross-page selection and sends only a bounded select-all snapshot request', async () => {
    await mountPage()
    const checkbox = wrapper!.find('tr[data-row-key="out-1"] input[type="checkbox"]')
    expect(checkbox.exists()).toBe(true)
    await checkbox.setValue(true)
    await settle()
    expect(wrapper!.text()).toContain('(1)')

    await wrapper!.find('.ant-pagination-item-2').trigger('click')
    await settle()
    expect(pageCalls.at(-1)).toMatchObject({ page: 2 })
    // Selection survives moving to page 2 (selected tag is not on this page).
    expect(wrapper!.text()).toContain('(1)')
    expect(transport.find('POST', 'api/outbounds/selection')).toHaveLength(0)
  })

  it('requests a replacement summary and refreshes the current page after a confirmed save with a warning', async () => {
    let loseReply = true
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/page') {
        pageCalls.push(req.params)
        return ok(pageResponse(req.params.page === 2 ? page2Rows : [row(1)], { total: 25 }))
      }
      if (req.url === 'api/outbounds/onlines') return ok({ online: [11] })
      if (req.url === 'api/replaceOutbounds') {
        if (loseReply) return { networkError: true, data: null }
        return ok({ saved: 2, applied: false, warning: 'apply pending' })
      }
      return ok({})
    })
    await mountPage(false)
    await wrapper!.get('tr[data-row-key="out-1"] input[type="checkbox"]').setValue(true)
    await wrapper!.get('.ant-pagination-item-2').trigger('click')
    await settle()
    await wrapper!.get('tr[data-row-key="out-11"] input[type="checkbox"]').setValue(true)
    await settle()
    const replace = () => wrapper!.findAll('button').find(b => b.text().includes(i18n.global.t('outboundReplace.button')) && !b.text().includes('outbounds'))!
    await replace().trigger('click')
    await settle()
    const modal = wrapper!.getComponent(OutboundReplaceIp)
    await modal.get('textarea').setValue('192.0.2.21:1080:user:secret\n192.0.2.22:2080')
    await settle()
    const confirm = () => modal.findAll('button').find(b => b.text() === i18n.global.t('outboundReplace.confirm', { count: 2 }))!
    transport.reset()
    vi.mocked(push.error).mockClear()

    await confirm().trigger('click')
    await settle()
    expect(transport.requests.map(req => req.url)).toEqual(['api/replaceOutbounds'])
    expect(transport.requests[0].data).toEqual({
      response: 'summary',
      items: [
        { tag: 'out-1', server: '192.0.2.21', server_port: 1080, username: 'user', password: 'secret' },
        { tag: 'out-11', server: '192.0.2.22', server_port: 2080, username: '', password: '' },
      ],
    })
    expect(modal.props('visible')).toBe(true)
    expect(replace().text()).toContain('(2)')

    loseReply = false
    transport.reset()
    await confirm().trigger('click')
    await settle()
    expect(transport.requests.map(req => `${req.method} ${req.url}`)).toEqual([
      'POST api/replaceOutbounds',
      'GET api/outbounds/page',
      'POST api/outbounds/onlines',
    ])
    expect(pageCalls.at(-1)?.page).toBe(2)
    expect(transport.find('POST', 'api/outbounds/onlines')[0].data).toEqual({ ids: [11, 12] })
    expect(push.error).toHaveBeenCalledWith({ title: i18n.global.t('outboundReplace.savedNotAppliedTitle'), message: 'apply pending' })
    expect(modal.props('visible')).toBe(false)
    expect(replace().attributes('disabled')).toBeDefined()
  })

  it('keeps same-name rebuilt rows from inheriting an old selection', async () => {
    await mountPage()
    const checkbox = wrapper!.find('tr[data-row-key="out-1"] input[type="checkbox"]')
    await checkbox.setValue(true)
    await settle()
    expect(wrapper!.text()).toContain('(1)')

    page2Rows = [row(99, { tag: 'out-1' })]
    await wrapper!.find('.ant-pagination-item-2').trigger('click')
    await settle()
    expect(wrapper!.text()).toContain('out-1')
    expect(wrapper!.text()).not.toContain('(1)')
    const replace = wrapper!.findAll('button').find(b => b.text().includes('Replace'))!
    expect(replace.attributes('disabled')).toBeDefined()
  })

  it('allows select-all-matching even when selections came from another filter', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/page') {
        pageCalls.push(req.params)
        if (req.params.batch) {
          return ok(pageResponse([row(11, { tag: 'out-new', type: 'http' })], {
            total: 1,
            counts: { total: 25, testable: 23, selectable: 2, filteredTestable: 1, filteredSelectable: 1 },
          }))
        }
        return ok(pageResponse([row(1)], { total: 25 }))
      }
      if (req.method === 'POST' && req.url === 'api/outbounds/selection') {
        return ok({ scope: 'selectable', items: [row(11, { tag: 'out-new', type: 'http' })], total: 1, revision: 'sel-2' })
      }
      return ok({})
    })
    await mountPage()
    await wrapper!.find('tr[data-row-key="out-1"] input[type="checkbox"]').setValue(true)
    await settle()
    expect(wrapper!.text()).toContain('(1)')

    const batchButton = wrapper!.findAll('button').find(b => b.text().includes('Batch search'))!
    await batchButton.trigger('click')
    await settle()
    const textarea = document.body.querySelector('.batch-search textarea') as HTMLTextAreaElement | null
    textarea!.value = 'new'
    textarea!.dispatchEvent(new Event('input', { bubbles: true }))
    await settle()
    const apply = Array.from(document.body.querySelectorAll('.batch-actions button')).find(b => b.textContent?.includes('Apply')) as HTMLButtonElement | undefined
    apply!.click()
    await settle()
    const selectAll = wrapper!.findAll('button').find(b => b.text().includes('Select all matches (1)'))!
    expect(selectAll.attributes('disabled')).toBeUndefined()
    await selectAll.trigger('click')
    await settle()
    expect(transport.find('POST', 'api/outbounds/selection')).toHaveLength(1)
    expect(wrapper!.text()).toContain('(2)')
  })

  it('opens add and bulk modals without collecting a full tag list', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/page') {
        pageCalls.push(req.params)
        return ok(pageResponse([row(1)], { total: 25 }))
      }
      if (req.method === 'POST' && req.url === 'api/outbounds/onlines') return ok({ online: [] })
      return ok({})
    })
    await mountPage()
    transport.reset()
    const add = wrapper!.findAll('button').find(b => b.text().trim() === 'Add')!
    await add.trigger('click')
    await settle()
    expect(transport.find('GET', 'api/clients/options')).toHaveLength(0)
    expect(transport.find('POST', 'api/outbounds/options')).toHaveLength(0)
    expect(transport.requests).toHaveLength(0)
    const modal = wrapper!.find('.outbound-modal-stub')
    expect(modal.attributes('data-visible')).toBe('true')
    expect(transport.requests.some(r => r.url === 'api/load' || r.url === 'api/outbounds')).toBe(false)

    transport.reset()
    wrapper!.findComponent({ name: 'OutboundVue' }).vm.$emit('close')
    await settle()
    expect(Data().outbounds).toEqual([])
    expect(transport.requests.map(r => `${r.method} ${r.url}`)).toEqual([
      'GET api/outbounds/page',
      'POST api/outbounds/onlines',
    ])
    expect(transport.find('GET', 'api/load')).toHaveLength(0)

    transport.reset()
    const bulk = wrapper!.findAll('button').find(b => b.text().trim() === 'Add Bulk')!
    await bulk.trigger('click')
    await settle()
    expect(transport.find('GET', 'api/clients/options')).toHaveLength(0)
    expect(transport.find('POST', 'api/outbounds/options')).toHaveLength(0)
    expect(transport.requests).toHaveLength(0)
  })

  it('fetches full outbound detail on demand before opening the edit modal', async () => {
    await mountPage()
    expect(transport.find('GET', 'api/outbounds/1')).toHaveLength(0)
    transport.reset()
    const rowEl = wrapper!.find('tr[data-row-key="out-1"]')
    const buttons = rowEl.findAll('button')
    const edit = buttons.find(b => (b.attributes('aria-label') ?? '').toLowerCase().includes('edit'))
    expect(edit).toBeTruthy()
    await edit!.trigger('click')
    await settle()
    expect(transport.requests.map(r => `${r.method} ${r.url}`)).toEqual(['GET api/outbounds/1'])
    const modal = wrapper!.find('.outbound-modal-stub')
    expect(modal.exists()).toBe(true)
    expect(modal.text()).toContain('secret-user')
    expect(modal.text()).toContain('secret-pass')
    // The list request itself never carried credentials.
    expect(JSON.stringify(transport.find('GET', 'api/outbounds/page')[0] || {})).not.toContain('secret')
  })

  it('shows only bounded current-page online state and never requests api/onlines', async () => {
    const onlineBodies: unknown[] = []
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/page') {
        pageCalls.push(req.params)
        return ok(pageResponse([row(1), row(2, { type: 'block', tag: 'out-block' })], { total: 100000, nextCursor: 'cursor-2' }))
      }
      if (req.method === 'POST' && req.url === 'api/outbounds/onlines') {
        onlineBodies.push(req.data)
        return ok({ online: [1] })
      }
      return ok({})
    })
    await mountPage()
    expect(onlineBodies).toEqual([{ ids: [1, 2] }])
    expect(transport.find('GET', 'api/onlines')).toHaveLength(0)
    expect(wrapper!.find('tr[data-row-key="out-1"]').text()).toContain('Online')
    expect(wrapper!.find('tr[data-row-key="out-block"]').text()).not.toContain('Online')
  })

  it('simulates 100k continuation pages with bounded first-screen, edit and next-page counts', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/page') {
        pageCalls.push(req.params)
        if (req.params.page === 2) {
          return ok(pageResponse([row(11)], {
            total: 100000,
            revision: 'rev-2',
            counts: { total: 100000, testable: 100000, selectable: 100000, filteredTestable: 100000, filteredSelectable: 100000 },
          }))
        }
        return ok(pageResponse([row(1)], {
          total: 100000,
          nextCursor: 'cursor-2',
          revision: 'rev-1',
          counts: { total: 100000, testable: 100000, selectable: 100000, filteredTestable: 100000, filteredSelectable: 100000 },
        }))
      }
      if (req.method === 'POST' && req.url === 'api/outbounds/onlines') return ok({ online: [] })
      return ok({})
    })
    await mountPage()
    expect(transport.requests.map(r => `${r.method} ${r.url}`)).toEqual([
      'GET api/outbounds/page',
      'POST api/outbounds/onlines',
    ])
    expect(transport.find('GET', 'api/outbounds/page')[0].params).toMatchObject({ limit: 10, sort: 'id', order: 'asc' })
    expect(transport.find('POST', 'api/outbounds/onlines')[0].data).toEqual({ ids: [1] })

    transport.reset()
    const edit = wrapper!.find('tr[data-row-key="out-1"]').findAll('button')
      .find(b => (b.attributes('aria-label') ?? '').toLowerCase().includes('edit'))
    await edit!.trigger('click')
    await settle()
    expect(transport.requests.map(r => `${r.method} ${r.url}`)).toEqual(['GET api/outbounds/1'])

    transport.reset()
    const page2 = wrapper!.findAll('.ant-pagination-item-2')[0]
    await page2.trigger('click')
    await settle()
    expect(transport.requests.map(r => `${r.method} ${r.url}`)).toEqual([
      'GET api/outbounds/page',
      'POST api/outbounds/onlines',
    ])
    expect(transport.find('GET', 'api/outbounds/page')[0].params).toMatchObject({ page: 2 })
  })

  it('deletes with the small saved acknowledgement and refreshes only the current page and online', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/page') {
        pageCalls.push(req.params)
        return ok(pageResponse([row(1)], { total: 1 }))
      }
      if (req.method === 'POST' && req.url === 'api/outbounds/onlines') return ok({ online: [1] })
      if (req.method === 'POST' && req.url === 'api/save') return ok({ saved: true })
      return ok({})
    })
    await mountPage()
    transport.reset()
    const vm = wrapper!.vm as unknown as { delOutbound: (tag: string) => Promise<void> }
    await vm.delOutbound('out-1')
    await settle()
    expect(transport.requests.map(r => `${r.method} ${r.url}`)).toEqual([
      'POST api/save',
      'GET api/outbounds/page',
      'POST api/outbounds/onlines',
    ])
    const save = transport.find('POST', 'api/save')[0]
    const form = new URLSearchParams(typeof save.data === 'string' ? save.data : '')
    expect(form.get('object')).toBe('outbounds')
    expect(form.get('action')).toBe('del')
    expect(form.get('response')).toBe('saved')
    expect(JSON.parse(form.get('data') ?? 'null')).toBe('out-1')
    expect(transport.find('GET', 'api/load')).toHaveLength(0)
    expect(transport.find('GET', 'api/outbounds')).toHaveLength(0)
    expect(Data().outbounds).toEqual([])
  })

  it('does not refresh the page when the delete save result is unconfirmed or rejected', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/page') {
        pageCalls.push(req.params)
        return ok(pageResponse([row(1)], { total: 1 }))
      }
      if (req.method === 'POST' && req.url === 'api/outbounds/onlines') return ok({ online: [] })
      if (req.method === 'POST' && req.url === 'api/save') return { networkError: true, data: null }
      return ok({})
    })
    await mountPage()
    transport.reset()
    const vm = wrapper!.vm as unknown as { delOutbound: (tag: string) => Promise<void> }
    await vm.delOutbound('out-1')
    await settle()
    expect(transport.requests.map(r => `${r.method} ${r.url}`)).toEqual(['POST api/save'])
    expect(Data().outbounds).toEqual([])
  })

  it('applies a batch filter and freezes select-all-matching rows without loading full data', async () => {
    transport.setHandler((req) => {
      if (req.url === 'api/outbounds/page') {
        pageCalls.push(req.params)
        if (req.params.batch) {
          return ok(pageResponse([row(1), row(2, { type: 'block', tag: 'out-block' })], {
            total: 2,
            counts: { total: 25, testable: 23, selectable: 2, filteredTestable: 10, filteredSelectable: 2 },
          }))
        }
        return ok(pageResponse([row(1)], { total: 25 }))
      }
      if (req.method === 'POST' && req.url === 'api/outbounds/selection') {
        return ok({ scope: 'selectable', items: [row(1), row(2, { type: 'http', tag: 'out-http' })], total: 2, revision: 'sel-1' })
      }
      return ok({})
    })
    await mountPage()
    const batchButton = wrapper!.findAll('button').find(b => b.text().includes('Batch search'))
    expect(batchButton).toBeTruthy()
    await batchButton!.trigger('click')
    await settle()
    const textarea = document.body.querySelector('.batch-search textarea') as HTMLTextAreaElement | null
    expect(textarea).toBeTruthy()
    textarea!.value = 'HK 443\nSG'
    textarea!.dispatchEvent(new Event('input', { bubbles: true }))
    await settle()
    const apply = Array.from(document.body.querySelectorAll('.batch-actions button')).find(b => b.textContent?.includes('Apply')) as HTMLButtonElement | undefined
    expect(apply).toBeTruthy()
    apply!.click()
    await settle()
    expect(pageCalls.at(-1)).toMatchObject({ limit: 10, sort: 'id', order: 'asc', batch: 'hk 443\nsg' })
    const selectAll = wrapper!.findAll('button').find(b => b.text().includes('Select all matches (2)'))
    expect(selectAll).toBeTruthy()
    expect(selectAll!.attributes('disabled')).toBeUndefined()
    await selectAll!.trigger('click')
    await settle()
    const selections = transport.find('POST', 'api/outbounds/selection')
    expect(selections).toHaveLength(1)
    expect(selections[0].data).toEqual({ scope: 'selectable', batch: 'hk 443\nsg' })
    // Both snapshot rows become selected; the block row from the page is not.
    expect(wrapper!.text()).toContain('(2)')
    expect(transport.requests.some(r => r.url === 'api/load')).toBe(false)
  })

})
