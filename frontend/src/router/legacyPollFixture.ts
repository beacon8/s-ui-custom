import type { Router } from 'vue-router'

export const legacyPollPath = '/__legacy-poll-test'

// Keep the full-poll control independent of production routes migrating to
// bounded reads. It still goes through the real router and authentication guard.
export function registerLegacyPollRoute(router: Router): () => void {
  return router.addRoute({
    path: legacyPollPath,
    component: { render: () => null },
    meta: { requiresAuth: true },
  })
}
