// Composables
import { createRouter, createWebHistory } from 'vue-router'
import Login from '@/views/Login.vue'
import Data from '@/store/modules/data'
import { isAuthenticated } from '@/plugins/auth'

const routes = [
  {
    path: '/login',
    name: 'pages.login',
    component: Login,
  },
  {
    path: '/',
    component: () => import('@/layouts/default/Default.vue'),
    meta: { requiresAuth: true },
    children: [
      {
        path: '/',
        name: 'pages.home',
        component: () => import('@/views/Home.vue'),
      },
      {
        path: '/nodes',
        name: 'pages.nodes',
        component: () => import('@/views/Nodes.vue'),
        meta: { boundedBootstrap: true },
      },
      {
        path: '/backups',
        name: 'pages.backups',
        component: () => import('@/views/Backups.vue'),
        meta: { boundedBootstrap: true },
      },
      {
        path: '/inbounds',
        name: 'pages.inbounds',
        component: () => import('@/views/Inbounds.vue'),
        meta: { boundedBootstrap: true },
      },
      {
        path: '/clients',
        name: 'pages.clients',
        component: () => import('@/views/Clients.vue'),
      },  
      {
        path: '/outbounds',
        name: 'pages.outbounds',
        component: () => import('@/views/Outbounds.vue'),
      },
      {
        path: '/services',
        name: 'pages.services',
        component: () => import('@/views/Services.vue'),
        meta: { boundedBootstrap: true },
      },
      {
        path: '/endpoints',
        name: 'pages.endpoints',
        component: () => import('@/views/Endpoints.vue'),
        meta: { boundedBootstrap: true },
      },
      {
        path: '/rules',
        name: 'pages.rules',
        component: () => import('@/views/Rules.vue'),
        meta: { boundedBootstrap: true },
      },
      {
        path: '/tls',
        name: 'pages.tls',
        component: () => import('@/views/Tls.vue'),
        meta: { titleAlign: 'start' },
      },
      {
        path: '/basics',
        name: 'pages.basics',
        component: () => import('@/views/Basics.vue'),
      },
      {
        path: '/dns',
        name: 'pages.dns',
        meta: { boundedBootstrap: true },
        component: () => import('@/views/Dns.vue'),
      },
      {
        path: '/admins',
        name: 'pages.admins',
        component: () => import('@/views/Admins.vue'),
      },
      {
        path: '/settings',
        name: 'pages.settings',
        component: () => import('@/views/Settings.vue'),
      },
    ],
  },
]

const router = createRouter({
  history: createWebHistory((window as Window & { BASE_URL?: string }).BASE_URL),
  routes,
})

let intervalId: ReturnType<typeof setInterval> | undefined
let pollMode: 'none' | 'home' | 'bootstrap' | 'outbounds' | 'full' = 'none'
let pollPausedForHidden = false

const isDocumentHidden = (): boolean =>
  typeof document !== 'undefined'
  && (document.visibilityState === 'hidden' || document.hidden === true)

// Migrated routes use bounded polls: home adds the bounded onlineSummary poll
// to clients/bootstrap; clients, admins and settings share that bootstrap poll
// (revision, maintenance and small globals only). Outbounds refreshes those
// flags on entry and owns its separate page and page-id online polls. Explicitly
// registered legacy routes keep the full poll for compatibility.
const pollOnce = () => {
  if (pollMode === 'home') {
    void Data().loadClientsBootstrap()
    void Data().loadOnlineSummary(true)
  } else if (pollMode === 'bootstrap' || pollMode === 'outbounds') {
    void Data().loadClientsBootstrap()
  } else if (pollMode === 'full') {
    void Data().loadData()
  }
}

const startPollingInterval = () => {
  if (intervalId) return
  intervalId = setInterval(pollOnce, 10000)
}

const stopPollingInterval = () => {
  if (intervalId) {
    clearInterval(intervalId)
    intervalId = undefined
  }
}

const stopDataInterval = () => {
  stopPollingInterval()
  if (pollMode !== 'none') Data().invalidatePendingLoads()
  pollMode = 'none'
  pollPausedForHidden = false
}

const startDataInterval = (mode: 'home' | 'bootstrap' | 'outbounds' | 'full') => {
  if (pollMode === mode && intervalId) return
  const previous = pollMode
  stopDataInterval()
  // Leaving a partial route must leave unmigrated pages with a complete
  // global store; they must never see a stale partial snapshot.
  if (mode === 'full' && previous !== 'none') Data().lastLoad = 0
  pollMode = mode
  if (isDocumentHidden()) {
    pollPausedForHidden = true
    return
  }
  pollOnce()
  startPollingInterval()
}

const onRouterVisibilityChange = () => {
  if (pollMode === 'none') return
  if (isDocumentHidden()) {
    if (pollPausedForHidden) return
    pollPausedForHidden = true
    stopPollingInterval()
    Data().invalidatePendingLoads()
    return
  }
  if (!pollPausedForHidden) return
  pollPausedForHidden = false
  pollOnce()
  startPollingInterval()
}

if (typeof document !== 'undefined') {
  document.addEventListener('visibilitychange', onRouterVisibilityChange)
}

// Navigation guard to check authentication state
router.beforeEach((to) => {
  // The session cookie is HttpOnly, so this is a flag the panel keeps itself.
  const authenticated = isAuthenticated()

  if (to.matched.length === 0) {
    stopDataInterval()
    return authenticated ? undefined : '/login'
  }

  // If the route requires authentication and the user is not authenticated, redirect to /login
  if (to.meta.requiresAuth && !authenticated) {
    stopDataInterval()
    return '/login'
  }
  if (to.path === '/login' && authenticated) {
    // If already authenticated and visiting /login, redirect to '/'
    return '/'
  }

  // Load default data
  const path = to.path.length > 1 ? to.path.replace(/\/+$/, '') : to.path
  if (path === '/login') {
    stopDataInterval()
  } else if (path === '/') {
    // Login redirect and direct `/` reuse the bounded clients/bootstrap poll
    // and the bounded onlineSummary poll; never the full api/load poll.
    startDataInterval('home')
  } else if (to.meta.boundedBootstrap === true || path === '/clients' || path === '/admins' || path === '/settings' || path === '/tls' || path === '/basics') {
    // These pages own their data APIs (users/tokens/changes, settings,
    // subscriptions and backups). They only need the shared bounded bootstrap.
    startDataInterval('bootstrap')
  } else if (path === '/outbounds') {
    startDataInterval('outbounds')
  } else {
    startDataInterval('full')
  }
})

export default router
