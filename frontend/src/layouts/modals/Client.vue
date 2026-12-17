<template>
  <a-modal
    :open="visible"
    :width="800"
    :body-style="{ padding: 0 }"
    wrap-class-name="client-modal"
    @cancel="closeModal"
  >
    <template #title>
      <div class="client-modal-title">
        <span>{{ title === 'edit' ? $t('client.editTitle') : $t('client.addTitle') }}</span>
        <span
          v-if="dirty"
          class="unsaved-chip"
        >{{ $t('ui.unsaved') }}</span>
      </div>
    </template>
    <a-skeleton
      v-if="loading"
      class="client-loading"
      active
      :paragraph="{ rows: 6 }"
    />
    <div :hidden="loading">
      <a-tabs
        v-model:activeKey="tab"
        class="client-tabs"
        :destroy-inactive-tab-pane="false"
      >
        <a-tab-pane
          key="t1"
          :tab="$t('client.basics')"
        >
          <div class="client-pane">
            <a-form
              layout="vertical"
              class="client-form"
            >
              <!-- 基础信息：名称占主列，组次之，启用与文字成组；描述与备注并排 -->
              <section class="form-group">
                <div class="form-group-title">
                  {{ $t('client.info') }}
                </div>
                <a-row :gutter="[16, 16]">
                  <a-col
                    :xs="24"
                    :sm="24"
                    :md="12"
                  >
                    <a-form-item :label="$t('client.name')">
                      <a-input v-model:value="client.name" />
                    </a-form-item>
                  </a-col>
                  <a-col
                    :xs="24"
                    :sm="12"
                    :md="7"
                  >
                    <a-form-item :label="$t('client.group')">
                      <a-auto-complete
                        v-model:value="client.group"
                        :options="groupSelectOptions"
                        @search="onGroupSearch"
                        @popup-scroll="onGroupPopupScroll"
                        style="width: 100%"
                        allow-clear
                      />
                    </a-form-item>
                  </a-col>
                  <a-col
                    :xs="24"
                    :sm="12"
                    :md="5"
                  >
                    <a-form-item
                      :label="$t('enable')"
                      class="enable-item"
                    >
                      <div class="switch-field">
                        <a-switch
                          v-model:checked="client.enable"
                          :aria-label="$t('enable')"
                        />
                        <span aria-hidden="true">{{ $t('enable') }}</span>
                      </div>
                    </a-form-item>
                  </a-col>
                </a-row>
                <a-row :gutter="[16, 16]">
                  <a-col
                    :xs="24"
                    :sm="12"
                  >
                    <a-form-item :label="$t('client.desc')">
                      <a-input v-model:value="client.desc" />
                    </a-form-item>
                  </a-col>
                  <a-col
                    :xs="24"
                    :sm="12"
                  >
                    <a-form-item :label="$t('client.remark')">
                      <a-input v-model:value="client.remark" />
                    </a-form-item>
                  </a-col>
                </a-row>
              </section>

              <!-- 使用限制：桌面统一双列，开关与条件字段跟随所属主字段 -->
              <section class="form-group">
                <div class="form-group-title">
                  {{ $t('client.usageLimit') }}
                </div>
                <div class="usage-grid">
                  <div class="usage-cell">
                    <a-form-item :label="$t('stats.volume')">
                      <a-input-number
                        v-model:value="Volume"
                        :min="0"
                        addon-after="GiB"
                        style="width: 100%"
                      />
                    </a-form-item>
                    <div class="inline-toggle">
                      <a-switch v-model:checked="autoReset" />
                      <span>{{ $t('client.autoReset') }}</span>
                    </div>
                    <a-form-item
                      v-if="autoReset"
                      :label="$t('client.resetDays')"
                      class="inline-setting"
                    >
                      <a-input-number
                        v-model:value="resetDays"
                        :min="1"
                        style="width: 100%"
                      />
                    </a-form-item>
                  </div>

                  <div class="usage-cell">
                    <DatePick
                      v-if="!(delayStart && !autoReset)"
                      :label="$t('client.expiry')"
                      :expiry="expDate"
                      :placeholder="$t('unlimited')"
                      @submit="setDate"
                    />
                    <a-form-item
                      v-else
                      :label="$t('client.expiry')"
                    >
                      <div class="muted-control">
                        {{ $t('client.delayStartHint') }}
                      </div>
                    </a-form-item>
                    <div class="inline-toggle">
                      <a-switch
                        v-model:checked="delayStart"
                        :disabled="client.up + client.down > 0"
                      />
                      <span>{{ $t('client.delayStart') }}</span>
                    </div>
                    <a-form-item
                      v-if="delayStart && !autoReset"
                      :label="$t('client.resetDays')"
                      class="inline-setting"
                    >
                      <a-input-number
                        v-model:value="resetDays"
                        :min="1"
                        style="width: 100%"
                      />
                    </a-form-item>
                    <div
                      v-if="delayStart && autoReset"
                      class="inline-hint"
                    >
                      {{ $t('client.delayStartHint') }}
                    </div>
                  </div>

                  <div class="usage-cell">
                    <a-form-item :label="$t('client.maxConns')">
                      <a-input-number
                        v-model:value="maxConns"
                        :min="0"
                        :placeholder="$t('unlimited')"
                        style="width: 100%"
                      />
                    </a-form-item>
                  </div>

                  <div class="usage-cell">
                    <a-form-item
                      :label="$t('client.ipLimit')"
                      :extra="$t('client.ipLimitHint')"
                      class="ip-limit-item"
                    >
                      <a-input-number
                        v-model:value="ipLimit"
                        :min="0"
                        :placeholder="$t('unlimited')"
                        style="width: 100%"
                      />
                    </a-form-item>
                  </div>

                  <div class="usage-cell usage-cell-wide">
                    <div class="rate-grid">
                      <a-form-item :label="$t('client.upRate')">
                        <a-input-number
                          v-model:value="upMbps"
                          :min="0"
                          :max="17179"
                          :step="1"
                          placeholder="0"
                          addon-after="Mbps"
                          style="width: 100%"
                        />
                      </a-form-item>
                      <a-form-item :label="$t('client.downRate')">
                        <a-input-number
                          v-model:value="downMbps"
                          :min="0"
                          :max="17179"
                          :step="1"
                          placeholder="0"
                          addon-after="Mbps"
                          style="width: 100%"
                        />
                      </a-form-item>
                    </div>
                    <div class="field-hint">
                      {{ $t('client.rateHint') }}
                    </div>

                    <!-- 动态下载限速：紧邻固定下载限速 -->
                    <div class="inline-toggle dynamic-switch">
                      <a-switch
                        v-model:checked="dynamicDownEnabled"
                        :aria-label="$t('client.dynamicDown')"
                      />
                      <span>{{ $t('client.dynamicDown') }}</span>
                    </div>

                    <template v-if="dynamicDownEnabled">
                      <div class="dynamic-grid">
                        <a-form-item :label="$t('client.dynamicThreshold')">
                          <a-input-number
                            v-model:value="dynamicThreshold"
                            :min="1"
                            :max="17179"
                            :step="1"
                            :precision="0"
                            addon-after="Mbps"
                            :status="dynamicError ? 'error' : ''"
                            style="width: 100%"
                          />
                        </a-form-item>
                        <a-form-item :label="$t('client.dynamicTriggerSeconds')">
                          <div class="duration-field">
                            <a-input-number
                              v-model:value="dynamicTriggerValue"
                              :min="0"
                              :step="1"
                              :precision="2"
                              :status="dynamicError ? 'error' : ''"
                              style="flex: 1; min-width: 0;"
                            />
                            <a-select
                              v-model:value="dynamicTriggerUnit"
                              :options="durationUnits"
                              style="width: 104px; flex: none;"
                            />
                          </div>
                        </a-form-item>
                        <a-form-item :label="$t('client.dynamicLimit')">
                          <a-input-number
                            v-model:value="dynamicLimit"
                            :min="1"
                            :max="17179"
                            :step="1"
                            :precision="0"
                            addon-after="Mbps"
                            :status="dynamicError ? 'error' : ''"
                            style="width: 100%"
                          />
                        </a-form-item>
                        <a-form-item :label="$t('client.dynamicLimitSeconds')">
                          <div class="duration-field">
                            <a-input-number
                              v-model:value="dynamicLimitValue"
                              :min="0"
                              :step="1"
                              :precision="2"
                              :status="dynamicError ? 'error' : ''"
                              style="flex: 1; min-width: 0;"
                            />
                            <a-select
                              v-model:value="dynamicLimitUnit"
                              :options="durationUnits"
                              style="width: 104px; flex: none;"
                            />
                          </div>
                        </a-form-item>
                      </div>
                      <div
                        v-if="dynamicError"
                        class="dynamic-error"
                        role="alert"
                      >
                        {{ dynamicError }}
                      </div>
                      <div
                        v-else
                        class="dynamic-preview"
                      >
                        {{ dynamicPreview }}
                      </div>
                    </template>
                  </div>
                </div>

                <!-- 已有客户端的只读用量摘要 -->
                <div
                  v-if="id > 0"
                  class="usage-summary"
                >
                  <a-row :gutter="[16, 16]">
                    <a-col
                      :xs="24"
                      :sm="8"
                    >
                      <div class="summary-row">
                        <span class="summary-label">
                          {{ $t('stats.usage') }}: {{ total }}<sup
                            v-if="percent > 0"
                            dir="ltr"
                          >({{ percent }}%)</sup>
                        </span>
                        <a-popconfirm
                          :title="`${$t('confirm')} ${$t('actions.resetTraffic')}?`"
                          :ok-text="$t('yes')"
                          :cancel-text="$t('no')"
                          @confirm="resetUsage"
                        >
                          <a-tooltip :title="$t('reset')">
                            <a-button
                              :aria-label="$t('reset')"
                              type="text"
                              size="small"
                              shape="circle"
                            >
                              <template #icon>
                                <AppIcon name="restore" />
                              </template>
                            </a-button>
                          </a-tooltip>
                        </a-popconfirm>
                      </div>
                      <a-progress
                        v-if="client.volume > 0"
                        :percent="percent"
                        :stroke-color="percentColor === 'error' ? '#ff4d4f' : percentColor === 'warning' ? '#faad14' : '#52c41a'"
                        :show-info="false"
                        size="small"
                      />
                    </a-col>
                    <a-col
                      :xs="24"
                      :sm="8"
                    >
                      <div class="summary-label">
                        {{ $t('stats.upload') }} / {{ $t('stats.download') }}
                      </div>
                      <div class="summary-value">
                        <AppIcon
                          name="upload"
                          color="#faad14"
                        />
                        <span style="color: #faad14;">{{ up }}</span>
                        /
                        <AppIcon
                          name="download"
                          color="#52c41a"
                        />
                        <span style="color: #52c41a;">{{ down }}</span>
                      </div>
                    </a-col>
                    <a-col
                      v-if="autoReset"
                      :xs="24"
                      :sm="8"
                    >
                      <div class="summary-label">
                        {{ $t('client.nextReset') }}
                      </div>
                      <div class="summary-value">
                        {{ nextResetFormatted }}
                      </div>
                      <div class="summary-label summary-label-tight">
                        {{ $t('main.stats.totalUsage') }}
                      </div>
                      <div class="summary-value">
                        <AppIcon
                          name="upload"
                          color="#faad14"
                        />
                        <span style="color: #faad14;">{{ totalUp }}</span>
                        /
                        <AppIcon
                          name="download"
                          color="#52c41a"
                        />
                        <span style="color: #52c41a;">{{ totalDown }}</span>
                      </div>
                    </a-col>
                  </a-row>
                </div>
              </section>

              <!-- 入站标签：选择框占剩余宽度，全选与控件垂直居中 -->
              <section class="form-group">
                <div class="form-group-title">
                  {{ $t('client.inboundTags') }}
                </div>
                <div class="tags-row">
                  <a-select
                    v-model:value="clientInbounds"
                    :options="inboundSelectOptions"
                    :field-names="{ label: 'title', value: 'value' }"
                    show-search
                    :filter-option="false"
                    :loading="inboundRemote.loading"
                    :not-found-content="inboundNotFoundContent"
                    @search="onInboundSearch"
                    @dropdown-visible-change="onInboundDropdown"
                    @popup-scroll="onInboundPopupScroll"
                    mode="multiple"
                    allow-clear
                    :aria-label="$t('client.inboundTags')"
                    style="width: 100%"
                  />
                  <a-tooltip :title="$t('client.selectAllHint')">
                    <a-button
                      :aria-label="$t('client.selectAllHint')"
                      type="text"
                      class="tags-select-all"
                      @click="setAllInbounds"
                    >
                      <template #icon>
                        <AppIcon name="set-all" />
                      </template>
                      {{ $t('client.selectAll') }}
                    </a-button>
                  </a-tooltip>
                </div>
              </section>

              <section class="form-group">
                <div class="form-group-title">
                  {{ $t('client.outboundBinding') }}
                </div>
                <a-select
                  v-model:value="outboundId"
                  :options="outboundSelectOptions"
                  :field-names="{ label: 'title', value: 'value' }"
                  :placeholder="$t('client.outboundPlaceholder')"
                  show-search
                  :filter-option="false"
                  :loading="outboundRemote.loading"
                  :not-found-content="outboundNotFoundContent"
                  style="width: 100%"
                  @search="onOutboundSearch"
                  @dropdown-visible-change="onOutboundDropdown"
                  @popup-scroll="onOutboundPopupScroll"
                />
              </section>
            </a-form>
          </div>
        </a-tab-pane>

        <a-tab-pane
          key="t2"
          :tab="$t('client.config')"
        >
          <div class="client-pane">
            <div class="config-toolbar">
              <a-button
                type="default"
                @click="shuffle()"
              >
                <template #icon>
                  <AppIcon name="refresh" />
                </template>
                {{ $t('client.resetAllCredentials') }}
              </a-button>
            </div>

            <div
              class="config-head"
              aria-hidden="true"
            >
              <span>{{ $t('protocol') }}</span>
              <span>{{ $t('client.credentials') }}</span>
              <span class="config-head-action">{{ $t('actions.action') }}</span>
            </div>

            <div class="config-list">
              <div
                v-for="key in Object.keys(clientConfig)"
                :key="key"
                class="config-row"
              >
                <div class="config-protocol">
                  {{ key }}
                </div>
                <div class="config-credentials">
                  <label
                    v-if="clientConfig[key].password != undefined"
                    class="credential-field"
                  >
                    <span class="credential-label">{{ $t('client.password') }}</span>
                    <a-input v-model:value="clientConfig[key].password" />
                  </label>
                  <label
                    v-if="clientConfig[key].uuid != undefined"
                    class="credential-field"
                  >
                    <span class="credential-label">UUID</span>
                    <a-input v-model:value="clientConfig[key].uuid" />
                  </label>
                  <label
                    v-if="key == 'vless'"
                    class="credential-field"
                  >
                    <span class="credential-label">Flow</span>
                    <a-input v-model:value="clientConfig[key].flow" />
                  </label>
                  <label
                    v-if="key == 'hysteria'"
                    class="credential-field"
                  >
                    <span class="credential-label">{{ $t('client.password') }}</span>
                    <a-input v-model:value="clientConfig[key].auth_str" />
                  </label>
                  <label
                    v-if="key == 'snell'"
                    class="credential-field"
                  >
                    <span class="credential-label">{{ $t('client.userKey') }}</span>
                    <a-input v-model:value="clientConfig[key].userkey" />
                  </label>
                </div>
                <div class="config-actions">
                  <a-tooltip :title="$t('client.resetCredential')">
                    <a-button
                      :aria-label="$t('client.resetCredential')"
                      type="text"
                      size="small"
                      shape="circle"
                      @click="shuffle(key)"
                    >
                      <template #icon>
                        <AppIcon name="refresh" />
                      </template>
                    </a-button>
                  </a-tooltip>
                </div>
              </div>
            </div>
          </div>
        </a-tab-pane>

        <a-tab-pane
          key="t3"
          :tab="$t('client.links')"
        >
          <div class="client-pane links-pane">
            <div class="links-toolbar">
              <a-button @click="addExternalLink">
                <template #icon>
                  <AppIcon name="plus" />
                </template>
                {{ $t('client.addExternal') }}
              </a-button>
              <a-button @click="addSubLink">
                <template #icon>
                  <AppIcon name="plus" />
                </template>
                {{ $t('client.addSub') }}
              </a-button>
            </div>

            <div
              v-if="!hasAnyLink"
              class="links-empty"
            >
              {{ $t('client.linksEmpty') }}
            </div>

            <section
              v-if="links.length"
              class="link-section"
            >
              <h3 class="link-section-title">
                {{ $t('client.localLinks') }}
              </h3>
              <div
                v-for="(lnk, index) in links"
                :key="'local-' + index"
                class="link-row"
              >
                <div class="link-summary">
                  <div class="link-head">
                    <a-tag class="proto-tag">
                      {{ linkDisplay(lnk, index).protocol }}
                    </a-tag>
                    <span
                      class="link-title"
                      :title="linkDisplay(lnk, index).title"
                    >{{ linkDisplay(lnk, index).title }}</span>
                  </div>
                  <div
                    class="link-endpoint"
                    :title="linkDisplay(lnk, index).endpoint"
                  >
                    {{ linkDisplay(lnk, index).endpoint }}
                  </div>
                </div>
                <div class="link-actions">
                  <a-button
                    size="small"
                    :aria-label="$t('client.copy')"
                    @click="copyLink(lnk.uri)"
                  >
                    <template #icon>
                      <AppIcon name="copy" />
                    </template>
                    {{ $t('client.copy') }}
                  </a-button>
                  <a-button
                    size="small"
                    :aria-expanded="expandedLink === 'local-' + index"
                    @click="toggleLink('local-' + index)"
                  >
                    {{ expandedLink === 'local-' + index ? $t('client.collapse') : $t('client.expand') }}
                  </a-button>
                </div>
                <div
                  v-if="expandedLink === 'local-' + index"
                  class="link-detail"
                >
                  <a-textarea
                    :value="lnk.uri"
                    readonly
                    :auto-size="{ minRows: 2, maxRows: 6 }"
                    class="link-uri"
                  />
                </div>
              </div>
            </section>

            <section
              v-if="extLinks.length"
              class="link-section"
            >
              <h3 class="link-section-title">
                {{ $t('client.externalLinks') }}
              </h3>
              <div
                v-for="(lnk, index) in extLinks"
                :key="'ext-' + index"
                class="link-row link-row-editable"
              >
                <div class="link-summary">
                  <div class="link-head">
                    <a-tag class="proto-tag">
                      {{ linkDisplay(lnk, index).protocol }}
                    </a-tag>
                    <span
                      class="link-title"
                      :title="linkDisplay(lnk, index).title"
                    >{{ linkDisplay(lnk, index).title }}</span>
                  </div>
                  <div
                    class="link-endpoint"
                    :title="linkDisplay(lnk, index).endpoint"
                  >
                    {{ linkDisplay(lnk, index).endpoint }}
                  </div>
                </div>
                <div class="link-actions">
                  <a-button
                    size="small"
                    :disabled="!lnk.uri"
                    :aria-label="$t('client.copy')"
                    @click="copyLink(lnk.uri)"
                  >
                    <template #icon>
                      <AppIcon name="copy" />
                    </template>
                    {{ $t('client.copy') }}
                  </a-button>
                  <a-button
                    size="small"
                    danger
                    :aria-label="$t('actions.del')"
                    @click="extLinks.splice(index, 1)"
                  >
                    <template #icon>
                      <AppIcon name="delete" />
                    </template>
                  </a-button>
                </div>
                <div class="link-editor">
                  <a-input
                    :ref="setExtInputRef(index)"
                    v-model:value="lnk.uri"
                    dir="ltr"
                    placeholder="<protocol>://<data>"
                    :aria-label="$t('client.external') + ' ' + (index + 1)"
                  />
                </div>
              </div>
            </section>

            <section
              v-if="subLinks.length"
              class="link-section"
            >
              <h3 class="link-section-title">
                {{ $t('client.subLinks') }}
              </h3>
              <div
                v-for="(lnk, index) in subLinks"
                :key="'sub-' + index"
                class="link-row link-row-editable"
              >
                <div class="link-summary">
                  <div class="link-head">
                    <a-tag class="proto-tag">
                      {{ linkDisplay(lnk, index).protocol }}
                    </a-tag>
                    <span
                      class="link-title"
                      :title="linkDisplay(lnk, index).title"
                    >{{ linkDisplay(lnk, index).title }}</span>
                  </div>
                  <div
                    class="link-endpoint"
                    :title="linkDisplay(lnk, index).endpoint"
                  >
                    {{ linkDisplay(lnk, index).endpoint }}
                  </div>
                </div>
                <div class="link-actions">
                  <a-button
                    size="small"
                    :disabled="!lnk.uri"
                    :aria-label="$t('client.copy')"
                    @click="copyLink(lnk.uri)"
                  >
                    <template #icon>
                      <AppIcon name="copy" />
                    </template>
                    {{ $t('client.copy') }}
                  </a-button>
                  <a-button
                    size="small"
                    danger
                    :aria-label="$t('actions.del')"
                    @click="subLinks.splice(index, 1)"
                  >
                    <template #icon>
                      <AppIcon name="delete" />
                    </template>
                  </a-button>
                </div>
                <div class="link-editor">
                  <a-input
                    :ref="setSubInputRef(index)"
                    v-model:value="lnk.uri"
                    dir="ltr"
                    placeholder="http[s]://<domain>[:]<port>/<path>"
                    :aria-label="$t('client.sub') + ' ' + (index + 1)"
                  />
                </div>
              </div>
            </section>
          </div>
        </a-tab-pane>
      </a-tabs>
    </div>
    <template #footer>
      <a-button
        type="default"
        @click="closeModal"
      >
        {{ $t('actions.cancel') }}
      </a-button>
      <a-button
        type="primary"
        :loading="saving"
        :disabled="(!dirty && id > 0) || loading"
        @click="saveChanges"
      >
        {{ $t('actions.save') }}
      </a-button>
    </template>
  </a-modal>
</template>

<script lang="ts">
import { createClient, randomConfigs, updateConfigs, Link, shuffleConfigs } from '@/types/clients'
import clientApi, { IdempotencyGuard, clientError } from '@/clients/api'
import { buildClientPatch, buildCreateClientPayload, clonePlain } from '@/clients/diff'
import { useRemoteOptions } from '@/clients/useRemoteOptions'
import DatePick from '@/components/DateTime.vue'
import { HumanReadable } from '@/plugins/utils'
import { push } from 'notivue'
import { confirmDiscard } from '@/composables/useUnsavedGuard'
import { linkMeta } from '@/utils/linkMeta'
import Clipboard from 'clipboard'
import { i18n, locale } from '@/locales'

// The per-protocol credentials of a client. The type is internal to
// @/types/clients, so it is taken from what builds one.
type ClientConfig = ReturnType<typeof randomConfigs>

export default {
  components: { DatePick },
  props: {
    visible: { type: Boolean, required: true },
    id: { type: Number, required: true },
  },
  emits: ['close', 'saved'],
  data() {
    return {
      client: createClient(),
      title: "add",
      loading: false,
      saving: false,
      loadSeq: 0,
      initialClient: <ReturnType<typeof createClient> | null>(null),
      initialSnapshot: '',
      inboundRemote: useRemoteOptions('inbound'),
      outboundRemote: useRemoteOptions('outbound'),
      groupRemote: useRemoteOptions('group'),
      actionGuard: new IdempotencyGuard(),
      tab: "t1",
      clientConfig: <ClientConfig>{},
      links: <Link[]>[],
      extLinks: <Link[]>[],
      subLinks: <Link[]>[],
      dynamicTriggerUnit: 'minutes' as 'minutes' | 'hours',
      dynamicLimitUnit: 'minutes' as 'minutes' | 'hours',
      expandedLink: '',
      extInputs: {} as Record<number, { focus?: () => void } | null>,
      subInputs: {} as Record<number, { focus?: () => void } | null>,
    }
  },
  computed: {
    dirty(): boolean {
      if (this.initialSnapshot === '') return false
      return this.initialSnapshot !== JSON.stringify({
        client: this.client,
        config: this.clientConfig,
        ext: this.extLinks,
        sub: this.subLinks,
      })
    },
    inboundSelectOptions(): { title: string, value: number }[] {
      return this.inboundRemote.options.map((o: { value: number | string, label: string }) => ({ title: o.label, value: Number(o.value) }))
    },
    outboundSelectOptions(): { title: string, value: number }[] {
      return this.outboundRemote.options.map((o: { value: number | string, label: string }) => ({ title: o.label, value: Number(o.value) }))
    },
    inboundNotFoundContent(): string {
      return this.inboundRemote.error || this.$t('noData')
    },
    outboundNotFoundContent(): string {
      return this.outboundRemote.error || this.$t('noData')
    },
    groupSelectOptions(): { value: string }[] {
      const list = this.groupRemote.options.map((o: { value: number | string, label: string }) => ({ value: String(o.value) }))
      if (this.client.group && !list.some((o: { value: string }) => o.value === this.client.group)) {
        list.unshift({ value: this.client.group })
      }
      return list
    },
    outboundId: {
      get() { return this.client.outboundId && Number(this.client.outboundId) > 0 ? Number(this.client.outboundId) : undefined },
      set(v: number | undefined) {
        const n = Number(v)
        if (Number.isInteger(n) && n > 0) this.client.outboundId = n
      },
    },
    clientInbounds: {
      get() { return [...(this.client.inbounds ?? [])] },
      set(v: number[]) {
        const next = (v ?? []).map(Number).filter(id => Number.isInteger(id) && id > 0)
        const current = this.client.inbounds ?? []
        const nextSet = new Set(next)
        const kept = current.filter(id => nextSet.has(id))
        const added = next.filter(id => !current.includes(id))
        this.client.inbounds = [...kept, ...added]
      },
    },
    expDate: {
      get() { return this.client.expiry},
      set(v:number) { this.client.expiry = v }
    },
    Volume: {
      get() { return this.client.volume == 0 ? 0 : (this.client.volume / (1024 ** 3)) },
      set(v:number) { this.client.volume = v > 0 ? v*(1024 ** 3) : 0 }
    },
    maxConns: {
      get() { return this.client.maxConns ?? 0 },
      set(v:number) { this.client.maxConns = v > 0 ? Math.floor(v) : 0 }
    },
    ipLimit: {
      get() { return this.client.ipLimit ?? 0 },
      set(v: number | null) { this.client.ipLimit = v && v > 0 ? Math.floor(v) : 0 }
    },
    upMbps: {
      get() { return this.client.upMbps ?? 0 },
      set(v: number | null) { this.client.upMbps = v && v > 0 ? Math.floor(v) : 0 }
    },
    downMbps: {
      get() { return this.client.downMbps ?? 0 },
      set(v: number | null) { this.client.downMbps = v && v > 0 ? Math.floor(v) : 0 }
    },
    dynamicDownEnabled: {
      get() { return this.client.dynamicDownEnabled ?? false },
      set(v: boolean) {
        this.client.dynamicDownEnabled = v
        // Freshly enabling an account with no stored rule starts from values
        // that are already valid, so the form never opens on an error.
        if (v && !(this.client.dynamicDownThresholdMbps && this.client.dynamicDownThresholdMbps > 0)) {
          this.client.dynamicDownThresholdMbps = 100
          this.client.dynamicDownTriggerSeconds = 60
          this.client.dynamicDownLimitMbps = 30
          this.client.dynamicDownLimitSeconds = 600
        }
      }
    },
    dynamicThreshold: {
      get() { return this.client.dynamicDownThresholdMbps ?? 0 },
      set(v: number | null) { this.client.dynamicDownThresholdMbps = v && v > 0 ? Math.floor(v) : 0 }
    },
    dynamicTriggerSeconds(): number {
      return this.client.dynamicDownTriggerSeconds ?? 0
    },
    dynamicTriggerValue: {
      get(): number { return this.secondsToUnit(this.dynamicTriggerSeconds, this.dynamicTriggerUnit) },
      set(v: number | null) {
        this.client.dynamicDownTriggerSeconds = this.unitToSeconds(v, this.dynamicTriggerUnit)
      },
    },
    dynamicLimit: {
      get() { return this.client.dynamicDownLimitMbps ?? 0 },
      set(v: number | null) { this.client.dynamicDownLimitMbps = v && v > 0 ? Math.floor(v) : 0 }
    },
    dynamicLimitSeconds(): number {
      return this.client.dynamicDownLimitSeconds ?? 0
    },
    dynamicLimitValue: {
      get(): number { return this.secondsToUnit(this.dynamicLimitSeconds, this.dynamicLimitUnit) },
      set(v: number | null) {
        this.client.dynamicDownLimitSeconds = this.unitToSeconds(v, this.dynamicLimitUnit)
      },
    },
    durationUnits(): { title: string, value: string }[] {
      return [
        { title: this.$t('client.dynamicMinutes'), value: 'minutes' },
        { title: this.$t('client.dynamicHours'), value: 'hours' },
      ]
    },
    dynamicPreview(): string {
      return this.$t('client.dynamicPreview', {
        trigger: this.formatDuration(this.dynamicTriggerSeconds, this.dynamicTriggerUnit),
        threshold: this.dynamicThreshold,
        limit: this.dynamicLimit,
        limitDuration: this.formatDuration(this.dynamicLimitSeconds, this.dynamicLimitUnit),
      })
    },
    dynamicError(): string {
      if (!this.dynamicDownEnabled) return ''
      for (const field of [
        { label: this.$t('client.dynamicThreshold'), value: this.dynamicThreshold },
        { label: this.$t('client.dynamicLimit'), value: this.dynamicLimit },
      ]) {
        if (!Number.isInteger(field.value) || field.value <= 0) {
          return this.$t('client.dynamicPositive', { field: field.label })
        }
        if (field.value > 17179) {
          return this.$t('client.dynamicOutOfRange', { field: field.label, max: 17179, unit: 'Mbps' })
        }
      }
      for (const field of [
        { label: this.$t('client.dynamicTriggerSeconds'), seconds: this.dynamicTriggerSeconds, unit: this.dynamicTriggerUnit },
        { label: this.$t('client.dynamicLimitSeconds'), seconds: this.dynamicLimitSeconds, unit: this.dynamicLimitUnit },
      ]) {
        if (!Number.isFinite(field.seconds) || field.seconds < 1) {
          return this.$t('client.dynamicPositive', { field: field.label })
        }
        if (field.seconds > 2592000) {
          const max = field.unit === 'hours' ? 720 : 43200
          return this.$t('client.dynamicOutOfRange', { field: field.label, max, unit: this.durationUnitLabel(field.unit) })
        }
      }
      if (this.dynamicLimit >= this.dynamicThreshold) {
        return this.$t('client.dynamicOrder')
      }
      return ''
    },
    delayStart: {
      get() { return this.client.delayStart?? false },
      set(v:boolean) {
        this.client.delayStart = v
        this.client.resetDays = v ? 1 : 0
        if (v && !this.autoReset) this.client.expiry = 0
      }
    },
    autoReset: {
      get() { return this.client.autoReset?? false },
      set(v:boolean) {
        this.client.autoReset = v
        this.client.resetDays = v ? 1 : 0
        if (!v) this.client.nextReset = 0
      }
    },
    resetDays: {
      get() { return this.client.resetDays?? 1 },
      set(v:number|null) {
        if (!v) v = 1
        if (this.client.nextReset && this.client.nextReset > 0) {
          this.client.nextReset += (v-(this.client.resetDays?? 0))*24*60*60
        }
        this.client.resetDays = v
      }
    },
    up() :string { return HumanReadable.sizeFormat(this.client.up) },
    down() :string { return HumanReadable.sizeFormat(this.client.down) },
    total() :string { return HumanReadable.sizeFormat(this.client.down + this.client.up) },
    totalUp() :string { return HumanReadable.sizeFormat((this.client.totalUp ?? 0) + this.client.up) },
    totalDown() :string { return HumanReadable.sizeFormat((this.client.totalDown ?? 0) + this.client.down) },
    nextResetFormatted() :string {
      const ts = this.client.nextReset?? 0
      if (ts == 0) return '-'
      const date = new Date(ts*1000)
      return date.toLocaleString(locale)
    },
    percent() :number { return this.client.volume>0 ? Math.round((this.client.up + this.client.down) *100 / this.client.volume) : 0 },
    percentColor() :string { return (this.client.up+this.client.down) >= this.client.volume ? 'error' : this.percent>90 ? 'warning' : 'success' },
    hasAnyLink(): boolean {
      return this.links.length > 0 || this.extLinks.length > 0 || this.subLinks.length > 0
    },
  },
  watch: {
    visible(newValue) {
      if (newValue) {
        this.updateData(this.$props.id)
      }
    },
  },
  methods: {
    async updateData(id: number) {
      const seq = ++this.loadSeq
      if (id > 0) {
        this.loading = true
        // Detail is fetched only when the editor opens (or links/QR are
        // needed); the list row itself carries no credentials.
        const msg = await clientApi.detail(id)
        if (seq !== this.loadSeq) return
        if (!msg.success || !msg.obj) {
          const detail = clientError(msg, 'failed')
          push.error({ title: i18n.global.t('failed'), message: detail.message })
          this.loading = false
          return
        }
        this.applyDetail(msg.obj)
        this.title = "edit"
      }
      else {
        this.client = createClient()
        this.initialClient = null
        this.title = "add"
        this.clientConfig = <ClientConfig>this.client.config
        this.loading = false
        this.resetFormState()
      }
    },
    applyDetail(detailData: ReturnType<typeof createClient>) {
      const working = createClient(detailData)
      this.client = working
      this.initialClient = clonePlain(working)
      this.clientConfig = <ClientConfig>this.client.config
      this.dynamicTriggerUnit = this.pickDurationUnit(this.client.dynamicDownTriggerSeconds ?? 0)
      this.dynamicLimitUnit = this.pickDurationUnit(this.client.dynamicDownLimitSeconds ?? 0)
      this.loading = false
      this.resetFormState()
    },
    resetFormState() {
      this.actionGuard.reset()
      this.inboundRemote.reset()
      this.outboundRemote.reset()
      this.expandedLink = ''
      this.extInputs = {}
      this.subInputs = {}
      this.links = this.client.links?.filter(l => l.type == 'local')?? []
      this.extLinks = clonePlain(this.client.links?.filter(l => l.type == 'external')?? [])
      this.subLinks = clonePlain(this.client.links?.filter(l => l.type == 'sub')?? [])
      this.tab = "t1"
      this.initialSnapshot = JSON.stringify({
        client: this.client,
        config: this.clientConfig,
        ext: this.extLinks,
        sub: this.subLinks,
      })
      this.voidRemoteResolve()
    },
    voidRemoteResolve() {
      const inbounds = (this.client.inbounds ?? []).map(Number).filter(id => Number.isInteger(id) && id > 0)
      if (inbounds.length) void this.inboundRemote.resolveIds(inbounds)
      const outbound = Number(this.client.outboundId ?? 0)
      if (Number.isInteger(outbound) && outbound > 0) void this.outboundRemote.resolveIds([outbound])
      if (!this.groupRemote.options.length) void this.groupRemote.searchNow('')
    },
    onInboundDropdown(open: boolean) {
      if (open) void this.inboundRemote.open()
    },
    onOutboundDropdown(open: boolean) {
      if (open) void this.outboundRemote.open()
    },
    onInboundSearch(q: string) { this.inboundRemote.search(q) },
    onOutboundSearch(q: string) { this.outboundRemote.search(q) },
    onGroupSearch(q: string) { this.groupRemote.search(q) },
    onInboundPopupScroll(event: { target?: { scrollTop?: number, scrollHeight?: number, clientHeight?: number }, currentTarget?: { scrollTop?: number, scrollHeight?: number, clientHeight?: number } }) {
      const el = event?.target ?? event?.currentTarget
      if (!el || !this.inboundRemote.hasMore) return
      if ((el.scrollTop ?? 0) + (el.clientHeight ?? 0) >= (el.scrollHeight ?? 0) - 24) {
        void this.inboundRemote.loadMore()
      }
    },
    onOutboundPopupScroll(event: { target?: { scrollTop?: number, scrollHeight?: number, clientHeight?: number }, currentTarget?: { scrollTop?: number, scrollHeight?: number, clientHeight?: number } }) {
      const el = event?.target ?? event?.currentTarget
      if (!el || !this.outboundRemote.hasMore) return
      if ((el.scrollTop ?? 0) + (el.clientHeight ?? 0) >= (el.scrollHeight ?? 0) - 24) {
        void this.outboundRemote.loadMore()
      }
    },
    onGroupPopupScroll(event: { target?: { scrollTop?: number, scrollHeight?: number, clientHeight?: number }, currentTarget?: { scrollTop?: number, scrollHeight?: number, clientHeight?: number } }) {
      const el = event?.target ?? event?.currentTarget
      if (!el || !this.groupRemote.hasMore) return
      if ((el.scrollTop ?? 0) + (el.clientHeight ?? 0) >= (el.scrollHeight ?? 0) - 24) {
        void this.groupRemote.loadMore()
      }
    },
    durationUnitLabel(unit: 'minutes' | 'hours', value?: number): string {
      const singular = Number(value) === 1
      if (singular) return unit === 'hours' ? this.$t('client.dynamicHour') : this.$t('client.dynamicMinute')
      return unit === 'hours' ? this.$t('client.dynamicHours') : this.$t('client.dynamicMinutes')
    },
    unitSeconds(unit: 'minutes' | 'hours'): number {
      return unit === 'hours' ? 3600 : 60
    },
    secondsToUnit(seconds: number, unit: 'minutes' | 'hours'): number {
      return Number((seconds / this.unitSeconds(unit)).toFixed(2))
    },
    unitToSeconds(value: number | null, unit: 'minutes' | 'hours'): number {
      if (value === null || value === undefined) return 0
      return Math.round(Number(value) * this.unitSeconds(unit))
    },
    formatDuration(seconds: number, unit: 'minutes' | 'hours'): string {
      const value = this.secondsToUnit(seconds, unit)
      return `${value} ${this.durationUnitLabel(unit, value)}`
    },
    pickDurationUnit(seconds: number): 'minutes' | 'hours' {
      return seconds >= 3600 && seconds % 3600 === 0 ? 'hours' : 'minutes'
    },
    setExtInputRef(index: number) {
      return (el: unknown) => {
        this.extInputs[index] = el as { focus?: () => void } | null
      }
    },
    setSubInputRef(index: number) {
      return (el: unknown) => {
        this.subInputs[index] = el as { focus?: () => void } | null
      }
    },
    addExternalLink() {
      this.extLinks.push({ type: 'external', uri: '' })
      this.$nextTick(() => this.extInputs[this.extLinks.length - 1]?.focus?.())
    },
    addSubLink() {
      this.subLinks.push({ type: 'sub', uri: '' })
      this.$nextTick(() => this.subInputs[this.subLinks.length - 1]?.focus?.())
    },
    toggleLink(key: string) {
      this.expandedLink = this.expandedLink === key ? '' : key
    },
    linkDisplay(link: Link, index: number) {
      const meta = linkMeta(link.uri)
      const typeLabel = link.type === 'local'
        ? this.$t('client.localLinks')
        : link.type === 'sub' ? this.$t('client.sub') : this.$t('client.external')
      const remark = (link.remark ?? '').trim() || meta.remark
      return {
        protocol: meta.protocol || (link.type === 'local' ? 'LOCAL' : typeLabel.toUpperCase()),
        title: remark || `${typeLabel} ${index + 1}`,
        endpoint: meta.endpoint || this.$t('client.linkUnknown'),
      }
    },
    copyLink(uri: string) {
      if (!uri) return
      const hiddenButton = document.createElement('button')
      hiddenButton.className = 'clipboard-btn'
      document.body.appendChild(hiddenButton)
      const clipboard = new Clipboard('.clipboard-btn', {
        text: () => uri,
        container: document.body,
      })
      clipboard.on('success', () => {
        clipboard.destroy()
        push.success({ message: this.$t('success') + ': ' + this.$t('copyToClipboard') })
      })
      clipboard.on('error', () => {
        clipboard.destroy()
        push.error({ message: this.$t('failed') + ': ' + this.$t('copyToClipboard') })
      })
      hiddenButton.click()
      document.body.removeChild(hiddenButton)
    },
    closeModal() {
      confirmDiscard(this.dirty, () => this.forceClose())
    },
    forceClose() {
      this.loadSeq++
      this.initialSnapshot = ''
      this.initialClient = null
      this.$emit('close')
    },
    async saveChanges() {
      if (!this.$props.visible || this.saving) return
      if (this.dynamicError) {
        push.error({ title: this.$t('failed'), message: this.dynamicError })
        return
      }
      // check if delayStart is true and autoReset is false, set expiry to 0
      if (this.client.delayStart && !this.client.autoReset) this.client.expiry = 0

      this.saving = true
      try {
        const current = clonePlain(this.client)
        current.config = updateConfigs(clonePlain(this.clientConfig), this.client.name)
        current.links = [
          ...clonePlain(this.extLinks.filter(l => l.uri != '')),
          ...clonePlain(this.subLinks.filter(l => l.uri != '')),
        ]
        if (this.$props.id == 0) {
          const payload = buildCreateClientPayload(current)
          const msg = await clientApi.create(payload)
          if (!msg.success || !msg.obj) {
            const detail = clientError(msg, 'failed')
            push.error({ title: this.$t('failed'), message: detail.message })
            return
          }
          if (msg.obj.apply?.state === 'failed') {
            push.error({ title: this.$t('failed'), message: msg.obj.apply.error || this.$t('client.applyFailed') })
          } else if (msg.obj.apply?.state === 'pending') {
            push.success({ title: this.$t('success'), message: this.$t('client.applyPendingSaved') })
          } else {
            push.success({ title: this.$t('success'), message: this.$t('actions.new') })
          }
          this.$emit('saved', { id: msg.obj.id, changes: msg.obj.changes, created: true })
          this.forceClose()
        } else {
          // Only changed fields are sent. Normalize the initial config's
          // embedded protocol names to the new name first so a rename alone
          // does not re-send (or clear) credentials.
          const initialForDiff = clonePlain(this.initialClient ?? current)
          if (initialForDiff.config) updateConfigs(initialForDiff.config, current.name)
          const patch = buildClientPatch(initialForDiff, current)
          if (Object.keys(patch).length === 0) {
            this.forceClose()
            return
          }
          const msg = await clientApi.patch(this.$props.id, patch)
          if (!msg.success || !msg.obj) {
            const detail = clientError(msg, 'failed')
            push.error({ title: this.$t('failed'), message: detail.message })
            return
          }
          if (msg.obj.apply?.state === 'failed') {
            push.error({ title: this.$t('failed'), message: msg.obj.apply.error || this.$t('client.applyFailed') })
          } else if (msg.obj.apply?.state === 'pending') {
            push.success({ title: this.$t('success'), message: this.$t('client.applyPendingSaved') })
          } else {
            push.success({ title: this.$t('success'), message: this.$t('actions.edit') })
          }
          this.$emit('saved', { id: this.$props.id, changes: msg.obj.changes })
          this.forceClose()
        }
      } finally {
        this.saving = false
      }
    },
    setDate(newDate:number){
      this.client.expiry = newDate
    },
    async setAllInbounds() {
      // Explicit select-all reads every unfiltered inbound page by cursor and
      // applies the result only once complete; failure leaves the old
      // selection untouched.
      try {
        const all = await this.inboundRemote.fetchAll()
        const values = all
          .map(option => Number(option.value))
          .filter(id => Number.isInteger(id) && id > 0)
        const unique = Array.from(new Set(values)).sort((a, b) => a - b)
        this.client.inbounds = unique
        await this.inboundRemote.resolveIds(unique)
      } catch (error) {
        push.error({ title: i18n.global.t('failed'), message: error instanceof Error ? error.message : String(error) })
      }
    },
    shuffle(k?:string) {
      const uuid = shuffleConfigs(this.clientConfig, k)
      if (!k && uuid) this.client.uuid = uuid
    },
    async resetUsage() {
      const id = this.$props.id
      if (id <= 0) return
      const payload = { action: 'resetUsage', params: {} }
      const msg = await clientApi.action(id, 'resetUsage', {}, this.actionGuard.keyFor(payload))
      if (!msg.success || !msg.obj) {
        const detail = clientError(msg, 'failed')
        push.error({ title: this.$t('failed'), message: detail.message })
        return
      }
      if (msg.obj.apply?.state === 'failed') {
        push.error({ title: this.$t('failed'), message: msg.obj.apply.error || this.$t('client.applyFailed') })
      } else if (msg.obj.apply?.state === 'pending') {
        push.success({ title: this.$t('success'), message: this.$t('client.applyPendingSaved') })
      } else {
        push.success({ title: this.$t('success'), message: this.$t('actions.resetTraffic') })
      }
      this.actionGuard.reset()
      // Re-read the detail so reset usage counters come from the server,
      // never from a guessed local subtraction.
      const refreshed = await clientApi.detail(id)
      if (refreshed.success && refreshed.obj) {
        this.applyDetail(refreshed.obj)
      }
      this.$emit('saved', { id, changes: msg.obj.changes })
    }
  },
  beforeUnmount() {
    this.loadSeq++
    this.inboundRemote.cancel()
    this.outboundRemote.cancel()
    this.groupRemote.cancel()
  },
}

</script>

<style scoped>
.client-modal-title {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}

.client-modal-title > span:first-child {
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.unsaved-chip {
  flex: none;
  padding: 0 8px;
  font-size: 12px;
  font-weight: 400;
  line-height: 20px;
  color: #d46b08;
  background: rgba(250, 173, 20, 0.12);
  border: 1px solid rgba(250, 173, 20, 0.35);
  border-radius: 10px;
}

.client-loading {
  padding: 24px;
}

/* 弹窗正文清零内边距，由标签栏与滚动正文各自控制，保证标题、标签、正文同一左边线 */
.client-tabs {
  display: flex;
  flex-direction: column;
  height: 70vh;
  max-height: 760px;
}

.client-tabs :deep(.ant-tabs-nav) {
  flex: none;
  margin: 0;
  padding: 8px 0 0;
}

.client-tabs :deep(.ant-tabs-content-holder) {
  flex: 1;
  min-height: 0;
  overflow: hidden;
}

.client-tabs :deep(.ant-tabs-content),
.client-tabs :deep(.ant-tabs-tabpane) {
  height: 100%;
}

/* 只有这一层滚动；右侧留白让控件与滚动条之间保持空隙 */
.client-pane {
  height: 100%;
  overflow-x: hidden;
  overflow-y: auto;
  padding: 16px 24px 24px 0;
}

.client-form {
  display: flex;
  flex-direction: column;
  gap: 24px;
}

.client-form :deep(.ant-form-item) {
  margin-bottom: 0;
}

.form-group {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.form-group-title {
  font-size: 13px;
  font-weight: 600;
  line-height: 22px;
  opacity: 0.65;
}

/* 使用限制：两列共享同一条左右边界；窄屏改为单列 */
.usage-grid,
.rate-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 16px;
}

.usage-cell {
  min-width: 0;
}

.usage-cell-wide {
  grid-column: 1 / -1;
}

.field-hint {
  margin-top: 4px;
  font-size: 12px;
  line-height: 18px;
  opacity: 0.55;
  text-wrap: pretty;
}

.dynamic-switch {
  margin-top: 12px;
}

.dynamic-grid {
  display: grid;
  grid-template-columns: repeat(2, minmax(0, 1fr));
  gap: 16px;
  margin-top: 12px;
}

.duration-field {
  display: flex;
  gap: 8px;
  align-items: center;
}

.dynamic-preview,
.dynamic-error {
  margin-top: 8px;
  font-size: 12px;
  line-height: 18px;
  text-wrap: pretty;
}

.dynamic-preview {
  opacity: 0.65;
}

.dynamic-error {
  color: #ff4d4f;
}

.links-pane {
  display: flex;
  flex-direction: column;
  gap: 16px;
}

.links-toolbar {
  display: flex;
  flex-wrap: wrap;
  gap: 8px;
}

.links-empty {
  padding: 32px 0;
  font-size: 13px;
  text-align: center;
  opacity: 0.55;
}

.link-section {
  display: flex;
  flex-direction: column;
  gap: 8px;
}

.link-section-title {
  margin: 0;
  font-size: 12px;
  font-weight: 600;
  line-height: 20px;
  opacity: 0.65;
}

.link-row {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto;
  gap: 8px 12px;
  align-items: center;
  padding: 10px 0;
  border-bottom: 1px solid rgba(128, 128, 128, 0.14);
}

.link-row:last-child {
  border-bottom: 0;
}

.link-row-editable {
  padding: 12px;
  border: 1px solid rgba(128, 128, 128, 0.16);
  border-radius: 10px;
}

.link-summary {
  min-width: 0;
}

.link-head {
  display: flex;
  align-items: center;
  gap: 8px;
  min-width: 0;
}

.proto-tag {
  flex: none;
  margin-inline-end: 0;
  font-variant-numeric: tabular-nums;
}

.link-title {
  min-width: 0;
  overflow: hidden;
  font-size: 13px;
  font-weight: 500;
  line-height: 20px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.link-endpoint {
  overflow: hidden;
  font-size: 12px;
  line-height: 18px;
  font-variant-numeric: tabular-nums;
  text-overflow: ellipsis;
  white-space: nowrap;
  opacity: 0.6;
}

.link-actions {
  display: flex;
  flex: none;
  align-items: center;
  gap: 6px;
}

.link-detail,
.link-editor {
  grid-column: 1 / -1;
  min-width: 0;
}

.link-uri :deep(textarea) {
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  font-size: 12px;
  line-height: 18px;
}

.ip-limit-item :deep(.ant-form-item-extra) {
  min-height: 0;
  margin-top: 4px;
  padding-top: 0;
  font-size: 12px;
  line-height: 18px;
  opacity: 0.55;
  text-wrap: pretty;
}

/* 入站标签：选择框占剩余宽度，全选按钮与选择框垂直居中 */
.tags-row {
  display: grid;
  grid-template-columns: minmax(0, 1fr) auto;
  align-items: center;
  gap: 8px;
}

.tags-row :deep(.ant-select) {
  min-width: 0;
}

.tags-select-all {
  align-self: center;
}

.switch-field {
  display: flex;
  align-items: center;
  gap: 8px;
  height: 32px;
}

.switch-field > span {
  line-height: 22px;
}

/* 桌面：开关文字与开关同组，标签行只占位不重复显示 */
.enable-item :deep(.ant-form-item-label) {
  visibility: hidden;
}

.inline-toggle {
  display: flex;
  align-items: center;
  gap: 8px;
  min-height: 22px;
  margin-top: 8px;
}

.inline-setting {
  margin-top: 8px;
}

.inline-hint {
  margin-top: 4px;
  font-size: 12px;
  line-height: 18px;
  opacity: 0.55;
}

.muted-control {
  display: flex;
  align-items: center;
  height: 32px;
  padding: 0 11px;
  font-size: 13px;
  border: 1px dashed rgba(128, 128, 128, 0.35);
  border-radius: 6px;
  opacity: 0.7;
}

.usage-summary {
  padding-top: 16px;
  border-top: 1px solid rgba(128, 128, 128, 0.15);
}

.summary-row {
  display: flex;
  align-items: center;
  gap: 8px;
}

.summary-label {
  font-size: 12px;
  line-height: 20px;
  opacity: 0.6;
}

.summary-label-tight {
  margin-top: 4px;
}

.summary-value {
  font-size: 13px;
  line-height: 22px;
}

/* 配置页：协议 | 凭据 | 操作 */
.config-toolbar {
  display: flex;
  justify-content: flex-end;
  margin-bottom: 8px;
}

.config-head,
.config-row {
  display: grid;
  grid-template-columns: 112px minmax(0, 1fr) 40px;
  grid-template-areas: "protocol credentials actions";
  gap: 16px;
  align-items: center;
}

.config-head {
  padding-bottom: 8px;
  border-bottom: 1px solid rgba(128, 128, 128, 0.18);
  font-size: 12px;
  line-height: 20px;
  opacity: 0.6;
}

.config-head > :nth-child(1) {
  grid-area: protocol;
}

.config-head > :nth-child(2) {
  grid-area: credentials;
}

.config-head > :nth-child(3) {
  grid-area: actions;
}

.config-head-action {
  text-align: end;
}

.config-list {
  display: flex;
  flex-direction: column;
}

.config-row {
  padding: 10px 0;
  border-bottom: 1px solid rgba(128, 128, 128, 0.12);
}

.config-row:last-child {
  border-bottom: 0;
}

.config-protocol {
  grid-area: protocol;
  overflow: hidden;
  font-size: 13px;
  font-weight: 500;
  line-height: 32px;
  text-overflow: ellipsis;
  white-space: nowrap;
}

.config-credentials {
  display: flex;
  grid-area: credentials;
  flex-wrap: wrap;
  align-items: center;
  gap: 8px 16px;
  min-width: 0;
}

.credential-field {
  display: flex;
  flex: 1 1 220px;
  align-items: center;
  gap: 8px;
  min-width: 0;
  margin: 0;
  cursor: text;
}

.credential-label {
  flex: 0 0 52px;
  font-size: 12px;
  line-height: 22px;
  text-align: end;
  white-space: nowrap;
  opacity: 0.6;
}

.credential-field :deep(.ant-input) {
  flex: 1;
  min-width: 0;
}

.config-actions {
  display: flex;
  grid-area: actions;
  justify-content: flex-end;
}

@media (max-width: 575px) {
  .client-pane {
    padding-right: 16px;
  }

  .usage-grid,
  .rate-grid,
  .dynamic-grid {
    grid-template-columns: minmax(0, 1fr);
  }

  .usage-cell-wide {
    grid-column: auto;
  }

  .enable-item :deep(.ant-form-item-label) {
    visibility: visible;
  }

  .switch-field > span {
    display: none;
  }

  .link-row {
    grid-template-columns: minmax(0, 1fr);
  }

  .link-actions {
    justify-content: flex-start;
  }

  .config-head {
    display: none;
  }

  .config-row {
    grid-template-columns: minmax(0, 1fr) auto;
    grid-template-areas:
      "protocol actions"
      "credentials credentials";
    row-gap: 8px;
    padding: 12px 0;
  }

  .config-protocol {
    line-height: 24px;
  }

  .credential-field {
    flex: 1 1 100%;
  }
}
</style>
