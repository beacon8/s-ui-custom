<template>
  <a-button
    :type="type"
    :size="size"
    :block="block"
    :disabled="disabled || !text"
    :class="['copy-button', { 'is-copied': copied }]"
    :aria-label="ariaLabel || `复制${label}`"
    @click.stop="onCopy"
  >
    <span class="copy-label">
      <span
        class="copy-ghost"
        aria-hidden="true"
      >{{ label }}</span>
      <span
        class="copy-ghost"
        aria-hidden="true"
      >✓ 已复制</span>
      <span class="copy-live">{{ copied ? '✓ 已复制' : label }}</span>
    </span>
  </a-button>
</template>

<script lang="ts" setup>
import { computed, onBeforeUnmount } from 'vue'
import { message } from 'ant-design-vue'
import { activeCopyId, nextCopyId, showCopied, writeClipboard } from './copy'

const props = withDefaults(defineProps<{
  text: string
  label: string
  ariaLabel?: string
  type?: 'primary' | 'default' | 'dashed' | 'text' | 'link'
  size?: 'large' | 'middle' | 'small'
  block?: boolean
  disabled?: boolean
}>(), {
  ariaLabel: '',
  type: 'default',
  size: 'middle',
  block: false,
  disabled: false,
})

const id = nextCopyId()
const copied = computed(() => activeCopyId.value === id)

onBeforeUnmount(() => {
  if (activeCopyId.value === id) activeCopyId.value = 0
})

async function onCopy(): Promise<void> {
  if (!props.text) {
    message.error('复制失败，请手动选择链接复制')
    return
  }
  const ok = await writeClipboard(props.text)
  if (!ok) {
    message.error('复制失败，请手动选择链接复制')
    return
  }
  showCopied(id)
}
</script>

<style scoped>
.copy-button {
  /* The button keeps the width of its longest label so the confirmation
     never shifts the surrounding layout. */
  text-align: center;
}
.copy-label {
  display: inline-grid;
  align-items: center;
  justify-items: center;
}
.copy-label > .copy-ghost,
.copy-label > .copy-live {
  grid-area: 1 / 1;
}
.copy-ghost {
  visibility: hidden;
  pointer-events: none;
  white-space: nowrap;
}
.copy-live {
  white-space: nowrap;
}
</style>
