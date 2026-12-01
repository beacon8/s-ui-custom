<template>
  <a-tooltip :title="label">
    <span
      class="core-dot"
      :class="stateClass"
      role="status"
      :aria-label="label"
    />
  </a-tooltip>
  <a-tooltip :title="$t('ui.restartCore')">
    <a-button
      type="text"
      shape="circle"
      :loading="restarting"
      :aria-label="$t('ui.restartCore')"
      @click="onRestart"
    >
      <template #icon>
        <AppIcon name="restart" />
      </template>
    </a-button>
  </a-tooltip>

  <a-modal
    v-model:open="errorOpen"
    :title="$t('ui.restartFailed')"
    :footer="null"
    :width="560"
  >
    <pre class="core-error">{{ errorDetail }}</pre>
    <a-flex justify="end">
      <a-button
        type="primary"
        @click="copyDetail"
      >
        {{ $t('ui.copyDetail') }}
      </a-button>
    </a-flex>
  </a-modal>
</template>

<script lang="ts" setup>
import { computed, ref, watch } from 'vue'
import { Modal } from 'ant-design-vue'
import { push } from 'notivue'
import { i18n } from '@/locales'
import { useCoreStatus } from '@/composables/useCoreStatus'

const { running, maintenance, restarting, restart, errorDetail } = useCoreStatus()

const label = computed(() => {
  if (running.value === null) return '…'
  if (running.value) return i18n.global.t('ui.coreRunning')
  return maintenance.value ? i18n.global.t('ui.coreMaintenance') : i18n.global.t('ui.coreStopped')
})

const stateClass = computed(() => {
  if (running.value === null) return 'unknown'
  return running.value ? 'up' : 'down'
})

const errorOpen = ref(false)
watch(errorDetail, (v) => {
  if (v) errorOpen.value = true
})

const onRestart = () => {
  Modal.confirm({
    title: i18n.global.t('ui.restartCore'),
    content: i18n.global.t('ui.restartConfirm'),
    okText: i18n.global.t('ui.restartCore'),
    cancelText: i18n.global.t('no'),
    onOk: async () => {
      const ok = await restart()
      if (!ok) errorOpen.value = true
    },
  })
}

const copyDetail = async () => {
  try {
    await navigator.clipboard.writeText(errorDetail.value)
    push.success({ title: i18n.global.t('ui.copied') })
  } catch {
    // Clipboard is unavailable outside a secure context; the text stays
    // selectable in the modal.
  }
}
</script>

<style scoped>
.core-dot {
  display: inline-block;
  width: 8px;
  height: 8px;
  border-radius: 50%;
  background: #d9d9d9;
  vertical-align: middle;
}

.core-dot.up {
  background: #52c41a;
  box-shadow: 0 0 0 3px rgba(82, 196, 26, 0.18);
}

.core-dot.down {
  background: #ff4d4f;
  box-shadow: 0 0 0 3px rgba(255, 77, 79, 0.18);
}

.core-error {
  max-height: 240px;
  margin: 0 0 12px;
  padding: 10px 12px;
  overflow: auto;
  border-radius: 8px;
  background: rgba(0, 0, 0, 0.04);
  font-size: 12px;
  white-space: pre-wrap;
  word-break: break-all;
}
</style>
