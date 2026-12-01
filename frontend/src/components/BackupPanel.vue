<template>
  <a-card :bordered="false">
    <a-alert
      type="info"
      show-icon
      :message="$t('ui.backupHint')"
      class="backup-hint"
    />

    <a-form layout="vertical">
      <a-form-item :label="$t('ui.excludeLabel')">
        <a-checkbox-group v-model:value="exclude">
          <a-checkbox value="stats">
            {{ $t('main.backup.exclStats') }}
          </a-checkbox>
          <a-checkbox value="changes">
            {{ $t('main.backup.exclChanges') }}
          </a-checkbox>
        </a-checkbox-group>
      </a-form-item>

      <a-space
        wrap
        :size="12"
      >
        <a-button
          type="primary"
          @click="download"
        >
          <template #icon>
            <AppIcon name="download" />
          </template>
          {{ $t('ui.downloadBackup') }}
        </a-button>
        <a-button @click="restore">
          <template #icon>
            <AppIcon name="upload" />
          </template>
          {{ $t('ui.restoreBackup') }}
        </a-button>
        <a-button @click="downloadConfig">
          {{ $t('main.backup.sbConfig') }}
        </a-button>
      </a-space>
    </a-form>

    <a-descriptions
      :column="1"
      size="small"
      class="backup-meta"
    >
      <a-descriptions-item :label="$t('ui.lastBackup')">
        {{ lastBackupText }}
      </a-descriptions-item>
      <a-descriptions-item :label="$t('ui.backupTab')">
        {{ $t('ui.backupSchedule') }}
      </a-descriptions-item>
    </a-descriptions>
  </a-card>
</template>

<script lang="ts" setup>
import { computed, ref } from 'vue'
import { Modal } from 'ant-design-vue'
import HttpUtils from '@/plugins/httputil'
import { i18n } from '@/locales'

const exclude = ref<string[]>(['stats', 'changes'])
const lastBackup = ref<number>(Number(localStorage.getItem('lastBackupAt') ?? 0))

const lastBackupText = computed(() => {
  if (!lastBackup.value) return i18n.global.t('ui.never')
  return new Date(lastBackup.value).toLocaleString()
})

const download = () => {
  const option = exclude.value.length > 0 ? '?exclude=' + exclude.value.join(',') : ''
  lastBackup.value = Date.now()
  localStorage.setItem('lastBackupAt', String(lastBackup.value))
  window.location.href = 'api/getdb' + option
}

const downloadConfig = () => {
  window.location.href = 'api/singbox-config'
}

const restore = () => {
  Modal.confirm({
    title: i18n.global.t('ui.restoreBackup'),
    content: i18n.global.t('ui.backupHint'),
    okText: i18n.global.t('ui.restoreBackup'),
    cancelText: i18n.global.t('no'),
    okType: 'danger',
    onOk: pickFile,
  })
}

const pickFile = () => {
  const input = document.createElement('input')
  input.type = 'file'
  input.accept = '.db'
  input.addEventListener('change', async (event: Event) => {
    const file = (event.target as HTMLInputElement).files?.[0]
    if (!file) return
    const formData = new FormData()
    formData.append('db', file)
    const msg = await HttpUtils.post('api/importdb', formData, {
      headers: { 'Content-Type': 'multipart/form-data' },
    })
    if (msg.success) {
      await new Promise(resolve => setTimeout(resolve, 1000))
      location.reload()
    }
  })
  input.click()
}
</script>

<style scoped>
.backup-hint {
  margin-bottom: 16px;
}

.backup-meta {
  margin-top: 20px;
}
</style>
