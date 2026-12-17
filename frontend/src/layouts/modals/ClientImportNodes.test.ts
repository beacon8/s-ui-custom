import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount, type VueWrapper } from '@vue/test-utils'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import ClientImportNodes from './ClientImportNodes.vue'
import { installTransport, ok, fail, type TestTransport, type RecordedRequest } from '@/clients/testTransport'

vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

const conflictIssues = [
  { code: 'CLIENT_NAME_CONFLICT', line: 1, message: 'client name is already in use', conflict: 'US-001' },
  { code: 'OUTBOUND_TAG_CONFLICT', line: 2, message: 'outbound tag is already in use', conflict: 'out-US-001' },
  { code: 'SOME_FUTURE_CODE', line: 3, message: 'future error', conflict: 'raw-value' },
]

const previewResult = () => ok({
  batchId: '',
  prefix: 'US',
  group: 'US-1-1',
  count: 0,
  startId: 1,
  endId: 0,
  idWidth: 3,
  inboundIds: [1],
  inboundTags: ['in-1'],
  items: [],
  errors: conflictIssues,
  core: { status: 'not_applied' },
  dryRun: true,
  valid: false,
})

const failureResult = () => fail(
  'the batch was not created; every listed issue must be fixed first',
  { code: 'VALIDATION_FAILED', message: 'the batch was not created; every listed issue must be fixed first', errors: conflictIssues },
  422,
)

let transport: TestTransport
let wrapper: VueWrapper | null = null

beforeEach(() => {
  localStorage.clear()
  i18n.global.locale.value = 'zhHans'
  transport = installTransport((req: RecordedRequest) => {
    if (req.url === 'api/clients/options') return ok({ items: [{ value: 1, label: 'in-1' }], nextCursor: '' })
    if (req.url === 'api/importClientNodes') {
      const body = req.data as { dryRun: boolean }
      return body.dryRun ? previewResult() : failureResult()
    }
    return ok({})
  })
})

afterEach(() => {
  wrapper?.unmount()
  wrapper = null
  document.body.innerHTML = ''
  transport.restore()
  i18n.global.locale.value = 'en'
})

const mountImport = async () => {
  const w = mount(ClientImportNodes, {
    props: { visible: false },
    global: { plugins: [antd, i18n], stubs: { Teleport: true } },
    attachTo: document.body,
  })
  await w.setProps({ visible: true })
  await flushPromises()
  const vm = w.vm as unknown as Record<string, any>
  vm.form.inboundIds = [1]
  vm.form.nodesText = '192.0.2.1:1080:u:p'
  await flushPromises()
  return w
}

const normalize = (value: string | null | undefined) => (value ?? '').replace(/\s+/g, '')

const clickButton = async (text: string) => {
  const target = Array.from(document.querySelectorAll('button'))
    .find(item => normalize(item.textContent) === normalize(text))
  expect(target).toBeTruthy()
  target!.click()
  await flushPromises()
  await new Promise(resolve => setTimeout(resolve, 0))
  await flushPromises()
}

describe('ClientImportNodes Chinese error display and dry-run contract', () => {
  it('previews with dryRun=true and shows Chinese mapped conflict messages while preserving code/conflict', async () => {
    wrapper = await mountImport()
    await clickButton(i18n.global.t('importNodes.preview'))

    const calls = transport.find('POST', 'api/importClientNodes')
    expect(calls).toHaveLength(1)
    expect((calls[0].data as { dryRun: boolean }).dryRun).toBe(true)

    const text = document.body.textContent ?? ''
    expect(Array.from(document.querySelectorAll('th')).map(th => th.textContent?.trim())).toContain(i18n.global.t('importNodes.line'))
    expect(i18n.global.t('importNodes.line')).toBe('行号')
    expect(text).toContain('客户名称已被占用')
    expect(text).toContain('出站标签已被占用')
    expect(text).toContain('CLIENT_NAME_CONFLICT')
    expect(text).toContain('OUTBOUND_TAG_CONFLICT')
    expect(text).toContain('US-001')
    expect(text).toContain('out-US-001')
    expect(text).toContain('SOME_FUTURE_CODE')
    expect(text).toContain('raw-value')
    expect(text).toContain('导入失败，请稍后重试。')
    expect(text).not.toContain('client name is already in use')
    expect(text).not.toContain('outbound tag is already in use')
    expect(text).not.toContain('future error')
  })

  it('submits only with dryRun=false after preview and localizes the failure alert and issues', async () => {
    wrapper = await mountImport()
    await clickButton(i18n.global.t('importNodes.preview'))
    await clickButton(i18n.global.t('actions.submit'))

    const calls = transport.find('POST', 'api/importClientNodes')
    expect(calls).toHaveLength(2)
    expect((calls[0].data as { dryRun: boolean }).dryRun).toBe(true)
    expect((calls[1].data as { dryRun: boolean }).dryRun).toBe(false)

    const text = document.body.textContent ?? ''
    expect(text).toContain('批次未创建，请先修正以下问题。')
    expect(text).toContain('客户名称已被占用')
    expect(text).toContain('出站标签已被占用')
    expect(text).toContain('CLIENT_NAME_CONFLICT')
    expect(text).toContain('OUTBOUND_TAG_CONFLICT')
    expect(text).toContain('US-001')
    expect(text).toContain('out-US-001')
    expect(text).toContain('导入失败，请稍后重试。')
    expect(text).not.toContain('the batch was not created')
  })
})
