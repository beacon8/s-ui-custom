<template>
  <a-layout style="min-height: 100vh;">
    <drawer
      :is-mobile="isMobile"
      :display-drawer="displayDrawer"
      @toggle-drawer="toggleDrawer"
    />
    <a-layout>
      <default-bar
        :is-mobile="isMobile"
        @toggle-drawer="toggleDrawer"
      />
      <a-alert
        v-if="nodesStore.isRemote"
        banner
        :type="nodesStore.proxyError ? 'error' : 'info'"
        show-icon
      >
        <template #message>
          <div class="remote-node-banner">
            <span>
              <template v-if="route.path === '/backups'">
                {{ $t('backups.primaryOnlyBanner') }}
              </template>
              <template v-else>
                {{ $t('nodes.managingRemote', { name: nodesStore.activeNode?.name || `#${nodesStore.activeNodeId}` }) }}
                <template v-if="nodesStore.activeNodeEgress">
                  ({{ nodesStore.activeNodeEgress }})
                </template>
                <template v-if="nodesStore.proxyError">
                  — {{ nodesStore.proxyError.message }}
                </template>
              </template>
            </span>
            <a-button
              size="small"
              type="primary"
              ghost
              @click="returnToLocal"
            >
              {{ $t('nodes.returnLocal') }}
            </a-button>
          </div>
        </template>
      </a-alert>
      <core-banner />
      <default-view />
    </a-layout>
    <update-modal v-model="updateVisible" />
  </a-layout>
</template>

<script lang="ts" setup>
import { onMounted, onUnmounted, ref } from 'vue'
import { useRoute } from 'vue-router'
import DefaultBar from './AppBar.vue'
import Drawer from './Drawer.vue'
import DefaultView from './View.vue'
import Data from '@/store/modules/data'
import useNodesStore from '@/store/modules/nodes'
import UpdateModal from '@/layouts/modals/Update.vue'
import CoreBanner from '@/components/CoreBanner.vue'
import { storeToRefs } from 'pinia'

const route = useRoute()
const nodesStore = useNodesStore()
const returnToLocal = () => {
  nodesStore.selectNode('local')
  void Data().loadClientsBootstrap()
  void Data().loadOnlineSummary()
}

const isMobile = ref(typeof window !== 'undefined' ? window.innerWidth < 960 : false)
const displayDrawer = ref(!isMobile.value)

const handleResize = () => {
  const mobile = window.innerWidth < 960
  if (mobile !== isMobile.value) {
    isMobile.value = mobile
    displayDrawer.value = !mobile
  }
}

const toggleDrawer = () => {
  displayDrawer.value = !displayDrawer.value
}

const { updateVisible } = storeToRefs(Data())

onMounted(() => {
  window.addEventListener('resize', handleResize)
  Data().checkUpdate()
})

onUnmounted(() => {
  window.removeEventListener('resize', handleResize)
})
</script>

<style scoped>
.remote-node-banner {
  display: flex;
  align-items: center;
  justify-content: space-between;
  gap: 12px;
  flex-wrap: wrap;
}
</style>
