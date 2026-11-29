import { ApiError } from '@/lib/api'
import type { RateTier } from '@/lib/types'

export const MAX_TIERS = 3
const MAX_WINDOW_SECONDS = 366 * 86400
const UNIT_SECONDS: Record<string, number> = { s: 1, m: 60, h: 3600, d: 86400 }

/** 档位的编辑草稿：保持字符串，才能容纳输到一半的内容。两格都空表示这一档未设。 */
export interface TierDraft {
  window: string
  limit: string
}

export const emptyDrafts = (): TierDraft[] => Array.from({ length: MAX_TIERS }, () => ({ window: '', limit: '' }))

export function toDrafts(tiers: RateTier[]): TierDraft[] {
  const d = emptyDrafts()
  tiers.slice(0, MAX_TIERS).forEach((t, i) => {
    d[i] = { window: t.window, limit: String(t.limit) }
  })
  return d
}

/** 窗口换算成秒；格式不合法返回 null。 */
export function windowSeconds(w: string): number | null {
  const m = /^([1-9]\d*)([smhd])$/.exec(w.trim())
  if (!m) return null
  return Number(m[1]) * UNIT_SECONDS[m[2]!]!
}

const isBlank = (t: TierDraft) => t.window.trim() === '' && t.limit.trim() === ''

/** 校验草稿并转成提交用的档位；全空返回 []（= 恢复默认）。错误返回中文原因。 */
export function parseDrafts(drafts: TierDraft[]): { tiers: RateTier[]; error: string } {
  const filled = drafts.map((t) => !isBlank(t))
  const n = filled.lastIndexOf(true) + 1
  if (n === 0) return { tiers: [], error: '' }
  const tiers: RateTier[] = []
  let prevSec = 0
  let prevLimit = 0
  for (let i = 0; i < n; i++) {
    const t = drafts[i]!
    const no = i + 1
    // 后面还有档位时，中间不能空着：否则"档位"的递增语义对不上。
    if (!filled[i]) return { tiers: [], error: i === 0 ? '档 1 不能为空（全部留空表示恢复默认）' : `不能跳档：档 ${no} 为空` }
    const sec = windowSeconds(t.window)
    if (sec === null) return { tiers: [], error: `档 ${no} 窗口格式应为正整数加 s/m/h/d，如 15m` }
    if (sec > MAX_WINDOW_SECONDS) return { tiers: [], error: `档 ${no} 窗口不能超过 366 天` }
    if (!/^[1-9]\d*$/.test(t.limit.trim())) return { tiers: [], error: `档 ${no} 次数必须是正整数` }
    const limit = Number(t.limit.trim())
    if (sec <= prevSec) return { tiers: [], error: `档 ${no} 窗口必须大于档 ${no - 1}` }
    if (limit <= prevLimit) return { tiers: [], error: `档 ${no} 次数必须大于档 ${no - 1}` }
    prevSec = sec
    prevLimit = limit
    tiers.push({ window: t.window.trim(), limit })
  }
  return { tiers, error: '' }
}

export function sameTiers(a: RateTier[], b: RateTier[]): boolean {
  return a.length === b.length && a.every((t, i) => t.window === b[i]!.window && t.limit === b[i]!.limit)
}

/** 版本冲突：后端 409，或新格式下并进 400 的错误码。 */
export function isVersionConflict(e: unknown): boolean {
  return e instanceof ApiError && (e.status === 409 || e.code === 'CONFIG_VERSION_CONFLICT')
}

export const CONFLICT_MESSAGE = '配置已被修改，请刷新后重试'

export function sameDrafts(a: TierDraft[], b: TierDraft[]): boolean {
  return a.length === b.length && a.every((t, i) => t.window === b[i]!.window && t.limit === b[i]!.limit)
}
