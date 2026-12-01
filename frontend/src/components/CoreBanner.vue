<template>
  <div
    v-if="running === false"
    class="core-banner"
    role="alert"
  >
    <span class="core-banner-text">
      <strong>{{ maintenance ? $t('ui.coreMaintenance') : $t('ui.coreStopped') }}</strong>
    </span>
    <a-button
      size="small"
      type="primary"
      :loading="restarting"
      @click="onRestart"
    >
      {{ $t('ui.restartCore') }}
    </a-button>
  </div>
</template>

<script lang="ts" setup>
import { Modal } from 'ant-design-vue'
import { i18n } from '@/locales'
import { useCoreStatus } from '@/composables/useCoreStatus'

const { running, maintenance, restarting, restart } = useCoreStatus()

const onRestart = () => {
  Modal.confirm({
    title: i18n.global.t('ui.restartCore'),
    content: i18n.global.t('ui.restartConfirm'),
    okText: i18n.global.t('ui.restartCore'),
    cancelText: i18n.global.t('no'),
    onOk: () => restart(),
  })
}
</script>

<style scoped>
.core-banner {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  padding: 8px 16px;
  border-bottom: 1px solid rgba(255, 77, 79, 0.25);
  background: rgba(255, 77, 79, 0.08);
  font-size: 13px;
}

.core-banner-text {
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
</style>
