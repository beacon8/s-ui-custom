<template>
  <a-modal
    :open="visible"
    :width="760"
    :title="$t('main.backup.title')"
    :footer="null"
    @cancel="model.visible = false"
  >
    <DatabaseAdminPanel @restore="model.visible = false" />
  </a-modal>
</template>

<script setup lang="ts">
import DatabaseAdminPanel from '@/components/DatabaseAdminPanel.vue'

// The dialog handle the parent owns and this modal closes.
interface ModalControl {
  visible: boolean
}

// The parent owns the object and this component edits it in place, so it is a
// model rather than a plain prop.
const model = defineModel<ModalControl>('control', { required: true })

defineProps<{
  visible: boolean
}>()
</script>
