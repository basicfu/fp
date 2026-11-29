import { expect, test } from 'vitest'
import { emptyDrafts, parseDrafts, windowSeconds, type TierDraft } from './rateLimit'

const d = (...t: [string, string][]): TierDraft[] => {
  const r = emptyDrafts()
  t.forEach(([window, limit], i) => (r[i] = { window, limit }))
  return r
}

test('窗口格式与范围', () => {
  expect(windowSeconds('15m')).toBe(900)
  expect(windowSeconds('1s')).toBe(1)
  expect(windowSeconds('366d')).toBe(366 * 86400)
  for (const bad of ['0s', '1.5h', '-1m', 'm', '10', '10x', '']) expect(windowSeconds(bad)).toBeNull()
  expect(parseDrafts(d(['367d', '1'])).error).toContain('366')
})

test('全空 = 恢复默认', () => {
  expect(parseDrafts(emptyDrafts())).toEqual({ tiers: [], error: '' })
})

test('合法三档转成提交结构，次数为数字', () => {
  const r = parseDrafts(d(['1m', '5'], ['1h', '20'], ['1d', '50']))
  expect(r.error).toBe('')
  expect(r.tiers).toEqual([
    { window: '1m', limit: 5 },
    { window: '1h', limit: 20 },
    { window: '1d', limit: 50 },
  ])
})

test.each([
  ['档 1 为空但后面有值', d(['', ''], ['1h', '20']), '档 1'],
  ['跳档', d(['1m', '5'], ['', ''], ['1d', '50']), '跳档'],
  ['窗口相等', d(['1h', '5'], ['60m', '20']), '窗口必须大于'],
  ['窗口递减', d(['1h', '5'], ['1m', '20']), '窗口必须大于'],
  ['次数相等', d(['1m', '5'], ['1h', '5']), '次数必须大于'],
  ['次数非正整数', d(['1m', '0']), '正整数'],
  ['次数小数', d(['1m', '1.5']), '正整数'],
  ['只填一半', d(['1m', '']), '正整数'],
])('拒绝：%s', (_n, drafts, msg) => {
  expect(parseDrafts(drafts).error).toContain(msg)
})
