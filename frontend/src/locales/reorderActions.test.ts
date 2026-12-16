import { expect, it } from 'vitest'
import { i18n } from './index'

it.each([
  ['en', 'Move up', 'Move down'],
  ['zhHans', '上移', '下移'],
  ['zhHant', '上移', '下移'],
] as const)('resolves the rule and DNS reorder labels in %s', (locale, up, down) => {
  expect(i18n.global.te('actions.moveUp', locale)).toBe(true)
  expect(i18n.global.te('actions.moveDown', locale)).toBe(true)
  expect(i18n.global.t('actions.moveUp', {}, { locale })).toBe(up)
  expect(i18n.global.t('actions.moveDown', {}, { locale })).toBe(down)
})
