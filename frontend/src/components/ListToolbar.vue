<template>
  <div class="list-toolbar">
    <a-input
      v-if="searchable"
      :value="modelValue"
      allow-clear
      :placeholder="placeholder || $t('ui.searchPlaceholder')"
      class="list-search"
      @update:value="(v: string) => emit('update:modelValue', v)"
    >
      <template #prefix>
        <AppIcon name="magnify" />
      </template>
    </a-input>
    <slot name="filters" />
    <slot />
    <span class="list-toolbar-spacer" />
    <span
      v-if="count !== undefined"
      class="list-count"
    >{{ count }}</span>
    <slot name="actions" />
  </div>
</template>

<script lang="ts" setup>
withDefaults(defineProps<{
  modelValue?: string
  placeholder?: string
  count?: number | string
  searchable?: boolean
}>(), {
  modelValue: '',
  placeholder: '',
  count: undefined,
  searchable: true,
})

const emit = defineEmits<{ 'update:modelValue': [value: string] }>()
</script>

<style scoped>
.list-toolbar {
  display: flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 12px;
  margin-bottom: 12px;
}

.list-search {
  width: 260px;
  max-width: 100%;
}

.list-toolbar-spacer {
  flex: 1;
}

.list-count {
  color: rgba(0, 0, 0, 0.45);
  font-size: 12px;
  white-space: nowrap;
}

@media (max-width: 600px) {
  .list-search {
    width: 100%;
  }
}
</style>
