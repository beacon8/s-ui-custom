<template>
  <a-modal
    :open="open"
    :footer="null"
    :closable="false"
    :width="560"
    :body-style="{ padding: '0' }"
    @cancel="close"
  >
    <a-input
      ref="inputRef"
      v-model:value="query"
      size="large"
      allow-clear
      :placeholder="$t('ui.commandPlaceholder')"
      class="palette-input"
      @keydown="onKeydown"
    >
      <template #prefix>
        <AppIcon name="magnify" />
      </template>
    </a-input>

    <div
      class="palette-list"
      role="listbox"
    >
      <template
        v-for="group in groups"
        :key="group.kind"
      >
        <div class="palette-group">
          {{ group.title }}
        </div>
        <button
          v-for="item in group.items"
          :key="item.key"
          type="button"
          role="option"
          class="palette-item"
          :class="{ active: item.key === activeKey }"
          :aria-selected="item.key === activeKey"
          @mouseenter="activeKey = item.key"
          @click="choose(item)"
        >
          <AppIcon :name="item.icon" />
          <span class="palette-label">{{ item.label }}</span>
          <span
            v-if="item.sub"
            class="palette-sub"
          >{{ item.sub }}</span>
        </button>
      </template>
      <a-empty
        v-if="!flat.length"
        :description="$t('ui.commandEmpty')"
        class="palette-empty"
      />
    </div>
  </a-modal>
</template>

<script lang="ts" setup>
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { useRouter } from 'vue-router'
import { i18n } from '@/locales'
import Data from '@/store/modules/data'

interface Item {
  key: string
  kind: string
  label: string
  sub?: string
  icon: string
  to: string
  query?: Record<string, string>
}

const router = useRouter()
const open = ref(false)
const query = ref('')
const activeKey = ref('')
const inputRef = ref()

const pageDefs = [
  { path: '/', key: 'pages.home', icon: 'home' },
  { path: '/inbounds', key: 'pages.inbounds', icon: 'download' },
  { path: '/clients', key: 'pages.clients', icon: 'account-multiple' },
  { path: '/outbounds', key: 'pages.outbounds', icon: 'logout' },
  { path: '/rules', key: 'pages.rules', icon: 'routes' },
  { path: '/services', key: 'pages.services', icon: 'server' },
  { path: '/endpoints', key: 'pages.endpoints', icon: 'cloud-tags' },
  { path: '/tls', key: 'pages.tls', icon: 'certificate' },
  { path: '/basics', key: 'pages.basics', icon: 'information' },
  { path: '/dns', key: 'pages.dns', icon: 'dns' },
  { path: '/admins', key: 'pages.admins', icon: 'account-tie' },
  { path: '/settings', key: 'pages.settings', icon: 'cog' },
]

const allItems = computed<Item[]>(() => {
  const items: Item[] = pageDefs.map(p => ({
    key: `page:${p.path}`,
    kind: i18n.global.t('ui.pages'),
    label: i18n.global.t(p.key),
    icon: p.icon,
    to: p.path,
  }))

  const data = Data()
  for (const c of data.clients ?? []) {
    items.push({
      key: `client:${c.name}`,
      kind: i18n.global.t('pages.clients'),
      label: c.name,
      sub: c.group || '',
      icon: 'account-multiple',
      to: '/clients',
      query: { q: c.name },
    })
  }
  for (const i of data.inbounds ?? []) {
    items.push({ key: `inbound:${i.tag}`, kind: i18n.global.t('pages.inbounds'), label: i.tag, sub: i.type, icon: 'download', to: '/inbounds' })
  }
  for (const o of data.outbounds ?? []) {
    items.push({ key: `outbound:${o.tag}`, kind: i18n.global.t('pages.outbounds'), label: o.tag, sub: o.type, icon: 'logout', to: '/outbounds' })
  }
  for (const s of data.services ?? []) {
    items.push({ key: `service:${s.tag}`, kind: i18n.global.t('pages.services'), label: s.tag, sub: s.type, icon: 'server', to: '/services' })
  }
  for (const e of data.endpoints ?? []) {
    items.push({ key: `endpoint:${e.tag}`, kind: i18n.global.t('pages.endpoints'), label: e.tag, sub: e.type, icon: 'cloud-tags', to: '/endpoints' })
  }
  return items
})

const flat = computed(() => {
  const q = query.value.trim().toLowerCase()
  const matched = q ? allItems.value.filter(i => i.label.toLowerCase().includes(q) || i.kind.toLowerCase().includes(q)) : allItems.value
  // Keep the list navigable: at most 8 per kind.
  const perKind = new Map<string, number>()
  return matched.filter(i => {
    const n = perKind.get(i.kind) ?? 0
    if (n >= 8) return false
    perKind.set(i.kind, n + 1)
    return true
  })
})

const groups = computed(() => {
  const map = new Map<string, Item[]>()
  for (const item of flat.value) {
    const list = map.get(item.kind) ?? []
    list.push(item)
    map.set(item.kind, list)
  }
  return [...map.entries()].map(([kind, items]) => ({ kind, title: kind, items }))
})

watch(flat, (items) => {
  if (!items.some(i => i.key === activeKey.value)) activeKey.value = items[0]?.key ?? ''
})

watch(open, async (v) => {
  if (v) {
    query.value = ''
    await nextTick()
    inputRef.value?.focus?.()
  }
})

const choose = (item?: Item) => {
  const target = item ?? flat.value.find(i => i.key === activeKey.value)
  if (!target) return
  close()
  router.push(target.query ? { path: target.to, query: target.query } : target.to)
}

const close = () => {
  open.value = false
}

const move = (delta: number) => {
  const list = flat.value
  if (!list.length) return
  const idx = list.findIndex(i => i.key === activeKey.value)
  const next = (idx + delta + list.length) % list.length
  activeKey.value = list[next].key
}

const onKeydown = (e: KeyboardEvent) => {
  if (e.key === 'ArrowDown') {
    e.preventDefault()
    move(1)
  } else if (e.key === 'ArrowUp') {
    e.preventDefault()
    move(-1)
  } else if (e.key === 'Enter') {
    e.preventDefault()
    choose()
  } else if (e.key === 'Escape') {
    close()
  }
}

const onGlobalKeydown = (e: KeyboardEvent) => {
  if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 'k') {
    e.preventDefault()
    open.value = !open.value
  }
}

const onOpenEvent = () => {
  open.value = true
}

onMounted(() => {
  window.addEventListener('keydown', onGlobalKeydown)
  window.addEventListener('open-command-palette', onOpenEvent)
})

onBeforeUnmount(() => {
  window.removeEventListener('keydown', onGlobalKeydown)
  window.removeEventListener('open-command-palette', onOpenEvent)
})
</script>

<style scoped>
.palette-input :deep(input) {
  height: 52px;
  padding-left: 4px;
  border: none;
  box-shadow: none;
  font-size: 15px;
}

.palette-list {
  max-height: 60vh;
  padding: 0 6px 8px;
  overflow-y: auto;
  border-top: 1px solid rgba(0, 0, 0, 0.06);
}

.palette-group {
  padding: 10px 10px 4px;
  color: rgba(0, 0, 0, 0.45);
  font-size: 11px;
  font-weight: 600;
  letter-spacing: 0.04em;
  text-transform: uppercase;
}

.palette-item {
  display: flex;
  align-items: center;
  gap: 10px;
  width: 100%;
  padding: 9px 10px;
  border: 0;
  border-radius: 8px;
  background: transparent;
  color: inherit;
  font-size: 14px;
  text-align: left;
  cursor: pointer;
}

.palette-item.active {
  background: rgba(22, 119, 255, 0.1);
}

.palette-label {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.palette-sub {
  max-width: 160px;
  overflow: hidden;
  color: rgba(0, 0, 0, 0.45);
  font-size: 12px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.palette-empty {
  padding: 28px 0;
}
</style>
