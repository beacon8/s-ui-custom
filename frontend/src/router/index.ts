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
        path: '/inbounds',
        name: 'pages.inbounds',
        component: () => import('@/views/Inbounds.vue'),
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
      },
      {
        path: '/endpoints',
        name: 'pages.endpoints',
        component: () => import('@/views/Endpoints.vue'),
      },
      {
        path: '/rules',
        name: 'pages.rules',
        component: () => import('@/views/Rules.vue'),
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
let pollMode: 'none' | 'clients' | 'full' = 'none'

// The clients route has its own lightweight bootstrap poll. Other (not yet
// migrated) routes keep the full api/load poll for compatibility; switching
// routes replaces the one interval rather than stacking a second timer.
const pollOnce = () => {
  if (pollMode === 'clients') {
    void Data().loadClientsBootstrap()
  } else if (pollMode === 'full') {
    void Data().loadData()
  }
}

const stopDataInterval = () => {
  if (intervalId) {
    clearInterval(intervalId)
    intervalId = undefined
  }
  pollMode = 'none'
}

const startDataInterval = (mode: 'clients' | 'full') => {
  if (intervalId && pollMode === mode) return
  const previous = pollMode
  stopDataInterval()
  // Leaving the clients route must leave unmigrated pages with a complete
  // global store; they must never see a stale partial snapshot.
  if (mode === 'full' && previous === 'clients') Data().lastLoad = 0
  pollMode = mode
  pollOnce()
  intervalId = setInterval(pollOnce, 10000)
}

// Navigation guard to check authentication state
router.beforeEach((to) => {
  // The session cookie is HttpOnly, so this is a flag the panel keeps itself.
  const authenticated = isAuthenticated()

  // If the route requires authentication and the user is not authenticated, redirect to /login
  if (to.meta.requiresAuth && !authenticated) {
    return '/login'
  }
  if (to.path === '/login' && authenticated) {
    // If already authenticated and visiting /login, redirect to '/'
    return '/'
  }

  // Load default data
  if (to.path === '/login') {
    stopDataInterval()
  } else if (to.path === '/clients') {
    startDataInterval('clients')
  } else {
    startDataInterval('full')
  }
})

export default router
