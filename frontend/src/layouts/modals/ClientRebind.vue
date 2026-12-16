<template>
  <div class="rebind-panel">
    <div class="rebind-columns">
      <div class="rebind-column">
        <span class="rebind-column-title">{{ $t('rebind.colClientId') }}</span>
        <span class="rebind-column-hint">{{ $t('rebind.colClientIdHint') }}</span>
      </div>
      <div class="rebind-column">
        <span class="rebind-column-title">{{ $t('rebind.colExpected') }}</span>
        <span class="rebind-column-hint">{{ $t('rebind.colExpectedHint') }}</span>
      </div>
      <div class="rebind-column">
        <span class="rebind-column-title">{{ $t('rebind.colOutbound') }}</span>
        <span class="rebind-column-hint">{{ $t('rebind.colOutboundHint') }}</span>
      </div>
    </div>
    <a-textarea
      :value="modelValue"
      :rows="5"
      :placeholder="$t('rebind.placeholder')"
      :disabled="loading || done"
      style="font-family: monospace;"
      @update:value="$emit('update:modelValue', $event)"
    />
    <div class="rebind-format-hint">
      {{ $t('rebind.formatHint') }}
    </div>
    <a-alert
      v-if="parseError"
      type="error"
      show-icon
      :message="parseError"
      class="rebind-alert"
    />
    <a-alert
      v-if="targetError"
      type="warning"
      show-icon
      :message="targetError"
      class="rebind-alert"
    />
    <a-alert
      v-if="precheck"
      type="warning"
      show-icon
      :message="$t('rebind.precheckTitle')"
      :description="`${$t('rebind.precheckSummary', { matched: precheck.matched, changed: precheck.changed })} ${$t('rebind.disconnectRisk')}`"
      class="rebind-alert"
    />
    <a-alert
      v-if="error"
      type="error"
      show-icon
      :message="error"
      class="rebind-alert"
    />
    <a-alert
      v-if="applyState"
      type="info"
      show-icon
      :message="applyState"
      class="rebind-alert"
    />
  </div>
</template>

<script lang="ts">
import type { RebindDryRunResult } from '@/clients/rebind'

export default {
  props: {
    modelValue: { type: String, default: '' },
    parseError: { type: String, default: '' },
    targetError: { type: String, default: '' },
    precheck: { type: Object as () => RebindDryRunResult | null, default: null },
    error: { type: String, default: '' },
    applyState: { type: String, default: '' },
    loading: { type: Boolean, default: false },
    done: { type: Boolean, default: false },
  },
  emits: ['update:modelValue'],
}
</script>

<style scoped>
.rebind-panel {
  margin-bottom: 12px;
}
.rebind-columns {
  display: grid;
  grid-template-columns: repeat(3, minmax(0, 1fr));
  gap: 10px;
  margin-bottom: 8px;
}
.rebind-column {
  display: flex;
  flex-direction: column;
  gap: 2px;
  padding: 8px 10px;
  border: 1px solid rgba(128, 128, 128, 0.2);
  border-radius: 6px;
}
.rebind-column-title {
  font-size: 12px;
  font-weight: 600;
}
.rebind-column-hint {
  font-size: 12px;
  line-height: 18px;
  opacity: 0.65;
}
.rebind-format-hint {
  margin-top: 6px;
  font-size: 12px;
  line-height: 18px;
  opacity: 0.65;
}
.rebind-alert {
  margin-top: 8px;
}
@media (max-width: 575px) {
  .rebind-columns {
    grid-template-columns: minmax(0, 1fr);
  }
}
</style>
