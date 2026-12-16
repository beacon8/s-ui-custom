import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { flushPromises, mount } from '@vue/test-utils'
import { createPinia, setActivePinia } from 'pinia'
import { ref } from 'vue'
import antd from '@/plugins/antd'
import { i18n } from '@/locales'
import { fail, installTransport, ok, type TestTransport, type TransportReply } from '@/clients/testTransport'
import { isAuthenticated, setAuthenticated } from '@/plugins/auth'
import AdminModal from '@/layouts/modals/Admin.vue'
import ChangesModal from '@/layouts/modals/Changes.vue'
import Admins from './Admins.vue'

const { navigate } = vi.hoisted(() => ({ navigate: vi.fn() }))
vi.mock('@/router', () => ({ default: { push: navigate } }))
vi.mock('notivue', () => ({ push: { error: vi.fn(), success: vi.fn() } }))

const owner = { id: 7, username: 'owner', lastLogin: '2026-12-15 12:00:00 192.0.2.5' }
const other = { id: 14, username: 'other', lastLogin: '' }
const renamed = { ...owner, username: 'owner-updated' }
const success = () => ok(null, 'save')
const deferred = () => {
  let resolve!: (reply: TransportReply) => void
  const promise = new Promise<TransportReply>(done => { resolve = done })
  return { promise, resolve }
}

let transport: TestTransport
let page: ReturnType<typeof mount<typeof Admins>> | undefined
let usernames: typeof owner[]
const loading = ref(false)

beforeEach(() => {
  setActivePinia(createPinia())
  localStorage.clear()
  setAuthenticated()
  i18n.global.locale.value = 'en'
  loading.value = false
  usernames = [owner, other]
  navigate.mockClear()
  transport = installTransport(req => req.url === 'api/users' ? ok(usernames) : ok(null))
})
afterEach(() => {
  page?.unmount()
  page = undefined
  transport.restore()
})

const load = async () => {
  page = mount(Admins, { global: { plugins: [antd, i18n], provide: { loading }, stubs: { Teleport: true, AppIcon: true } } })
  await flushPromises()
  return page
}
const modal = () => page!.getComponent(AdminModal)
const audit = () => page!.getComponent(ChangesModal)
const edit = (index = 0) => page!.findAll('button[aria-label="Edit"]')[index].trigger('click')
const fill = (name: string) => {
  Object.assign(modal().vm.newData, { oldPass: 'fixture-old', newUsername: name, newPass: 'fixture-new' })
}
const submits = () => transport.find('POST', 'api/changePass')
const reads = () => transport.find('GET', 'api/users')

describe('administrator credential saves', () => {
  it('refreshes the authoritative account by ID and uses its changed name for audit', async () => {
    transport.setHandler(req => {
      if (req.url === 'api/changePass') {
        // The Cookie authenticates the owner even if the form displayed the other card.
        usernames = [renamed, other]
        return success()
      }
      if (req.url === 'api/changes') return ok([])
      return ok(usernames)
    })
    const view = await load()
    await edit(1)
    fill(renamed.username)
    modal().vm.saveChanges()
    await flushPromises()
    expect(reads()).toHaveLength(2)
    expect(submits()).toHaveLength(1)
    expect(audit().props('admins')).toEqual([renamed.username, other.username])
    expect(view.findAll('.ant-card-head-title').map(node => node.text())).toEqual([renamed.username, other.username])
    expect(modal().props('visible')).toBe(false)
    await view.findAll('button[aria-label="Changes"]')[0].trigger('click')
    await flushPromises()
    expect(transport.find('GET', 'api/changes')[0].params.a).toBe(renamed.username)
  })

  it('keeps a password-only edit as one row and clears both input fields', async () => {
    transport.setHandler(req => req.url === 'api/changePass' ? success() : ok(usernames))
    await load()
    await edit()
    fill(owner.username)
    modal().vm.saveChanges()
    await flushPromises()
    expect(audit().props('admins')).toEqual([owner.username, other.username])
    expect(modal().props('visible')).toBe(false)
    expect(!modal().vm.newData.oldPass && !modal().vm.newData.newPass).toBe(true)
    expect(submits()).toHaveLength(1)
  })

  it('keeps the modal open on failure and retries only after a new submission', async () => {
    let attempts = 0
    transport.setHandler(req => {
      if (req.url !== 'api/changePass') return ok(usernames)
      if (++attempts === 1) return fail('wrong password')
      usernames = [renamed, other]
      return success()
    })
    await load()
    await edit()
    fill(renamed.username)
    modal().vm.saveChanges()
    await flushPromises()
    expect(modal().props('visible')).toBe(true)
    expect(modal().vm.newData.newUsername).toBe(renamed.username)
    expect(!modal().vm.newData.oldPass && !modal().vm.newData.newPass).toBe(true)
    expect(reads()).toHaveLength(1)
    expect(submits()).toHaveLength(1)
    modal().vm.saveChanges()
    await flushPromises()
    expect(submits()).toHaveLength(1)
    fill(renamed.username)
    modal().vm.saveChanges()
    await flushPromises()
    expect(submits()).toHaveLength(2)
    expect(reads()).toHaveLength(2)
    expect(modal().props('visible')).toBe(false)
    expect(audit().props('admins')).toEqual([renamed.username, other.username])
  })

  it.each([0, 1])('blocks a double submit and preserves a reopened draft for row %s on late success', async index => {
    const pending = deferred()
    transport.setHandler(req => req.url === 'api/changePass' ? pending.promise : ok(usernames))
    await load()
    await edit()
    fill(renamed.username)
    modal().vm.saveChanges()
    fill(renamed.username)
    modal().vm.saveChanges()
    await flushPromises()
    expect(submits()).toHaveLength(1)
    modal().vm.closeModal()
    await flushPromises()
    await edit(index)
    modal().vm.newData.newUsername = 'reopened-draft'
    usernames = [renamed, other]
    pending.resolve(success())
    await flushPromises()
    expect(audit().props('admins')).toEqual([renamed.username, other.username])
    expect(modal().props('visible')).toBe(true)
    expect(modal().props('user')).toMatchObject(index === 0 ? { id: owner.id, username: renamed.username } : { id: other.id, username: other.username })
    expect(modal().vm.newData.newUsername).toBe('reopened-draft')
    expect(!modal().vm.newData.oldPass && !modal().vm.newData.newPass).toBe(true)
  })

  it('does not refresh or clear a different page loading state after leaving', async () => {
    const pending = deferred()
    transport.setHandler(req => req.url === 'api/changePass' ? pending.promise : ok(usernames))
    const view = await load()
    await edit()
    fill(renamed.username)
    modal().vm.saveChanges()
    await flushPromises()
    view.unmount()
    page = undefined
    loading.value = true
    pending.resolve(success())
    await flushPromises()
    expect(reads()).toHaveLength(1)
    expect(loading.value).toBe(true)
  })

  it('ignores a late list response from a confirmed save after navigation', async () => {
    const pendingList = deferred()
    let userCalls = 0
    transport.setHandler(req => {
      if (req.url === 'api/changePass') return success()
      if (req.url === 'api/users' && ++userCalls > 1) return pendingList.promise
      return ok(usernames)
    })
    const view = await load()
    await edit()
    fill(renamed.username)
    modal().vm.saveChanges()
    await flushPromises()
    expect(reads()).toHaveLength(2)
    view.unmount()
    page = undefined
    loading.value = true
    pendingList.resolve(ok([renamed, other]))
    await flushPromises()
    expect(loading.value).toBe(true)
  })

  it('leaves expired-session handling to the request layer without re-reading users or resubmitting', async () => {
    transport.setHandler(req => req.url === 'api/changePass' ? fail('Invalid login', null, 401)
      : req.url === 'api/logout' ? ok(null) : ok(usernames))
    await load()
    await edit()
    fill(renamed.username)
    modal().vm.saveChanges()
    await flushPromises()
    expect(isAuthenticated()).toBe(false)
    expect(navigate).toHaveBeenCalledWith('/login')
    expect(reads()).toHaveLength(1)
    expect(submits()).toHaveLength(1)
    expect(audit().props('admins')).toEqual([owner.username, other.username])
    expect(!modal().vm.newData.oldPass && !modal().vm.newData.newPass).toBe(true)
    fill(renamed.username)
    modal().vm.saveChanges()
    await flushPromises()
    expect(submits()).toHaveLength(1)
  })
})
