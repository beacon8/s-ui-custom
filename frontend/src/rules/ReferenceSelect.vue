<template>
  <a-select v-model:value="value" v-bind="bindings" />
</template>

<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { basicsHidden, useBasicsOptions } from '@/basics/useBasicsOptions'
import { isPlainObject } from '@/clients/basicsSection'
import { getConfigSection } from '@/clients/configSections'
import { i18n } from '@/locales'
import { firstRuleOutbound, useRuleLookup } from './lookups'

const props = withDefaults(defineProps<{
  kind: 'outbound' | 'inbound' | 'client' | 'dns' | 'httpClient'
  active?: boolean
  preferInboundWhenEmpty?: boolean
}>(), { active: true })
const value = defineModel<string | (string | number)[]>('value')
const selected = () => (Array.isArray(value.value) ? value.value : [value.value])
  .filter((tag): tag is string => typeof tag === 'string' && !!tag)
const useInboundFallback = ref(false)
const remote = useBasicsOptions(props.kind === 'httpClient' ? 'outbound' : props.kind, selected,
  () => props.active && props.kind !== 'httpClient' && !useInboundFallback.value)
const inboundFallback = props.preferInboundWhenEmpty
  ? useBasicsOptions('inbound', selected, () => props.active && useInboundFallback.value)
  : undefined
const sourceLookup = inboundFallback ? useRuleLookup(() => props.active) : undefined
const currentSource = () => useInboundFallback.value && inboundFallback ? inboundFallback.value : remote.value
let typed = ''

function preferredDropdown(open: boolean) {
  if (!open) {
    sourceLookup?.cancelLookup()
    currentSource().onDropdownVisibleChange(false)
    return
  }
  typed = ''
  void sourceLookup?.runLookup(firstRuleOutbound, outbound => {
    useInboundFallback.value = !outbound
    const source = currentSource()
    source.onDropdownVisibleChange(true)
    if (typed) source.onSearch(typed)
  })
}

function preferredSearch(text: string) {
  typed = text
  if (!sourceLookup?.lookupLoading.value) currentSource().onSearch(text)
}

const httpTags = ref<string[]>([])
const loading = ref(false)
const error = ref('')
let loaded = false
let request = 0
const cancel = () => { request++; loading.value = false }
const onVisibility = () => { if (basicsHidden()) cancel() }
const loadHttpTags = async (open: boolean) => {
  if (!open || !props.active || basicsHidden() || loaded || loading.value) return
  const current = ++request
  loading.value = true
  error.value = ''
  try {
    const msg = await getConfigSection<unknown>('basics')
    if (current !== request || !props.active || basicsHidden()) return
    const section = msg.obj?.value
    if (!msg.success || !isPlainObject(section) || (section.http_clients !== undefined && !Array.isArray(section.http_clients))) {
      error.value = msg.msg || i18n.global.t('failed')
      return
    }
    httpTags.value = (section.http_clients as unknown[] | undefined ?? []).flatMap(row =>
      isPlainObject(row) && typeof row.tag === 'string' && row.tag ? [row.tag] : [],
    )
    loaded = true
  } finally {
    if (current === request) loading.value = false
  }
}

const bindings = computed(() => props.kind === 'httpClient' ? {
  showSearch: true,
  options: [...new Set([...selected(), ...httpTags.value])].map(tag => ({ label: tag, value: tag })),
  loading: loading.value,
  notFoundContent: error.value || i18n.global.t('basic.httpClient.none'),
  onDropdownVisibleChange: loadHttpTags,
} : sourceLookup ? {
  ...currentSource(),
  loading: currentSource().loading || sourceLookup.lookupLoading.value,
  onDropdownVisibleChange: preferredDropdown,
  onSearch: preferredSearch,
} : remote.value)

if (props.kind === 'httpClient') {
  onMounted(() => document.addEventListener('visibilitychange', onVisibility))
  onBeforeUnmount(() => {
    cancel()
    document.removeEventListener('visibilitychange', onVisibility)
  })
  watch(() => props.active, active => {
    if (active) return
    cancel()
    httpTags.value = []
    error.value = ''
    loaded = false
  })
}
</script>
