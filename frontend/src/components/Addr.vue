<template>
  <a-row :gutter="[12, 12]">
    <a-col
      :xs="24"
      :sm="12"
      :md="8"
    >
      <a-form-item
        :label="$t('in.lineName')"
        style="margin-bottom: 0;"
      >
        <a-input
          v-model:value="addr.remark"
          required
          :status="nameError ? 'error' : undefined"
          :placeholder="$t('in.lineNamePlaceholder')"
        />
        <div
          v-if="nameError"
          class="addr-error"
        >{{ nameError }}</div>
      </a-form-item>
    </a-col>
    <a-col
      :xs="24"
      :sm="12"
      :md="8"
    >
      <a-form-item
        :label="$t('in.exportAddr')"
        style="margin-bottom: 0;"
      >
        <a-input
          v-model:value="addr.server"
          required
          :status="serverError ? 'error' : undefined"
        />
        <div v-if="serverError" class="addr-error">{{ serverError }}</div>
      </a-form-item>
    </a-col>
    <a-col
      :xs="24"
      :sm="12"
      :md="8"
    >
      <a-form-item
        :label="$t('in.exportPort')"
        style="margin-bottom: 0;"
      >
        <a-input-number
          v-model:value="addr.server_port"
          style="width: 100%;"
          required
          :status="portError ? 'error' : undefined"
        />
        <div v-if="portError" class="addr-error">{{ portError }}</div>
      </a-form-item>
    </a-col>
  </a-row>
  <OutTLS
    v-if="optionTLS"
    :outbound="addr"
  />
  <a-flex
    v-if="hasTls"
    justify="end"
    style="margin-top: 12px;"
  >
    <a-button
      type="default"
      size="small"
      @click="toggleTLS"
    >
      {{ optionTLS ? $t('in.disableAddrTls') : $t('in.enableAddrTls') }}
    </a-button>
  </a-flex>
</template>

<script setup lang="ts">
import { computed } from 'vue'
import OutTLS from '@/components/tls/OutTLS.vue'
import { Addr } from '@/types/inbounds'
import { oTls } from '@/types/tls'

// The address row this form edits. The TLS switch stores the outbound TLS
// block itself, which OutTLS then fills in.
interface AddrData {
  server: string
  server_port: number
  remark?: string
  tls?: oTls
}

// The parent owns the object and this component edits it in place, so it is a
// model rather than a plain prop.
const model = defineModel<Addr>('addr', { required: true })

// Addr declares tls as a flag while the form keeps the TLS block there, so
// narrow once here. The computed returns the same object, so edits still reach
// the parent.
const addr = computed(() => model.value as unknown as AddrData)

defineProps<{
  hasTls: boolean
  serverError?: string
  portError?: string
  nameError?: string
}>()

const optionTLS = computed(() => addr.value.tls != undefined)

function toggleTLS() {
  if (optionTLS.value) {
    addr.value.tls = undefined
  } else {
    addr.value.tls = { enabled: true }
  }
}
</script>

<style scoped>
.addr-error {
  margin-top: 4px;
  color: #ff4d4f;
  font-size: 12px;
  line-height: 1.4;
}
</style>
