<template>
  <div class="import-panel">
    <a-tabs
      v-model:activeKey="platform"
      class="import-tabs"
    >
      <a-tab-pane
        key="ios"
        tab="iOS 苹果"
      >
        <ul class="app-list">
          <li
            v-for="item in ios"
            :key="'ios-' + item.name"
            class="app-row"
          >
            <span
              class="app-icon"
              aria-hidden="true"
            >{{ item.icon }}</span>
            <div class="app-copy">
              <div class="app-name">{{ item.name }}</div>
              <div class="app-hint">{{ item.hint }}</div>
            </div>
            <div class="app-actions">
              <CustomerCopyButton
                size="small"
                :text="groupSubUrl"
                label="复制订阅地址"
                :aria-label="'复制 ' + item.name + ' 订阅地址'"
              />
              <a-button
                v-if="allowedImport(item)"
                type="primary"
                size="small"
                :href="allowedImport(item)"
                :aria-label="'用 ' + item.name + ' 一键导入整组订阅'"
              >
                一键导入
              </a-button>
            </div>
          </li>
        </ul>
        <a-empty
          v-if="!ios.length"
          description="暂无可用导入方式"
        />
      </a-tab-pane>
      <a-tab-pane
        key="android"
        tab="安卓 Android"
      >
        <ul class="app-list">
          <li
            v-for="item in android"
            :key="'android-' + item.name"
            class="app-row"
          >
            <span
              class="app-icon"
              aria-hidden="true"
            >{{ item.icon }}</span>
            <div class="app-copy">
              <div class="app-name">{{ item.name }}</div>
              <div class="app-hint">{{ item.hint }}</div>
            </div>
            <div class="app-actions">
              <CustomerCopyButton
                size="small"
                :text="groupSubUrl"
                label="复制订阅地址"
                :aria-label="'复制 ' + item.name + ' 订阅地址'"
              />
              <a-button
                v-if="allowedImport(item)"
                type="primary"
                size="small"
                :href="allowedImport(item)"
                :aria-label="'用 ' + item.name + ' 一键导入整组订阅'"
              >
                一键导入
              </a-button>
            </div>
          </li>
        </ul>
        <a-empty
          v-if="!android.length"
          description="暂无可用导入方式"
        />
      </a-tab-pane>
    </a-tabs>
  </div>
</template>

<script lang="ts" setup>
import { ref } from 'vue'
import CustomerCopyButton from './CustomerCopyButton.vue'

interface CustomerApp {
  name: string
  hint: string
  import: string
  hasLink: boolean
  icon: string
}

defineProps<{
  groupSubUrl: string
  ios: CustomerApp[]
  android: CustomerApp[]
}>()

const platform = ref('ios')

// Only the three schemes the page advertises may become an href; anything
// else is copied as a URL instead of being offered as a one-tap import.
function allowedImport(app: CustomerApp): string {
  if (!app.hasLink || !app.import) return ''
  try {
    const parsed = new URL(app.import)
    if (!['clash:', 'sing-box:', 'stash:'].includes(parsed.protocol)) return ''
    return app.import
  } catch {
    return ''
  }
}
</script>

<style scoped>
.import-tabs :deep(.ant-tabs-nav) {
  margin-bottom: 8px;
}
.app-list {
  margin: 0;
  padding: 0;
  list-style: none;
}
.app-row {
  display: flex;
  align-items: center;
  gap: 12px;
  padding: 10px 0;
  border-bottom: 1px solid #f0f0f0;
}
.app-row:last-child {
  border-bottom: 0;
}
.app-icon {
  display: inline-flex;
  width: 28px;
  height: 28px;
  flex: none;
  align-items: center;
  justify-content: center;
  border-radius: 6px;
  background: #f5f5f5;
  font-size: 15px;
}
.app-copy {
  min-width: 0;
  flex: 1 1 auto;
}
.app-name {
  font-size: 14px;
  font-weight: 500;
  overflow-wrap: anywhere;
}
.app-hint {
  margin-top: 1px;
  color: rgba(0, 0, 0, 0.45);
  font-size: 12px;
  overflow-wrap: anywhere;
}
.app-actions {
  display: flex;
  flex: none;
  flex-wrap: wrap;
  gap: 6px;
  justify-content: flex-end;
}
@media (max-width: 640px) {
  .app-row {
    flex-wrap: wrap;
  }
  .app-actions {
    width: 100%;
    justify-content: flex-start;
  }
}
</style>
