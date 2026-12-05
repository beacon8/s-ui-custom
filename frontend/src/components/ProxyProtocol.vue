<template>
  <a-card
    size="small"
    :title="$t('in.proxyProtocol')"
    style="margin-top: 12px;"
  >
    <a-form-item
      :label="$t('in.proxyProtocolMode')"
      style="margin-bottom: 12px;"
    >
      <a-radio-group
        v-model:value="mode"
        button-style="solid"
      >
        <a-radio-button value="off">
          {{ $t('in.proxyProtocolModeOff') }}
        </a-radio-button>
        <a-radio-button value="strict">
          {{ $t('in.proxyProtocolModeStrict') }}
        </a-radio-button>
        <a-radio-button value="auto">
          {{ $t('in.proxyProtocolModeAuto') }}
        </a-radio-button>
      </a-radio-group>
      <div
        v-if="mode === 'auto'"
        class="proxy-hint"
      >
        {{ $t('in.proxyProtocolAutoHint') }}
      </div>
      <div
        v-else-if="mode === 'strict'"
        class="proxy-hint"
      >
        {{ $t('in.proxyProtocolStrictHint') }}
      </div>
    </a-form-item>
    <template v-if="mode !== 'off'">
      <a-form-item
        :label="$t('in.proxyProtocolTrusted')"
        :extra="$t('in.proxyProtocolTrustedHint')"
      >
        <a-select
          v-model:value="trustedCidrs"
          mode="tags"
          :placeholder="'203.0.113.0/24'"
          :token-separators="[',', ' ']"
          style="width: 100%;"
        />
        <div
          v-if="trustsAllSources"
          class="proxy-hint is-warning"
        >
          {{ $t('in.proxyProtocolTrustAllHint') }}
        </div>
      </a-form-item>
      <a-form-item
        :label="$t('in.proxyProtocolTimeout')"
        :extra="$t('in.proxyProtocolTimeoutHint')"
        style="margin-bottom: 0;"
      >
        <a-input-number
          v-model:value="headerTimeout"
          :min="1"
          :max="60"
          addon-after="s"
          style="width: 100%;"
        />
      </a-form-item>
      <a-alert
        v-if="trustedCidrs.length === 0"
        type="warning"
        show-icon
        :message="$t('in.proxyProtocolEmpty')"
        style="margin-top: 12px;"
      />
    </template>
  </a-card>
</template>

<script lang="ts">
/* eslint-disable vue/no-mutating-props -- the inbound form is one object edited in place by every section, like Listen/Transport */
import { defineComponent } from 'vue'
import type { PropType } from 'vue'
import type { Inbound, ProxyProtocolMode } from '@/types/inbounds'
import { proxyProtocolDefaults, proxyProtocolMode, trustsAllIPv4 } from '@/utils/proxyProtocol'

export default defineComponent({
  name: 'ProxyProtocolOptions',
  props: {
    data: { type: Object as PropType<Inbound>, required: true },
  },
  computed: {
    mode: {
      get(): ProxyProtocolMode {
        return proxyProtocolMode(this.data.proxyProtocol)
      },
      set(value: ProxyProtocolMode) {
        this.data.proxyProtocol = {
          ...proxyProtocolDefaults(this.data.proxyProtocol),
          mode: value,
          enabled: value !== 'off',
        }
      },
    },
    trustedCidrs: {
      get(): string[] {
        return this.data.proxyProtocol?.trustedCidrs ?? []
      },
      set(value: string[]) {
        this.data.proxyProtocol = { ...proxyProtocolDefaults(this.data.proxyProtocol), trustedCidrs: value }
      },
    },
    headerTimeout: {
      get(): number {
        return this.data.proxyProtocol?.headerTimeout && this.data.proxyProtocol.headerTimeout > 0
          ? this.data.proxyProtocol.headerTimeout
          : 5
      },
      set(value: number | null) {
        const timeout = value && value > 0 ? Math.floor(value) : 5
        this.data.proxyProtocol = { ...proxyProtocolDefaults(this.data.proxyProtocol), headerTimeout: timeout }
      },
    },
    trustsAllSources(): boolean {
      return trustsAllIPv4(this.trustedCidrs)
    },
  },
})
</script>

<style scoped>
.proxy-hint {
  margin-top: 6px;
  color: rgba(0, 0, 0, 0.45);
  font-size: 12px;
  line-height: 1.5;
}
.proxy-hint.is-warning {
  color: #b45309;
}
</style>
