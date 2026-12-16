
<template>
  <ClientModal
    :id="modal.id"
    v-model="modal.visible"
    :visible="modal.visible"
    @close="closeModal"
    @saved="onClientSaved"
  />
  <ClientAddBulk
    v-model="addBulkModal"
    :visible="addBulkModal"
    @close="closeAddBulk"
    @refresh="onChildRefresh"
  />
  <ClientImportNodes
    v-model="importNodesModal"
    :visible="importNodesModal"
    @close="importNodesModal = false"
    @refresh="onChildRefresh"
  />
  <SubscriptionsModal
    :visible="subscriptionsModal"
    @close="subscriptionsModal = false"
  />
  <ClientEditBulk
    v-model="editBulkModal"
    :visible="editBulkModal"
    :selected-ids="selectedIds"
    :filter="exportFilter"
    :snapshot="snapshot"
    :exclude-ids="excludeIds"
    @update:exclude-ids="clientPage.setExcludeIds"
    @update:snapshot="clientPage.setSnapshot"
    @selection-invalid="clearSelection"
    @close="closeEditBulk"
    @done="onEditBulkDone"
  />
  <ClientNodesExport
    :visible="exportNodesVisible"
    :selected-ids="selectedIds"
    :selection="exportSelection"
    :filter="exportFilter"
    @close="exportNodesVisible = false"
  />
  <QrCode
    :id="qrcode.id"
    v-model="qrcode.visible"
    :visible="qrcode.visible"
    @close="closeQrCode"
  />
  <Stats
    v-model="stats.visible"
    :visible="stats.visible"
    :resource="stats.resource"
    :tag="stats.tag"
    :display-name="stats.displayName"
    @close="closeStats"
  />
  <Sessions
    v-model="sessions.visible"
    :visible="sessions.visible"
    resource="user"
    :tag="sessions.tag"
    :client-id="sessions.clientId"
    @close="closeSessions"
  />
  <UserIps
    :visible="ips.visible"
    :user="ips.tag"
    :client-id="ips.clientId"
    @close="closeIps"
  />
  <a-modal
    v-model:open="resetTrafficModal"
    :title="$t('actions.resetTraffic')"
    :width="440"
  >
    <p v-if="resetTrafficPreparing">
      {{ $t('loading') }}
    </p>
    <template v-else-if="resetTrafficTarget">
      <p>{{ $t('client.bulkTargetCount', { count: resetTrafficTarget.count }) }}</p>
      <p>{{ $t('client.riskHint') }}</p>
    </template>
    <a-alert
      v-if="resetTrafficError"
      type="error"
      show-icon
      :message="resetTrafficError"
      style="margin-top: 8px;"
    />
    <a-alert
      v-if="resetTrafficApply"
      type="info"
      show-icon
      :message="applyStateText(resetTrafficApply)"
      style="margin-top: 8px;"
    />
    <template #footer>
      <a-button
        type="default"
        @click="closeResetTraffic"
      >
        {{ resetTrafficDone ? $t('actions.close') : $t('no') }}
      </a-button>
      <a-button
        v-if="!resetTrafficDone"
        type="primary"
        danger
        :loading="resetTrafficLoading"
        :disabled="!resetTrafficTarget || resetTrafficPreparing"
        @click="resetTraffic"
      >
        {{ $t('yes') }}
      </a-button>
    </template>
  </a-modal>
  <a-modal
    v-model:open="batchDeleteModal"
    :title="$t('actions.delbulk')"
    :width="440"
  >
    <p>{{ $t('client.deleteSelectedConfirm', { count: batchTargetCount }) }}</p>
    <p>{{ $t('client.riskHint') }}</p>
    <a-alert
      v-if="batchError"
      type="error"
      show-icon
      :message="batchError"
      style="margin-top: 8px;"
    />
    <a-alert
      v-if="batchApply"
      type="info"
      show-icon
      :message="applyStateText(batchApply)"
      style="margin-top: 8px;"
    />
    <template #footer>
      <a-button
        type="default"
        @click="closeBatchDelete"
      >
        {{ batchDone ? $t('actions.close') : $t('no') }}
      </a-button>
      <a-button
        v-if="!batchDone"
        type="primary"
        danger
        :loading="batchDeleteLoading"
        :disabled="batchTargetCount <= 0"
        @click="deleteSelected"
      >
        {{ $t('yes') }}
      </a-button>
    </template>
  </a-modal>
  <a-modal
    v-model:open="batchToggleModal"
    :title="batchToggleEnable ? $t('ui.batchEnable') : $t('ui.batchDisable')"
    :width="440"
  >
    <p>{{ $t('client.bulkTargetCount', { count: batchTargetCount }) }}</p>
    <p>{{ $t('client.riskHint') }}</p>
    <a-alert
      v-if="batchError"
      type="error"
      show-icon
      :message="batchError"
      style="margin-top: 8px;"
    />
    <a-alert
      v-if="batchApply"
      type="info"
      show-icon
      :message="applyStateText(batchApply)"
      style="margin-top: 8px;"
    />
    <template #footer>
      <a-button
        type="default"
        @click="closeBatchToggle"
      >
        {{ batchDone ? $t('actions.close') : $t('no') }}
      </a-button>
      <a-button
        v-if="!batchDone"
        type="primary"
        :loading="batchToggleLoading"
        :disabled="batchTargetCount <= 0"
        @click="confirmBatchToggle"
      >
        {{ $t('yes') }}
      </a-button>
    </template>
  </a-modal>
  <a-row
    :gutter="[12, 12]"
    justify="start"
    align="middle"
    style="margin-bottom: 12px;"
  >
    <a-col>
      <a-button
        type="primary"
        @click="showModal(0)"
      >
        {{ $t('actions.add') }}
      </a-button>
    </a-col>
    <a-col>
      <a-dropdown
        v-model:open="actionMenu"
        :trigger="['click']"
        placement="bottom"
      >
        <a-button
          type="text"
          shape="circle"
          :aria-label="$t('a11y.tools')"
        >
          <template #icon>
            <AppIcon
              name="tools"
              color="primary"
            />
          </template>
        </a-button>
        <template #overlay>
          <a-menu>
            <a-menu-item
              key="addBulk"
              @click="addBulk"
            >
              <a-space>
                <AppIcon name="account-multiple-plus" />
                <span>{{ $t('actions.addbulk') }}</span>
              </a-space>
            </a-menu-item>
            <a-menu-item
              key="addNodes"
              @click="importNodesModal = true"
            >
              <a-space>
                <AppIcon name="server-plus" />
                <span>{{ $t('importNodes.entry') }}</span>
              </a-space>
            </a-menu-item>
            <a-menu-item
              key="editBulk"
              @click="editBulk"
            >
              <a-space>
                <AppIcon name="account-multiple-check" />
                <span>{{ $t('actions.editbulk') }}</span>
              </a-space>
            </a-menu-item>
            <a-menu-item
              key="subscriptions"
              @click="subscriptionsModal = true; actionMenu = false"
            >
              <a-space>
                <AppIcon name="link" />
                <span>{{ $t('subscriptions.title') }}</span>
              </a-space>
            </a-menu-item>
            <a-menu-item
              key="resetTraffic"
              @click="confirmResetTraffic"
            >
              <a-space>
                <AppIcon name="restore" />
                <span>{{ $t('actions.resetTraffic') }}</span>
              </a-space>
            </a-menu-item>
          </a-menu>
        </template>
      </a-dropdown>
    </a-col>
    <a-col>
      <a-button
        danger
        :disabled="batchTargetCount === 0"
        @click="confirmBatchDelete"
      >
        {{ $t('actions.delbulk') }}<template v-if="batchTargetCount"> ({{ batchTargetCount }})</template>
      </a-button>
    </a-col>
    <a-col>
      <a-button
        :disabled="batchTargetCount === 0"
        @click="openBatchToggle(true)"
      >
        {{ $t('ui.batchEnable') }}
      </a-button>
    </a-col>
    <a-col>
      <a-button
        :disabled="batchTargetCount === 0"
        @click="openBatchToggle(false)"
      >
        {{ $t('ui.batchDisable') }}
      </a-button>
    </a-col>
    <a-col>
      <a-button
        :disabled="total === 0 || loading || runtimeSnapshotBlocked"
        :loading="selectionLoading"
        @click="selectAllFiltered"
      >
        {{ $t('client.selectAllFiltered', { count: total }) }}
      </a-button>
    </a-col>
    <a-col v-if="isSelectionActive">
      <a-space>
        <span class="client-selected-count">{{ selectedWords }}</span>
        <a-button
          size="small"
          @click="clearSelection"
        >
          {{ $t('client.clearSelection') }}
        </a-button>
      </a-space>
    </a-col>
    <a-col>
      <a-button
        :disabled="total === 0"
        @click="exportNodesVisible = true"
      >
        <template #icon>
          <AppIcon name="download" />
        </template>
        {{ $t('client.exportNodes') }}<template v-if="exportCount"> ({{ exportCount }})</template>
      </a-button>
    </a-col>
    <a-col class="client-quick-filters-col">
      <a-space wrap>
      <a-checkable-tag
        :checked="usageFilter === 'expired'"
        @change="onUsageChip('expired')"
      >
        {{ $t('ui.expired') }} ({{ counts.expired }})
      </a-checkable-tag>
      <a-checkable-tag
        :checked="usageFilter === 'expiring'"
        @change="onUsageChip('expiring')"
      >
        {{ $t('ui.expiring') }} ({{ counts.expiring }})
      </a-checkable-tag>
      <a-checkable-tag
        :checked="usageFilter === 'quota'"
        @change="onUsageChip('quota')"
      >
        {{ $t('ui.nearQuota') }} ({{ counts.quota }})
      </a-checkable-tag>
      </a-space>
    </a-col>
    <a-col class="client-search-col">
      <a-input
        v-model:value="searchQuery"
        allow-clear
        :placeholder="$t('client.searchPlaceholder')"
        class="client-search"
      >
        <template #prefix>
          <AppIcon name="magnify" />
        </template>
      </a-input>
    </a-col>
    <a-col v-if="runtimeQuery">
      <a-tooltip :title="$t('client.refreshRuntime')">
        <a-button
          :disabled="loading || runtimeRefreshing"
          :aria-label="$t('client.refreshRuntime')"
          @click="refreshRuntimeQuery"
        >
          <template #icon>
            <AppIcon
              name="refresh"
              :spin="runtimeRefreshing || loading"
            />
          </template>
          {{ $t('client.refreshRuntime') }}
        </a-button>
      </a-tooltip>
    </a-col>
    <a-col>
      <a-popover
        v-model:open="filterMenu"
        trigger="click"
        placement="bottom"
      >
        <a-button
          type="text"
          shape="circle"
          :aria-label="$t('a11y.filter')"
        >
          <template #icon>
            <AppIcon
              :name="hasActiveFilter ? 'filter-check-outline' : 'filter-menu-outline'"
              :color="hasActiveFilter ? 'primary' : undefined"
            />
          </template>
        </a-button>
        <template #content>
          <a-form
            layout="vertical"
            style="min-width: 240px;"
          >
            <a-form-item
              :label="$t('type')"
              style="margin-bottom: 12px;"
            >
              <a-select
                v-model:value="filterSettings.state"
                :options="filterItems"
                :field-names="{ label: 'title', value: 'value' }"
                style="width: 100%"
              />
            </a-form-item>
            <a-form-item
              :label="$t('client.group')"
              style="margin-bottom: 12px;"
            >
              <a-space
                direction="vertical"
                style="width: 100%;"
              >
                <a-select
                  v-model:value="filterSettings.groupMode"
                  :options="groupModeItems"
                  :field-names="{ label: 'title', value: 'value' }"
                  style="width: 100%"
                />
                <a-select
                  v-if="filterSettings.groupMode === 'group'"
                  v-model:value="filterSettings.group"
                  show-search
                  :filter-option="false"
                  :options="groupSelectOptions"
                  :loading="groupOptions.loading.value"
                  :field-names="{ label: 'title', value: 'value' }"
                  style="width: 100%"
                  @search="onGroupSearch"
                  @dropdown-visible-change="onGroupDropdown"
                  @popup-scroll="onGroupPopupScroll"
                />
              </a-space>
            </a-form-item>
            <a-form-item
              :label="$t('client.name')"
              style="margin-bottom: 12px;"
            >
              <a-input v-model:value="filterSettings.text" />
            </a-form-item>
            <a-flex
              justify="end"
              gap="small"
            >
              <a-button
                type="default"
                danger
                @click="clearFilter"
              >
                {{ $t('client.clearFilter') }}
              </a-button>
              <a-button
                type="primary"
                @click="doFilter"
              >
                {{ $t('client.applyFilter') }}
              </a-button>
            </a-flex>
          </a-form>
        </template>
      </a-popover>
    </a-col>
  </a-row>
  <a-alert
    v-if="pageError"
    type="error"
    show-icon
    :message="pageError"
    style="margin-bottom: 12px;"
  />
  <div
    v-if="isMobile"
    class="client-cards"
  >
    <a-empty
      v-if="!displayedClients.length"
      :description="$t('ui.noDataHint')"
    />
    <a-card
      v-for="row in mobileRows"
      :key="row.id"
      size="small"
      class="client-card"
    >
      <div class="client-card-head">
        <a-switch
          :checked="row.enable"
          size="small"
          :loading="toggling[row.id]"
          @change="(v: any) => togglingRow(row, !!v)"
        />
        <span class="client-card-name">{{ row.name }}</span>
        <a-tag v-if="row.group">
          {{ row.group }}
        </a-tag>
      </div>
      <div class="client-card-meta">
        <span>{{ $t('stats.volume') }}: {{ HumanReadable.sizeFormat(row.up + row.down) }}</span>
        <span class="client-card-expiry">
          {{ $t('date.expiry') }}:
          <a-tag
            v-if="row.expiry > 0"
            class="expiry-tag"
            :color="expiryView(row.expiry).color"
          >
            {{ dateTime(row.expiry) }}
            <span
              v-if="expiryView(row.expiry).remaining"
              class="expiry-remaining"
              :class="{ 'is-bold': expiryView(row.expiry).bold }"
            >
              · {{ expiryView(row.expiry).remaining }}
            </span>
          </a-tag>
          <a-tag
            v-else
            color="green"
          >
            {{ $t('unlimited') }}
          </a-tag>
        </span>
      </div>
      <a-space>
        <a-button
          size="small"
          @click="showModal(row.id)"
        >
          {{ $t('actions.edit') }}
        </a-button>
        <a-button
          size="small"
          @click="showQrCode(row.id)"
        >
          {{ $t('a11y.qrCode') }}
        </a-button>
      </a-space>
    </a-card>
    <a-pagination
      v-if="total > 10"
      :current="currentPage"
      :page-size="pageSize"
      :total="total"
      :disabled="runtimeSnapshotBlocked || loading"
      simple
      class="client-cards-pagination"
      @change="(p: number) => goToPage(p)"
    />
  </div>
  <a-row
    v-if="!isMobile"
    :gutter="[12, 12]"
  >
    <a-col :span="24">
      <a-table
        :columns="headers"
        :data-source="displayedClients"
        :pagination="paginationConfig"
        :row-selection="rowSelection"
        :scroll="{ x: 'max-content' }"
        :loading="loading"
        row-key="id"
        size="small"
        @change="onTableChange"
      >
        <template #emptyText>
          <a-empty :description="$t('ui.noDataHint')" />
        </template>
        <template #footer>
          <div class="client-table-footer">
            <span>
              {{ $t('client.totalItems', { total }) }}
              <template v-if="hasActiveFilter || searchQuery.trim()">
                · {{ $t('client.filteredItems', { count: total }) }}
              </template>
            </span>
            <span v-if="isSelectionActive" class="client-selected-count">
              {{ selectedWords }}
            </span>
            <span v-if="sampledAt">
              {{ $t('client.runtimeSampledAt', { time: dateTime(sampledAt / 1000) }) }}
            </span>
          </div>
        </template>
        <template #bodyCell="{ column, record }">
          <template v-if="column.key === 'enable'">
            <a-switch
              :checked="record.enable"
              :loading="toggling[record.id]"
              :disabled="toggling[record.id]"
              size="small"
              @change="(val: any) => togglingRow(record, !!val)"
            />
          </template>
          <template v-else-if="column.key === 'name'">
            <div class="name-cell">
              <span
                class="name-text"
                :title="record.name"
              >{{ record.name }}</span>
              <a-tooltip :title="$t('a11y.qrCode')">
                <a-button
                  type="text"
                  shape="circle"
                  size="small"
                  :aria-label="$t('a11y.qrCode')"
                  @click="showQrCode(record.id)"
                >
                  <template #icon>
                    <AppIcon name="qrcode" />
                  </template>
                </a-button>
              </a-tooltip>
              <a-tooltip :title="$t('importNodes.copyPersonalSubscription')">
                <a-button
                  type="text"
                  shape="circle"
                  size="small"
                  :aria-label="$t('importNodes.copyPersonalSubscription')"
                  @click="copyClientSubscription(record.id)"
                >
                  <template #icon>
                    <AppIcon name="link" />
                  </template>
                </a-button>
              </a-tooltip>
            </div>
          </template>
          <template v-else-if="column.key === 'group'">
            <span
              class="group-text"
              :title="record.group"
            >{{ record.group }}</span>
          </template>
          <template v-else-if="column.key === 'inbounds'">
            <a-tooltip
              v-if="record.inbounds?.length"
              placement="left"
            >
              <template #title>
                <div dir="ltr">
                  <div
                    v-for="i in record.inbounds"
                    :key="i"
                  >
                    {{ inboundTag(i) }}
                  </div>
                </div>
              </template>
              <span class="inbound-tags">{{ (record.inbounds ?? []).map(inboundTag).join(', ') }}</span>
            </a-tooltip>
            <span v-else class="inbound-empty">-</span>
          </template>
          <template v-else-if="column.key === 'address'">
            <div class="address-cell">
              <template v-if="addressEntry(record)?.status === 'split'">
                <a-tooltip :title="$t('client.outboundSplitHint')">
                  <a-tag class="address-click" @click="openAddressDetail(record)">{{ $t('client.outboundSplit') }}</a-tag>
                </a-tooltip>
              </template>
              <template v-else-if="addressEntry(record)?.status === 'unbound'">
                <a-tooltip :title="$t('client.outboundUnboundHint')">
                  <span class="address-muted address-click" @click="openAddressDetail(record)">{{ $t('client.outboundUnbound') }}</span>
                </a-tooltip>
              </template>
              <template v-else-if="addressEntry(record)?.status === 'direct'">
                <a-tooltip :title="addressEntry(record)?.outbound">
                  <a-tag class="address-click" @click="openAddressDetail(record)">{{ $t('client.outboundDirect') }}</a-tag>
                </a-tooltip>
              </template>
              <template v-else-if="addressEntry(record)?.status === 'multi'">
                <a-tooltip :title="addressEntry(record)?.outbound">
                  <a-tag class="address-click" @click="openAddressDetail(record)">{{ $t('client.outboundMulti') }}</a-tag>
                </a-tooltip>
              </template>
              <template v-else-if="addressEntry(record)?.status === 'ok'">
                <a-tooltip placement="left">
                  <template #title>
                    <div>{{ $t('client.outboundLabel') }}: {{ addressEntry(record)?.outbound }}</div>
                    <div>{{ $t('client.outboundEndpoint') }}: {{ addressWithPort(record) }}</div>
                  </template>
                  <span class="address-text address-click" @click="openAddressDetail(record)">{{ addressEntry(record)?.address }}</span>
                </a-tooltip>
                <a-tooltip :title="$t('client.outboundCopy')">
                  <a-button
                    type="text"
                    size="small"
                    :aria-label="$t('client.outboundCopy')"
                    @click.stop="copyAddress(record)"
                  >
                    <AppIcon name="content-copy" />
                  </a-button>
                </a-tooltip>
              </template>
              <template v-else>
                <a-tooltip :title="addressEntry(record)?.outbound">
                  <span class="address-muted address-click" @click="openAddressDetail(record)">—</span>
                </a-tooltip>
              </template>
            </div>
          </template>
          <template v-else-if="column.key === 'dates'">
            <div class="date-cell">
              <a-tooltip :title="$t('date.created')">
                <a-tag
                  v-if="record.createdAt > 0"
                  class="date-tag"
                >
                  {{ dateTime(record.createdAt) }}
                </a-tag>
                <a-tag
                  v-else
                  class="date-tag"
                >
                  -
                </a-tag>
              </a-tooltip>
              <a-tooltip :title="$t('date.expiry')">
                <a-tag
                  v-if="record.expiry > 0"
                  class="date-tag expiry-tag"
                  :color="expiryView(record.expiry).color"
                >
                  {{ dateTime(record.expiry) }}
                  <span
                    v-if="expiryView(record.expiry).remaining"
                    class="expiry-remaining"
                    :class="{ 'is-bold': expiryView(record.expiry).bold }"
                  >
                    · {{ expiryView(record.expiry).remaining }}
                  </span>
                </a-tag>
                <a-tag
                  v-else
                  class="date-tag"
                  color="green"
                >
                  {{ $t('unlimited') }}
                </a-tag>
              </a-tooltip>
            </div>
          </template>
          <template v-else-if="column.key === 'volume'">
            <a-tooltip :title="'↓' + HumanReadable.sizeFormat(record.down) + ' - ' + HumanReadable.sizeFormat(record.up) + '↑'">
              <a-tag :color="record.volume == 0 ? 'green' : record.volume <= (record.up + record.down) ? 'red' : undefined">
                {{ HumanReadable.sizeFormat(record.up + record.down) + ' / ' + (record.volume == 0 ? $t('unlimited') : HumanReadable.sizeFormat(record.volume)) }}
              </a-tag>
            </a-tooltip>
            <a-progress
              v-if="record.volume > 0"
              :percent="percent(record)"
              :stroke-color="percentColor(record)"
              :show-info="false"
              size="small"
              style="margin-top: 2px;"
            />
          </template>
          <template v-else-if="column.key === 'online'">
            <span
              v-if="!runtimeAvailable(record)"
              class="runtime-unavailable"
              :title="$t('client.runtimeUnavailable')"
            >{{ $t('client.runtimeUnavailable') }}</span>
            <a-tooltip
              v-else-if="onlineNow(record)"
              :title="$t('sessions.title')"
            >
              <a-tag
                color="green"
                style="cursor: pointer;"
                @click="showSessions(record)"
              >
                {{ $t('online') }}
              </a-tag>
            </a-tooltip>
            <template v-else>
              -
            </template>
          </template>
          <template v-else-if="column.key === 'connections'">
            <span
              v-if="!runtimeAvailable(record)"
              class="runtime-unavailable"
              :title="$t('client.runtimeUnavailable')"
            >{{ $t('client.runtimeUnavailable') }}</span>
            <a-tooltip
              v-else
              :title="connHint(record)"
            >
              <a-tag
                :color="connColor(record)"
                style="cursor: pointer; font-variant-numeric: tabular-nums;"
                @click="showSessions(record)"
              >
                {{ activeConns(record) }} / {{ connLimitText(record) }}
              </a-tag>
            </a-tooltip>
          </template>
          <template v-else-if="column.key === 'ips'">
            <span
              v-if="!runtimeAvailable(record)"
              class="runtime-unavailable"
              :title="$t('client.runtimeUnavailable')"
            >{{ $t('client.runtimeUnavailable') }}</span>
            <a-tooltip
              v-else
              :title="ipHint(record)"
            >
              <a-tag
                :color="ipColor(record)"
                style="cursor: pointer; font-variant-numeric: tabular-nums;"
                @click="showIps(record)"
              >
                {{ activeIPs(record) }} / {{ ipLimitText(record) }}
              </a-tag>
            </a-tooltip>
          </template>
          <template v-else-if="column.key === 'speed'">
            <div class="speed-cell">
              <span
                v-if="!runtimeAvailable(record)"
                class="runtime-unavailable"
                :title="$t('client.runtimeUnavailable')"
              >{{ $t('client.runtimeUnavailable') }}</span>
              <a-tag
                v-else
                style="margin-inline-end: 0; font-variant-numeric: tabular-nums; white-space: nowrap;"
              >
                {{ speedPair(record) }}
              </a-tag>
              <div
                v-if="record.dynamicDownActive"
                class="dynamic-limit"
                :title="dynamicLimitText(record)"
              >
                {{ dynamicLimitText(record) }}
              </div>
            </div>
          </template>
          <template v-else-if="column.key === 'onlineAt'">
            <a-tooltip
              v-if="record.onlineAt > 0"
              :title="new Date(record.onlineAt * 1000).toLocaleString(locale)"
            >
              <span>{{ new Date(record.onlineAt * 1000).toLocaleString(locale) }}</span>
            </a-tooltip>
            <template v-else>
              -
            </template>
          </template>
          <template v-else-if="column.key === 'actions'">
            <a-space :size="4">
              <a-tooltip :title="$t('actions.edit')">
                <a-button
                  type="text"
                  shape="circle"
                  size="small"
                  :aria-label="$t('actions.edit')"
                  @click="showModal(record.id)"
                >
                  <template #icon>
                    <AppIcon name="pencil" />
                  </template>
                </a-button>
              </a-tooltip>
              <a-popconfirm
                v-model:open="delOverlay[record.id]"
                :title="`${$t('confirm')} ${record.name}? ${$t('client.deleteHint')}`"
                :ok-text="$t('yes')"
                :cancel-text="$t('no')"
                ok-type="danger"
                @confirm="delClient(record.id)"
              >
                <a-button
                  type="text"
                  shape="circle"
                  size="small"
                  danger
                  :aria-label="$t('actions.del')"
                >
                  <template #icon>
                    <AppIcon name="delete" />
                  </template>
                </a-button>
              </a-popconfirm>
              <a-tooltip
                v-if="Data().enableTraffic"
                :title="$t('stats.graphTitle')"
              >
                <a-button
                  type="text"
                  shape="circle"
                  size="small"
                  :aria-label="$t('stats.graphTitle')"
                  @click="showStats(record)"
                >
                  <template #icon>
                    <AppIcon name="chart-line" />
                  </template>
                </a-button>
              </a-tooltip>
            </a-space>
          </template>
        </template>
      </a-table>
    </a-col>
  </a-row>
  <a-modal
    :open="addressDetailUser !== null"
    :title="$t('client.outboundDetail')"
    :footer="null"
    @cancel="closeAddressDetail"
  >
    <template v-if="addressDetailEntry">
      <p class="address-detail-hint">
        {{ $t('client.outboundDetailHint') }}
      </p>
      <a-descriptions
        :column="1"
        size="small"
        bordered
      >
        <a-descriptions-item :label="$t('client.outboundStatus')">
          {{ outboundStatusLabel(addressDetailEntry) }}
        </a-descriptions-item>
        <a-descriptions-item :label="$t('client.outboundReason')">
          {{ outboundReasonText(addressDetailEntry) }}
        </a-descriptions-item>
        <a-descriptions-item
          v-if="addressDetailEntry.outbound"
          :label="$t('client.outboundLabel')"
        >
          {{ addressDetailEntry.outbound }}
        </a-descriptions-item>
        <a-descriptions-item
          v-if="addressDetailEntry.address"
          :label="$t('client.outboundEndpoint')"
        >
          {{ addressDetailEntry.address }}:{{ addressDetailEntry.port }}
        </a-descriptions-item>
        <a-descriptions-item :label="$t('client.outboundRule')">
          <template v-if="addressDetailEntry.ruleIndex !== undefined && addressDetailEntry.ruleIndex >= 0">
            <span>#{{ addressDetailEntry.ruleIndex + 1 }}</span>
            <code class="rule-json">{{ ruleText(addressDetailEntry.rule) }}</code>
          </template>
          <template v-else-if="addressDetailEntry.final">
            {{ $t('client.outboundFinalRule') }}
          </template>
          <template v-else>
            {{ $t('client.outboundNoRule') }}
          </template>
        </a-descriptions-item>
      </a-descriptions>
      <div
        v-if="addressDetailEntry.candidates?.length"
        class="address-candidates"
      >
        <div class="address-candidates-title">
          {{ $t('client.outboundCandidates') }}
        </div>
        <ul>
          <li
            v-for="(candidate, index) in addressDetailEntry.candidates"
            :key="index"
          >
            <strong>{{ candidate.outbound || $t('client.outboundUnbound') }}</strong>
            <span v-if="candidate.final"> · {{ $t('client.outboundFinalRule') }}</span>
            <span v-else-if="candidate.ruleIndex >= 0"> · {{ $t('client.outboundRuleIndex', { n: candidate.ruleIndex + 1 }) }}</span>
            <span v-if="candidate.reject"> · {{ $t('client.outboundReject') }}</span>
          </li>
        </ul>
      </div>
      <a-button
        v-if="addressDetailEntry.ruleIndex !== undefined && addressDetailEntry.ruleIndex >= 0"
        type="primary"
        size="small"
        @click="viewAddressRule"
      >
        {{ $t('client.outboundViewRule') }}
      </a-button>
    </template>
  </a-modal>
</template>
<script lang="ts" setup>
import Data from '@/store/modules/data'
import ClientModal from '@/layouts/modals/Client.vue'
import ClientAddBulk from '@/layouts/modals/ClientAddBulk.vue'
import ClientImportNodes from '@/layouts/modals/ClientImportNodes.vue'
import SubscriptionsModal from '@/layouts/modals/Subscriptions.vue'
import ClientEditBulk from '@/layouts/modals/ClientEditBulk.vue'
import QrCode from '@/layouts/modals/QrCode.vue'
import ClientNodesExport from '@/layouts/modals/ClientNodesExport.vue'
import Stats from '@/layouts/modals/Stats.vue'
import Sessions from '@/layouts/modals/Sessions.vue'
import UserIps from '@/layouts/modals/UserIps.vue'
import type { ClientApply, ClientFilter, ClientSortKey, ClientSortOrder, ClientPageRow } from '@/types/clients'
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { HumanReadable } from '@/plugins/utils'
import { i18n, locale } from '@/locales'
import { push } from 'notivue'
import HttpUtils from '@/plugins/httputil'
import { formatSpeedPair } from '@/utils/formatSpeed'
import { outboundAddressText, outboundAddressWithPort, type OutboundAddressEntry } from '@/utils/outboundAddress'
import { formatDateTime } from '@/utils/formatDate'
import { expiryInfo } from '@/utils/expiry'
import { useRouter } from 'vue-router'
import { useClientPage } from '@/clients/useClientPage'
import { useRemoteOptions } from '@/clients/useRemoteOptions'
import { isSelectionUnavailable } from '@/clients/api'

type ClientRow = ClientPageRow

const router = useRouter()
const clientPage = useClientPage()
const {
  filter,
  page: currentPage,
  limit,
  sort,
  order,
  items,
  total,
  counts,
  sampledAt,
  runtimeQuery,
  runtimeSnapshot,
  runtimeSnapshotStale,
  loading: pageLoading,
  error: pageError,
  selectedIds,
  snapshot,
  excludeIds,
  selectedCount,
  snapshotCount,
  hasSnapshot,
  toggling,
  selectionActive,
  targetInfo,
  clearSelection,
  setSelectedIds,
  freezeFilterSnapshot,
  createSelection,
  refreshPage,
  refreshRuntime,
  start,
  stop,
  setSearch,
  applyFilter,
  clearFilter: clearServerFilter,
  toggleUsageFilter,
  setSort,
  setPageSize,
  goToPage,
  toggleEnable,
  deleteClient,
  runBatch,
  applyStateLabel,
} = clientPage

const displayedClients = items
const hasActiveFilter = computed(() => Object.keys(clientPage.activeFilter()).length > 0)
const runtimeSnapshotBlocked = computed(() =>
  runtimeQuery.value && (runtimeSnapshotStale.value || runtimeSnapshot.value === ''))
const isSelectionActive = computed(() => selectionActive())
const pageSize = limit
const loadedOnce = ref(false)
const loading = computed(() => pageLoading.value || !loadedOnce.value)
const selectionLoading = ref(false)

// Remote group options for the filter popover; no full client list is read.
const groupOptions = useRemoteOptions('group')
const groupSelectOptions = computed(() => {
  const list = groupOptions.options.value.map(option => ({ title: option.label, value: String(option.value) }))
  const current = filterSettings.value.groupMode === 'group' ? filterSettings.value.group : ''
  if (current && !list.some(option => option.value === current)) {
    list.unshift({ title: current, value: current })
  }
  return list
})

// Inbound labels for the current page only, echoed by bounded ids queries.
const inboundOptions = useRemoteOptions('inbound')
const inboundLabelMap = computed(() => {
  const map = new Map<number, string>()
  for (const option of inboundOptions.options.value) {
    map.set(Number(option.value), option.label)
  }
  return map
})
const currentPageInboundIds = computed(() => {
  const ids = new Set<number>()
  for (const row of items.value) {
    for (const id of row.inbounds ?? []) ids.add(Number(id))
  }
  return Array.from(ids).filter(id => Number.isInteger(id) && id > 0)
})
const inboundTag = (id: number): string => inboundLabelMap.value.get(Number(id)) ?? `#${id}`

const exportFilter = computed((): ClientFilter => clientPage.activeFilter())
const exportSelection = computed(() => snapshot.value
  ? { ...snapshot.value, excludeIds: excludeIds.value.slice() }
  : null)

const activeConns = (row: ClientRow): number => row.runtime?.connections ?? 0
const onlineNow = (row: ClientRow): boolean => row.runtime?.online === true
const runtimeAvailable = (row: ClientRow): boolean => row.runtime !== null && row.runtime !== undefined
const connLimit = (c: ClientRow): number => (c.maxConns && c.maxConns > 0 ? c.maxConns : 0)
const connLimitText = (c: ClientRow): string => connLimit(c) > 0 ? String(connLimit(c)) : '∞'
const connColor = (c: ClientRow): string | undefined => {
  const limit = connLimit(c)
  const active = activeConns(c)
  if (limit > 0 && active >= limit) return 'red'
  if (limit > 0 && active >= Math.ceil(limit * 0.8)) return 'orange'
  return undefined
}
const connHint = (c: ClientRow): string => i18n.global.t('client.connectionsHint', {
  current: activeConns(c),
  limit: connLimitText(c)
})
const activeIPs = (row: ClientRow): number => row.runtime?.ips ?? 0
const ipLimit = (c: ClientRow): number => (c.ipLimit && c.ipLimit > 0 ? c.ipLimit : 0)
const ipLimitText = (c: ClientRow): string => ipLimit(c) > 0 ? String(ipLimit(c)) : '∞'
const ipColor = (c: ClientRow): string | undefined => {
  const limit = ipLimit(c)
  const active = activeIPs(c)
  if (limit > 0 && active >= limit) return 'red'
  if (limit > 0 && active >= Math.ceil(limit * 0.8)) return 'orange'
  return undefined
}
const ipHint = (c: ClientRow): string => i18n.global.t('client.ipHint', {
  current: activeIPs(c),
  limit: ipLimitText(c)
})
const speedPair = (row: ClientRow): string => {
  const runtime = row.runtime
  if (!runtime) return '—'
  return formatSpeedPair(
    runtime.upBps == null ? null : runtime.upBps * 8,
    runtime.downBps == null ? null : runtime.downBps * 8,
  )
}

const actionMenu = ref(false)
const importNodesModal = ref(false)
const subscriptionsModal = ref(false)
const filterMenu = ref(false)
const filterSettings = ref<{ state: ClientFilter['state']; groupMode: 'all' | 'ungrouped' | 'group'; group: string; text: string }>({
  state: 'all',
  groupMode: 'all',
  group: '',
  text: '',
})
const groupModeItems = [
  { title: i18n.global.t('all'), value: 'all' },
  { title: i18n.global.t('none'), value: 'ungrouped' },
  { title: i18n.global.t('client.group'), value: 'group' },
]
const filterItems = [
  { title: i18n.global.t('all'), value: 'all' },
  { title: i18n.global.t('disable'), value: 'disable' },
  { title: i18n.global.t('date.expired'), value: 'expired' },
  { title: i18n.global.t('date.expiringWithinDays', { days: 7 }), value: 'expiring7' },
  { title: i18n.global.t('online'), value: 'online' },
]

const dynamicLimitText = (record: ClientRow): string => {
  const mbps = record.effectiveDownMbps ?? record.downMbps ?? 0
  const remaining = Math.max(0, Math.round(record.dynamicDownRemaining ?? 0))
  const left = remaining >= 60
    ? i18n.global.t('client.dynamicRemainingMinutes', { n: Math.ceil(remaining / 60) })
    : i18n.global.t('client.dynamicRemainingSeconds', { n: remaining })
  return i18n.global.t('client.dynamicLimitActive', { mbps, remaining: left })
}

const addressEntry = (row: ClientRow): OutboundAddressEntry | null =>
  (row.outboundAddress as OutboundAddressEntry | null | undefined) ?? null

const addressDetailUser = ref<string | null>(null)
const addressDetailEntry = ref<OutboundAddressEntry | null>(null)
const openAddressDetail = (row: ClientRow) => {
  addressDetailUser.value = row.name
  addressDetailEntry.value = addressEntry(row)
}

const closeAddressDetail = () => {
  addressDetailUser.value = null
  addressDetailEntry.value = null
}

const outboundStatusLabel = (entry: OutboundAddressEntry): string => {
  switch (entry.status) {
    case 'ok': return addressWithPortName(entry)
    case 'direct': return i18n.global.t('client.outboundDirect')
    case 'multi': return i18n.global.t('client.outboundMulti')
    case 'split': return i18n.global.t('client.outboundSplit')
    case 'unbound': return i18n.global.t('client.outboundUnbound')
    default: return '—'
  }
}
const addressWithPortName = (entry: OutboundAddressEntry): string => {
  if (!entry.address) return '—'
  return entry.port ? `${entry.address}:${entry.port}` : entry.address
}
const outboundReasonText = (entry: OutboundAddressEntry): string => {
  const n = (entry.ruleIndex ?? -1) + 1
  switch (entry.reason) {
    case 'rule': return i18n.global.t('client.outboundReasonRule', { n })
    case 'final': return i18n.global.t('client.outboundReasonFinal')
    case 'direct': return i18n.global.t('client.outboundReasonDirect')
    case 'selector': return i18n.global.t('client.outboundReasonSelector')
    case 'urltest': return i18n.global.t('client.outboundReasonUrltest')
    case 'split': return i18n.global.t('client.outboundReasonSplit')
    case 'reject': return i18n.global.t('client.outboundReasonReject')
    case 'missing-outbound': return i18n.global.t('client.outboundReasonMissing')
    case 'no-address': return i18n.global.t('client.outboundReasonNoAddress')
    default: return i18n.global.t('client.outboundReasonUnbound')
  }
}
const ruleText = (rule: unknown): string => {
  if (!rule) return ''
  try {
    const parsed = typeof rule === 'string' ? JSON.parse(rule) : rule
    if (parsed && typeof parsed === 'object') {
      const copy = { ...(parsed as Record<string, unknown>) }
      delete copy.action
      delete copy.outbound
      return JSON.stringify(copy)
    }
    return String(rule)
  } catch {
    return String(rule)
  }
}
const viewAddressRule = () => {
  const index = addressDetailEntry.value?.ruleIndex
  if (index === undefined || index < 0) return
  closeAddressDetail()
  router.push({ path: '/rules', query: { rule: String(index) } })
}
const addressWithPort = (row: ClientRow): string => outboundAddressWithPort(addressEntry(row))
const dateTime = (unixSeconds?: number): string => formatDateTime(unixSeconds) || '-'
const copyAddress = async (row: ClientRow) => {
  const address = outboundAddressText(addressEntry(row))
  if (!address) return
  try {
    await navigator.clipboard.writeText(address)
    push.success({ title: i18n.global.t('success'), message: i18n.global.t('client.outboundCopy') })
  } catch {
    push.error({ title: i18n.global.t('failed'), message: i18n.global.t('client.outboundCopy') })
  }
}

const sortOrderOf = (key: ClientSortKey): 'ascend' | 'descend' | undefined => {
  if (sort.value !== key) return undefined
  return order.value === 'asc' ? 'ascend' : 'descend'
}
const headers = computed(() => [
  { title: i18n.global.t('enable'), dataIndex: 'enable', key: 'enable', width: 64, sorter: true, sortOrder: sortOrderOf('enable'), sortDirections: ['ascend', 'descend'] },
  { title: i18n.global.t('client.name'), dataIndex: 'name', key: 'name', width: 200, sorter: true, sortOrder: sortOrderOf('name'), sortDirections: ['ascend', 'descend'] },
  { title: i18n.global.t('client.group'), dataIndex: 'group', key: 'group', width: 100, sorter: true, sortOrder: sortOrderOf('group'), sortDirections: ['ascend', 'descend'] },
  { title: i18n.global.t('pages.inbounds'), dataIndex: 'inbounds', key: 'inbounds', width: 120, sorter: true, sortOrder: sortOrderOf('inbounds'), sortDirections: ['ascend', 'descend'] },
  { title: i18n.global.t('client.outboundAddress'), key: 'address', width: 160, sorter: true, sortOrder: sortOrderOf('address'), sortDirections: ['ascend', 'descend'] },
  { title: i18n.global.t('client.createdExpiry'), key: 'dates', width: 250 },
  { title: i18n.global.t('online'), key: 'online', width: 66, sorter: true, sortOrder: sortOrderOf('online'), sortDirections: ['ascend', 'descend'] },
  { title: i18n.global.t('client.connections'), key: 'connections', width: 74, sorter: true, sortOrder: sortOrderOf('connections'), sortDirections: ['ascend', 'descend'] },
  { title: i18n.global.t('client.ips'), key: 'ips', width: 72, sorter: true, sortOrder: sortOrderOf('ips'), sortDirections: ['ascend', 'descend'] },
  { title: i18n.global.t('stats.volume'), dataIndex: 'volume', key: 'volume', width: 125, sorter: true, sortOrder: sortOrderOf('volume'), sortDirections: ['ascend', 'descend'] },
  { title: i18n.global.t('client.speed'), key: 'speed', width: 181, sorter: true, sortOrder: sortOrderOf('speed'), sortDirections: ['ascend', 'descend'] },
  { title: i18n.global.t('actions.action'), key: 'actions', width: 100 },
  { title: i18n.global.t('date.lastOnline'), dataIndex: 'onlineAt', key: 'onlineAt', width: 125, sorter: true, sortOrder: sortOrderOf('onlineAt'), sortDirections: ['ascend', 'descend'] },
  { title: i18n.global.t('client.desc'), dataIndex: 'desc', key: 'desc', width: 95, sorter: true, sortOrder: sortOrderOf('desc'), sortDirections: ['ascend', 'descend'] },
])

const searchQuery = ref('')
const usageFilter = computed(() => filter.usage)

const now = ref(Date.now())
const expiryView = (expiry: number) => {
  const info = expiryInfo(expiry, now.value)
  switch (info.state) {
    case 'unlimited':
      return { color: 'green' as const, remaining: '', bold: false }
    case 'expired':
      return { color: 'red' as const, remaining: i18n.global.t('date.expired'), bold: false }
    case 'withinWeek':
      return { color: 'orange' as const, remaining: i18n.global.t('date.remainingDays', { n: info.days }), bold: false }
    case 'lastDay':
      return { color: 'orange' as const, remaining: i18n.global.t('date.remainingHours', { n: info.hours }), bold: true }
    case 'lastHour':
      return {
        color: 'orange' as const,
        remaining: info.underHour ? i18n.global.t('date.lessThanHour') : i18n.global.t('date.remainingHours', { n: 1 }),
        bold: true,
      }
    default:
      return { color: undefined, remaining: '', bold: false }
  }
}

const isMobile = ref(typeof window !== 'undefined' && window.innerWidth < 768)
const onResize = () => { isMobile.value = window.innerWidth < 768 }
const mobileRows = computed(() => items.value)

let searchTimer: ReturnType<typeof setTimeout> | null = null
watch(searchQuery, (value) => {
  if (searchTimer !== null) clearTimeout(searchTimer)
  searchTimer = setTimeout(() => {
    searchTimer = null
    void setSearch(value)
  }, 250)
})

const onTableChange = async (pagination: unknown, _filters: unknown, sorter: unknown, extra: unknown) => {
  const action = (extra as { action?: string } | undefined)?.action
  if (action === 'sort') {
    const s = sorter as { columnKey?: string; field?: string; order?: string | null } | undefined
    const key = (s?.columnKey ?? s?.field ?? 'id') as ClientSortKey
    if (!s?.order) {
      await setSort('id', 'asc')
    } else {
      const nextOrder: ClientSortOrder = s.order === 'descend' ? 'desc' : 'asc'
      await setSort(key, nextOrder)
    }
    return
  }
  if (action === 'paginate' || !action) {
    const p = pagination as { current?: number; pageSize?: number } | undefined
    const nextSize = Number(p?.pageSize)
    if (nextSize > 0 && nextSize !== limit.value) {
      await setPageSize(nextSize)
      return
    }
    const nextPage = Number(p?.current)
    if (nextPage > 0) await goToPage(nextPage)
  }
}

const paginationConfig = computed(() => {
  const count = total.value
  if (count <= 10) return false
  return {
    current: currentPage.value,
    pageSize: limit.value,
    total: count,
    disabled: runtimeSnapshotBlocked.value || loading.value,
    showSizeChanger: true,
    pageSizeOptions: ['10', '25', '50', '100'],
    showQuickJumper: true,
    showTotal: (n: number, range: [number, number]) => `${range[0]}-${range[1]} / ${n}`,
  }
})

const selectedWords = computed(() => {
  if (snapshot.value) {
    const parts = [i18n.global.t('client.snapshotSelected', { count: snapshotCount.value })]
    if (excludeIds.value.length) parts.push(i18n.global.t('client.excludedCount', { count: excludeIds.value.length }))
    return parts.join(' · ')
  }
  return selectedCount.value ? i18n.global.t('client.selectedItems', { count: selectedCount.value }) : ''
})
const exportCount = computed(() => snapshot.value ? snapshotCount.value : selectedCount.value)

const rowSelection = computed(() => ({
  selectedRowKeys: snapshot.value ? [] : selectedIds.value,
  preserveSelectedRowKeys: true,
  getCheckboxProps: () => ({ disabled: hasSnapshot.value }),
  onChange: (keys: (string | number)[]) => setSelectedIds(keys),
}))

const onGroupSearch = (query: string) => { groupOptions.search(query) }
const onGroupPopupScroll = (event: { target?: { scrollTop?: number, scrollHeight?: number, clientHeight?: number }, currentTarget?: { scrollTop?: number, scrollHeight?: number, clientHeight?: number } }) => {
  const el = event?.target ?? event?.currentTarget
  if (!el || !groupOptions.hasMore.value) return
  if ((el.scrollTop ?? 0) + (el.clientHeight ?? 0) >= (el.scrollHeight ?? 0) - 24) {
    void groupOptions.loadMore()
  }
}
const onGroupDropdown = (open: boolean) => {
  if (open) void groupOptions.searchNow('')
}
const selectAllFiltered = async () => {
  if (selectionLoading.value || total.value <= 0) return
  selectionLoading.value = true
  try {
    const result = await freezeFilterSnapshot()
    if (!result.ok && result.detail) {
      push.error({ title: i18n.global.t('failed'), message: result.detail.message })
    }
  } finally {
    selectionLoading.value = false
  }
}

const batchTargetCount = computed(() => {
  return targetInfo()?.count ?? 0
})
const batchError = ref('')
const batchApply = ref<ClientApply | null>(null)
const batchDone = ref(false)

const resetBatchResult = () => {
  batchError.value = ''
  batchApply.value = null
  batchDone.value = false
}

const batchDeleteModal = ref(false)
const batchDeleteLoading = ref(false)
const confirmBatchDelete = () => {
  if (batchTargetCount.value <= 0) return
  resetBatchResult()
  batchDeleteModal.value = true
}
const deleteSelected = async () => {
  if (batchDeleteLoading.value || batchDone.value) return
  batchDeleteLoading.value = true
  try {
    const result = await runBatch('delete', {})
    if (result.ok && result.result) {
      batchApply.value = result.result.apply
      batchDone.value = true
      batchError.value = result.result.apply?.state === 'failed'
        ? (result.result.apply.error || i18n.global.t('client.applyFailed'))
        : ''
      clearSelection()
    } else {
      batchError.value = result.detail?.message || i18n.global.t('failed')
      batchApply.value = null
    }
  } finally {
    batchDeleteLoading.value = false
  }
}
const closeBatchDelete = () => {
  batchDeleteModal.value = false
  resetBatchResult()
}

const batchToggleModal = ref(false)
const batchToggleLoading = ref(false)
const batchToggleEnable = ref(true)
const openBatchToggle = (enable: boolean) => {
  if (batchTargetCount.value <= 0) return
  batchToggleEnable.value = enable
  resetBatchResult()
  batchToggleModal.value = true
}
const confirmBatchToggle = async () => {
  if (batchToggleLoading.value || batchDone.value) return
  batchToggleLoading.value = true
  try {
    const result = await runBatch('patch', { enable: batchToggleEnable.value })
    if (result.ok && result.result) {
      batchApply.value = result.result.apply
      batchDone.value = true
      batchError.value = result.result.apply?.state === 'failed'
        ? (result.result.apply.error || i18n.global.t('client.applyFailed'))
        : ''
      clearSelection()
    } else {
      batchError.value = result.detail?.message || i18n.global.t('failed')
      batchApply.value = null
    }
  } finally {
    batchToggleLoading.value = false
  }
}
const closeBatchToggle = () => {
  batchToggleModal.value = false
  resetBatchResult()
}

const resetTrafficModal = ref(false)
const resetTrafficLoading = ref(false)
const resetTrafficPreparing = ref(false)
const resetTrafficTarget = ref<{ selectionId: string; count: number } | null>(null)
const resetTrafficError = ref('')
const resetTrafficApply = ref<ClientApply | null>(null)
const resetTrafficDone = ref(false)
const confirmResetTraffic = async () => {
  actionMenu.value = false
  resetTrafficError.value = ''
  resetTrafficApply.value = null
  resetTrafficDone.value = false
  resetTrafficTarget.value = null
  resetTrafficModal.value = true
  resetTrafficPreparing.value = true
  // "Reset all traffic" keeps its old meaning: a frozen snapshot of all
  // clients (empty filter), not just the current page/filter.
  const result = await createSelection({ q: '', text: '', group: '', state: 'all', usage: 'all' })
  resetTrafficPreparing.value = false
  if (!result.ok || !result.snapshot) {
    resetTrafficError.value = result.detail?.message || i18n.global.t('failed')
    return
  }
  resetTrafficTarget.value = { selectionId: result.snapshot.selectionId, count: result.snapshot.count }
}
const resetTraffic = async () => {
  if (resetTrafficLoading.value || resetTrafficDone.value || !resetTrafficTarget.value) return
  resetTrafficLoading.value = true
  try {
    const result = await runBatch('resetUsage', {}, undefined, {
      target: { selectionId: resetTrafficTarget.value.selectionId, excludeIds: [] },
      count: resetTrafficTarget.value.count,
      snapshotExcludes: 0,
    })
    if (result.ok && result.result) {
      resetTrafficApply.value = result.result.apply
      resetTrafficDone.value = true
      resetTrafficError.value = result.result.apply?.state === 'failed'
        ? (result.result.apply.error || i18n.global.t('client.applyFailed'))
        : ''
    } else {
      resetTrafficError.value = result.detail?.message || i18n.global.t('failed')
      if (isSelectionUnavailable({ success: false, msg: resetTrafficError.value, obj: result.detail?.raw }
        ) || result.detail?.code === 'SELECTION_EXPIRED' || result.detail?.code === 'SELECTION_NOT_FOUND') {
        resetTrafficTarget.value = null
        push.error({ title: i18n.global.t('failed'), message: i18n.global.t('client.selectionExpired') })
      }
    }
  } finally {
    resetTrafficLoading.value = false
  }
}
const closeResetTraffic = () => {
  resetTrafficModal.value = false
  resetTrafficTarget.value = null
  resetTrafficError.value = ''
  resetTrafficApply.value = null
  resetTrafficDone.value = false
}

const modal = ref({ visible: false, id: 0 })
const showModal = (id: number) => {
  modal.value.id = id
  modal.value.visible = true
}
const closeModal = () => { modal.value.visible = false }
const onClientSaved = async () => {
  await refreshPage()
  await refreshRuntime()
}

const togglingRow = async (row: ClientRow, val: boolean) => {
  await toggleEnable(row, val)
}

const delOverlay = ref<Record<number, boolean>>({})
const delClient = async (id: number) => {
  const result = await deleteClient(id)
  if (result.ok) delOverlay.value[id] = false
}

const qrcode = ref({ visible: false, id: 0 })
const copyClientSubscription = async (id: number) => {
  const msg = await HttpUtils.post<{ link: string }>('api/enableClientSubscription', { clientId: id })
  if (msg.success && msg.obj?.link) {
    try {
      await navigator.clipboard.writeText(msg.obj.link)
      push.success({ title: i18n.global.t('success'), message: i18n.global.t('copyToClipboard') })
    } catch {
      push.error({ title: i18n.global.t('failed'), message: i18n.global.t('copyToClipboard') })
    }
  }
}
const showQrCode = (id: number) => {
  qrcode.value.id = id
  qrcode.value.visible = true
}
const closeQrCode = () => { qrcode.value.visible = false }

const canonicalClientId = (id: unknown): string => {
  if (typeof id !== 'number' || !Number.isSafeInteger(id) || id <= 0) return ''
  return String(id)
}
const stats = ref({ visible: false, resource: 'client', tag: '', displayName: '' })
const showStats = (row: ClientRow) => {
  // Stable ID is the new history tag; the name is only the display label and
  // the explicitly selected legacy by-name scope.
  const id = canonicalClientId(row.id)
  stats.value = {
    visible: true,
    resource: id ? 'client' : 'user',
    tag: id || row.name,
    displayName: row.name,
  }
}
const closeStats = () => { stats.value.visible = false }

const sessions = ref<{ visible: boolean; tag: string; clientId?: number }>({ visible: false, tag: '' })
const showSessions = (row: ClientRow) => {
  // Stable ID identifies the client; the name is only the modal title text.
  sessions.value = { visible: true, tag: row.name, clientId: row.id }
}
const closeSessions = () => { sessions.value.visible = false }

const ips = ref<{ visible: boolean; tag: string; clientId: number | null }>({ visible: false, tag: '', clientId: null })
const showIps = (row: ClientRow) => {
  // Stable ID identifies the client; the name is only the modal title text.
  ips.value = { visible: true, tag: row.name, clientId: row.id }
}
const closeIps = () => { ips.value.visible = false }

const runtimeRefreshing = ref(false)
const refreshRuntimeQuery = async () => {
  if (runtimeRefreshing.value || loading.value) return
  runtimeRefreshing.value = true
  try {
    await refreshPage()
  } finally {
    runtimeRefreshing.value = false
  }
}

const doFilter = async () => {
  const mode = filterSettings.value.groupMode
  const next = {
    state: (filterSettings.value.state || 'all') as ClientFilter['state'],
    group: mode === 'all' ? null : mode === 'ungrouped' ? '' : filterSettings.value.group,
    text: filterSettings.value.text,
  }
  const result = await applyFilter(next)
  if (result.ok) filterMenu.value = false
}
const clearFilter = async () => {
  filterSettings.value = { state: 'all', groupMode: 'all', group: '', text: '' }
  const result = await clearServerFilter()
  if (result.ok) filterMenu.value = false
}
const onUsageChip = async (key: 'expired' | 'expiring' | 'quota') => {
  await toggleUsageFilter(key)
}

const addBulkModal = ref(false)
const addBulk = () => {
  addBulkModal.value = true
  actionMenu.value = false
}
const closeAddBulk = () => { addBulkModal.value = false }

const editBulkModal = ref(false)
const editBulk = () => {
  editBulkModal.value = true
  actionMenu.value = false
}
const closeEditBulk = () => { editBulkModal.value = false }
const onEditBulkDone = async () => {
  await refreshPage()
  await refreshRuntime()
}

const exportNodesVisible = ref(false)

const onChildRefresh = async () => {
  await refreshPage()
  await refreshRuntime()
  void Data().loadClientsBootstrap()
}

const percent = (c: ClientRow) => c.volume > 0 ? Math.round((c.up + c.down) * 100 / c.volume) : 0
const percentColor = (c: ClientRow) => (c.up + c.down) >= c.volume ? '#ff4d4f' : percent(c) > 90 ? '#faad14' : '#52c41a'

let nowTimer: ReturnType<typeof setInterval> | null = null
let inboundTimer: ReturnType<typeof setTimeout> | null = null

const resolvePageInboundLabels = () => {
  if (inboundTimer !== null) clearTimeout(inboundTimer)
  inboundTimer = setTimeout(() => {
    inboundTimer = null
    const ids = currentPageInboundIds.value.filter(id => !inboundLabelMap.value.has(id))
    if (ids.length) void inboundOptions.resolveIds(ids)
  }, 0)
}
const currentPageInboundKey = computed(() => currentPageInboundIds.value.join(','))
watch(currentPageInboundKey, () => resolvePageInboundLabels())

onMounted(async () => {
  document.addEventListener('visibilitychange', onVisibilityOnly)
  window.addEventListener('resize', onResize)
  nowTimer = setInterval(() => { now.value = Date.now() }, 30000)
  const q = router.currentRoute.value.query.q
  if (typeof q === 'string' && q) {
    searchQuery.value = q
    filter.q = q
  }
  void groupOptions.searchNow('')
  await start()
  loadedOnce.value = true
  resolvePageInboundLabels()
})

const onVisibilityOnly = () => {
  // Runtime polling visibility is owned by the page composable; expiry colours
  // only need their clock to settle when visible.
  if (document.visibilityState === 'visible') now.value = Date.now()
}

onUnmounted(() => {
  document.removeEventListener('visibilitychange', onVisibilityOnly)
  window.removeEventListener('resize', onResize)
  if (nowTimer !== null) {
    clearInterval(nowTimer)
    nowTimer = null
  }
  if (searchTimer !== null) {
    clearTimeout(searchTimer)
    searchTimer = null
  }
  if (inboundTimer !== null) {
    clearTimeout(inboundTimer)
    inboundTimer = null
  }
  groupOptions.cancel()
  inboundOptions.cancel()
  stop()
})

const applyStateText = (apply?: ClientApply | null): string => applyStateLabel(apply ?? undefined)
</script>

<style scoped>
.runtime-unavailable {
  color: rgba(0, 0, 0, 0.45);
  font-size: 11px;
  white-space: nowrap;
}
.client-search-col {
  flex: 1 1 200px;
  min-width: 180px;
  max-width: 300px;
}
.client-search {
  width: 100%;
}
.client-table-footer {
  display: flex;
  justify-content: space-between;
  gap: 12px;
  color: rgba(0, 0, 0, 0.65);
  font-size: 12px;
}
.client-selected-count {
  color: #1677ff;
}
.inbound-tags {
  display: inline-block;
  max-width: 104px;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
  vertical-align: middle;
}
.inbound-empty {
  color: rgba(0, 0, 0, 0.45);
}
.group-text {
  display: block;
  width: 84px;
  max-width: 84px;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.name-cell {
  display: flex;
  align-items: center;
  gap: 2px;
  width: 184px;
  max-width: 184px;
  min-width: 0;
  overflow: hidden;
}
.name-text {
  flex: 1 1 0;
  min-width: 0;
  overflow: hidden;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.name-cell .ant-btn {
  flex: 0 0 auto;
}
.speed-cell {
  display: flex;
  flex-direction: column;
  gap: 2px;
  min-width: 0;
}
.dynamic-limit {
  overflow: hidden;
  color: #d46b08;
  font-size: 11px;
  line-height: 16px;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.address-cell {
  display: flex;
  align-items: center;
  gap: 2px;
  flex-wrap: nowrap;
}
.address-text {
  min-width: 0;
  font-family: ui-monospace, SFMono-Regular, Menlo, Consolas, monospace;
  font-size: 12px;
  font-variant-numeric: tabular-nums;
  overflow-wrap: anywhere;
  user-select: all;
}
.address-muted {
  color: rgba(0, 0, 0, 0.45);
}
.date-cell {
  display: flex;
  flex-direction: column;
  align-items: flex-start;
  gap: 2px;
}
.date-cell :deep(.ant-tag) {
  margin-inline-end: 0;
  font-size: 11px;
  line-height: 18px;
  font-variant-numeric: tabular-nums;
  white-space: nowrap;
}
/* The expiry tag carries the remaining time, so it may wrap on a narrow
   column instead of overflowing it. */
.date-cell :deep(.expiry-tag) {
  height: auto;
  white-space: nowrap;
  line-height: 18px;
}
.expiry-tag {
  white-space: nowrap;
}
/* Narrow screens may wrap the remaining time instead of clipping it. */
@media (max-width: 767px) {
  .expiry-tag,
  .date-cell :deep(.expiry-tag),
  .expiry-remaining {
    white-space: normal;
  }
}
.expiry-remaining {
  white-space: nowrap;
}
.expiry-remaining.is-bold {
  font-weight: 600;
}
.client-card-expiry {
  display: inline-flex;
  flex-wrap: wrap;
  align-items: center;
  gap: 4px;
}
.client-quick-filters-col {
  flex: none;
  min-width: 0;
  max-width: 100%;
}

.client-quick-filters-col :deep(.ant-space) {
  row-gap: 4px;
}
.client-cards {
  display: flex;
  flex-direction: column;
  gap: 10px;
}
.client-card-head {
  display: flex;
  align-items: center;
  gap: 8px;
  margin-bottom: 8px;
}
.client-card-name {
  flex: 1;
  min-width: 0;
  overflow: hidden;
  font-weight: 600;
  text-overflow: ellipsis;
  white-space: nowrap;
}
.client-card-meta {
  display: flex;
  flex-wrap: wrap;
  gap: 4px 16px;
  margin-bottom: 10px;
  color: rgba(0, 0, 0, 0.55);
  font-size: 12px;
}
.client-cards-pagination {
  margin-top: 12px;
  text-align: center;
}
</style>
