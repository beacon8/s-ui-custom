import { beforeEach, describe, expect, it } from 'vitest'
import { createPinia, setActivePinia } from 'pinia'
import { isReservedHubApiPath } from '@/types/nodes'
import { parsePlanTargetKeys } from '@/types/fleetBackups'
import useFleetBackupsStore from '@/store/modules/fleetBackups'

describe('fleet backup store and route protection', () => {
  beforeEach(() => {
    setActivePinia(createPinia())
  })

  it('keeps all fleetBackups endpoints local on the primary hub', () => {
    expect(isReservedHubApiPath('api/fleetBackups')).toBe(true)
    expect(isReservedHubApiPath('api/fleetBackups/targets')).toBe(true)
    expect(isReservedHubApiPath('api/fleetBackups/archives/1/restorePreview')).toBe(true)
    expect(isReservedHubApiPath('api/fleetBackups/archives/1/restoreConfirm')).toBe(true)
    expect(isReservedHubApiPath('api/fleetBackups/plans')).toBe(true)
    expect(isReservedHubApiPath('api/fleetBackups/logs')).toBe(true)
  })

  it('parses plan target keys safely', () => {
    expect(parsePlanTargetKeys('["local","node:1"]')).toEqual(['local', 'node:1'])
    expect(parsePlanTargetKeys('bad-json')).toEqual([])
    expect(parsePlanTargetKeys('{"a":1}')).toEqual([])
  })

  it('hands off preselected targets from Nodes view to Backups plan modal once', () => {
    const store = useFleetBackupsStore()
    store.setPreselectedPlanTargets(['local', 'node:3'])
    expect(store.openPlanModalOnEnter).toBe(true)
    expect(store.consumePreselectedPlanTargets()).toEqual(['local', 'node:3'])
    expect(store.openPlanModalOnEnter).toBe(false)
    expect(store.preselectedTargets).toEqual([])
  })

  it('recognizes dynamic allTargets wildcard plans', () => {
    expect(parsePlanTargetKeys('["*"]')).toEqual(['*'])
  })
})
