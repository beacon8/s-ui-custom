<template>
  <a-layout-header style="padding: 0 16px; display: flex; align-items: center; justify-content: space-between;">
    <a-button
      v-if="isMobile"
      type="text"
      :aria-label="$t('a11y.menu')"
      @click="$emit('toggleDrawer')"
    >
      <template #icon>
        <AppIcon name="menu" />
      </template>
    </a-button>
    <span
      v-else
      style="width: 0;"
    />

    <a-typography-title
      :level="4"
      class="app-title"
      :style="{ textAlign: titleAlign }"
    >
      {{ $t(<string>route.name) }}
    </a-typography-title>

    <a-space align="center">
      <CoreStatus />
      <a-tooltip :title="$t('ui.commandPalette')">
        <a-button
          type="text"
          shape="circle"
          :aria-label="$t('ui.commandPalette')"
          @click="openPalette"
        >
          <template #icon>
            <AppIcon name="magnify" />
          </template>
        </a-button>
      </a-tooltip>

      <a-tooltip
        v-if="maintenance"
        :title="$t('setting.maintenanceOnHint')"
      >
        <a-tag color="warning">
          <template #icon>
            <AppIcon name="wrench" />
          </template>
          {{ $t('setting.maintenance') }}
        </a-tag>
      </a-tooltip>

      <a-tooltip
        v-if="update && !isMobile"
        :title="$t('update.hint', { current: update.current })"
      >
        <a-tag
          color="processing"
          style="cursor: pointer;"
          @click="Data().updateVisible = true"
        >
          <template #icon>
            <AppIcon name="update" />
          </template>
          {{ $t('update.available', { version: update.latest }) }}
        </a-tag>
      </a-tooltip>

      <a-tooltip
        v-if="!isMobile"
        :title="$t('donate')"
      >
        <a-button
          type="text"
          shape="circle"
          :aria-label="$t('donate')"
          href="https://donate.alireza0.dev"
          target="_blank"
          rel="noopener"
        >
          <template #icon>
            <AppIcon
              name="heart"
              color="red"
            />
          </template>
        </a-button>
      </a-tooltip>

      <a-dropdown trigger="click">
        <a-button
          type="text"
          shape="circle"
          :aria-label="$t('a11y.language')"
        >
          <template #icon>
            <AppIcon name="translate" />
          </template>
        </a-button>
        <template #overlay>
          <a-menu :selected-keys="[i18nLocale]">
            <a-menu-item
              v-for="lang in languages"
              :key="lang.value"
              @click="changeLocale(lang.value)"
            >
              {{ lang.title }}
            </a-menu-item>
          </a-menu>
        </template>
      </a-dropdown>

      <a-dropdown trigger="click">
        <a-button
          type="text"
          shape="circle"
          :aria-label="$t('a11y.theme')"
        >
          <template #icon>
            <AppIcon name="theme-light-dark" />
          </template>
        </a-button>
        <template #overlay>
          <a-menu :selected-keys="[activeThemeKey]">
            <a-menu-item
              v-for="th in themes"
              :key="th.value"
              @click="changeTheme(th.value)"
            >
              <a-space>
                <AppIcon :name="th.icon" />
                <span>{{ $t(`theme.${th.value}`) }}</span>
              </a-space>
            </a-menu-item>
          </a-menu>
        </template>
      </a-dropdown>
    </a-space>
  </a-layout-header>
</template>

<script lang="ts" setup>
import CoreStatus from '@/components/CoreStatus.vue'

const openPalette = () => window.dispatchEvent(new Event('open-command-palette'))
import { useRoute } from 'vue-router'
import { useI18n } from 'vue-i18n'
import { languages } from '@/locales'
import { useThemeSwitcher } from '@/composables/useThemeSwitcher'
import { computed } from 'vue'
import Data from '@/store/modules/data'

defineProps<{ isMobile: boolean }>()
defineEmits<{ toggleDrawer: [] }>()

const route = useRoute()
const { locale: i18nLocale } = useI18n()
const { themes, changeTheme, isActiveTheme } = useThemeSwitcher()

// Pages can opt into a start-aligned title; every other page stays centered.
const titleAlign = computed((): 'start' | 'center' =>
  String(route.meta.titleAlign ?? '') === 'start' ? 'start' : 'center'
)

const activeThemeKey = computed(() => themes.find(t => isActiveTheme(t.value))?.value ?? 'system')

const changeLocale = (l: string) => {
  i18nLocale.value = l
  localStorage.setItem('locale', l)
  window.location.reload()
}
const maintenance = computed((): boolean => Data().maintenance)
const update = computed(() => Data().update)
</script>

<style scoped>
.app-title {
  flex: 1;
  min-width: 0;
  margin: 0;
  overflow: hidden;
  white-space: nowrap;
  text-overflow: ellipsis;
}

@media (max-width: 767px) {
  .app-title {
    font-size: 16px !important;
    padding-inline: 8px;
  }
}
</style>
