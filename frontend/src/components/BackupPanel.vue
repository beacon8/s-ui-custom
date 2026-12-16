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

    <DatabaseAdminPanel class="backup-admin" />
  </a-card>
</template>

<script lang="ts" setup>
import { computed, ref } from 'vue'
import { i18n } from '@/locales'
import { pickBackupFile } from '@/utils/restoreBackup'
import DatabaseAdminPanel from '@/components/DatabaseAdminPanel.vue'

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
  pickBackupFile()
}
</script>

<style scoped>
.backup-hint {
  margin-bottom: 16px;
}

.backup-meta {
  margin-top: 20px;
}

.backup-admin {
  margin-top: 20px;
}
</style>
