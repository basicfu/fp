import { Fragment, useEffect, useState } from 'react'
import { toast } from 'sonner'
import { Badge } from '@/components/ui/badge'
import { Button } from '@/components/ui/button'
import { Input } from '@/components/ui/input'
import { Card, CardContent } from '@/components/ui/card'
import { Table, TableBody, TableCell, TableHead, TableHeader, TableRow } from '@/components/ui/table'
import { api } from '@/lib/api'
import { errorMessage, useResource } from '@/lib/useResource'
import {
  CONFLICT_MESSAGE,
  MAX_TIERS,
  emptyDrafts,
  isVersionConflict,
  parseDrafts,
  sameDrafts,
  sameTiers,
  toDrafts,
  type TierDraft,
} from '@/lib/rateLimit'
import type { RateLimitsResponse, RateRule } from '@/lib/types'

const EXECUTOR_LABEL: Record<RateRule['executor'], string> = { fp: 'fp', kkdesk: 'kkdesk', host: '被控端本地' }

/** 限频规则是配置中心 rate_limits 分区的结构化视图，只有档位可改，其余列由后端注册表决定。 */
export default function RateLimitsPanel({ appId }: { appId: string }) {
  const res = useResource(() => api.get<RateLimitsResponse>(`/applications/${appId}/rate-limits`), [appId])
  const [drafts, setDrafts] = useState<Record<string, TierDraft[]>>({})
  const [errors, setErrors] = useState<Record<string, string>>({})
  const [saving, setSaving] = useState(false)

  // 每次拉到新数据都重置草稿：保存成功后的刷新和手动刷新都要丢掉旧编辑。
  useEffect(() => {
    if (!res.data) return
    const d: Record<string, TierDraft[]> = {}
    for (const r of res.data.rules) d[r.key] = toDrafts(r.tiers)
    setDrafts(d)
    setErrors({})
  }, [res.data])

  if (res.loading && !res.data) return <p className="text-sm text-muted-foreground">加载中…</p>
  if (res.error) return <p className="text-sm text-destructive">{res.error}</p>
  if (!res.data) return null

  const rules = res.data.rules
  const draftOf = (r: RateRule) => drafts[r.key] ?? toDrafts(r.tiers)

  // 还在用默认的规则，首次编辑时把默认档位铺进草稿：否则只改档 2 会因档 1 为空被拒。
  function edit(r: RateRule, i: number, field: keyof TierDraft, value: string) {
    setDrafts((prev) => {
      let cur = prev[r.key] ?? emptyDrafts()
      if (r.tiers.length === 0 && cur.every((t) => t.window === '' && t.limit === '')) cur = toDrafts(r.defaults)
      const next = cur.map((t, j) => (j === i ? { ...t, [field]: value } : t))
      return { ...prev, [r.key]: next }
    })
    setErrors((prev) => ({ ...prev, [r.key]: '' }))
  }

  function reset(r: RateRule) {
    setDrafts((prev) => ({ ...prev, [r.key]: emptyDrafts() }))
    setErrors((prev) => ({ ...prev, [r.key]: '' }))
  }

  /** 与服务端当前值比较，只提交真正改过的规则。 */
  function changedOf(): { payload: Record<string, { window: string; limit: number }[]>; errs: Record<string, string> } {
    const payload: Record<string, { window: string; limit: number }[]> = {}
    const errs: Record<string, string> = {}
    for (const r of rules) {
      // 没动过的不校验：手工写进配置的老值（如 4 档、次数为 0）不该挡住别的规则保存。
      if (sameDrafts(draftOf(r), toDrafts(r.tiers))) continue
      const { tiers, error } = parseDrafts(draftOf(r))
      if (error) {
        errs[r.key] = error
        continue
      }
      if (!sameTiers(tiers, r.tiers)) payload[r.key] = tiers
    }
    return { payload, errs }
  }

  const pending = changedOf()
  const dirty = Object.keys(pending.payload).length > 0 || Object.keys(pending.errs).length > 0

  async function save() {
    const { payload, errs } = changedOf()
    setErrors(errs)
    const firstErr = Object.entries(errs)[0]
    if (firstErr) {
      const r = rules.find((x) => x.key === firstErr[0])
      toast.error(`${r?.label ?? firstErr[0]}：${firstErr[1]}`)
      return
    }
    if (Object.keys(payload).length === 0) return
    setSaving(true)
    try {
      await api.put<{ seq: number }>(`/applications/${appId}/rate-limits`, { seq: res.data!.seq, rules: payload })
      toast.success('已保存')
      res.reload()
    } catch (e) {
      toast.error(isVersionConflict(e) ? CONFLICT_MESSAGE : errorMessage(e))
    } finally {
      setSaving(false)
    }
  }

  const groups: { name: string; rules: RateRule[] }[] = []
  for (const r of rules) {
    const g = groups.find((x) => x.name === r.group)
    if (g) g.rules.push(r)
    else groups.push({ name: r.group, rules: [r] })
  }

  return (
    <Card>
      <CardContent className="space-y-4 pt-6">
        <div className="overflow-x-auto">
          <Table>
            <TableHeader>
              <TableRow>
                <TableHead>规则</TableHead>
                <TableHead>维度</TableHead>
                <TableHead>计法</TableHead>
                <TableHead>执行端</TableHead>
                <TableHead>观察</TableHead>
                {Array.from({ length: MAX_TIERS }, (_, i) => (
                  <TableHead key={i}>档 {i + 1}</TableHead>
                ))}
                <TableHead>提示文案</TableHead>
                <TableHead />
              </TableRow>
            </TableHeader>
            <TableBody>
              {groups.map((g) => (
                <Fragment key={g.name}>
                  <TableRow className="bg-muted/40 hover:bg-muted/40">
                    <TableCell colSpan={10} className="font-medium">
                      {g.name}
                    </TableCell>
                  </TableRow>
                  {g.rules.map((r) => {
                    const d = draftOf(r)
                    const usingDefault = r.tiers.length === 0 && d.every((t) => t.window === '' && t.limit === '')
                    return (
                      <Fragment key={r.key}>
                        <TableRow>
                          <TableCell>{r.label}</TableCell>
                          <TableCell>{r.dimLabel}</TableCell>
                          <TableCell>
                            {r.kind === 'fail' ? '失败' : '请求'}
                            {r.kind === 'fail' && r.resetOnSuccess && (
                              <span className="ml-1 text-xs text-muted-foreground">成功后清零</span>
                            )}
                          </TableCell>
                          <TableCell>{EXECUTOR_LABEL[r.executor]}</TableCell>
                          <TableCell>{r.observe && <Badge variant="outline">观察</Badge>}</TableCell>
                          {Array.from({ length: MAX_TIERS }, (_, i) => (
                            <TableCell key={i}>
                              <div className="flex items-center gap-1">
                                <Input
                                  aria-label={`${r.label} 档${i + 1}窗口`}
                                  className="h-8 w-20"
                                  value={d[i]!.window}
                                  placeholder={usingDefault ? r.defaults[i]?.window : undefined}
                                  onChange={(e) => edit(r, i, 'window', e.target.value)}
                                />
                                <Input
                                  aria-label={`${r.label} 档${i + 1}次数`}
                                  className="h-8 w-16"
                                  inputMode="numeric"
                                  value={d[i]!.limit}
                                  placeholder={usingDefault ? String(r.defaults[i]?.limit ?? '') : undefined}
                                  onChange={(e) => edit(r, i, 'limit', e.target.value)}
                                />
                              </div>
                            </TableCell>
                          ))}
                          <TableCell className="max-w-64 whitespace-normal text-muted-foreground">{r.msg}</TableCell>
                          <TableCell className="whitespace-nowrap">
                            {usingDefault && <Badge variant="secondary">默认</Badge>}
                            {!usingDefault && (
                              <Button variant="ghost" size="sm" onClick={() => reset(r)} aria-label={`恢复默认 ${r.label}`}>
                                恢复默认
                              </Button>
                            )}
                          </TableCell>
                        </TableRow>
                        {errors[r.key] && (
                          <TableRow>
                            <TableCell colSpan={10} className="py-1 text-sm text-destructive">
                              {errors[r.key]}
                            </TableCell>
                          </TableRow>
                        )}
                      </Fragment>
                    )
                  })}
                </Fragment>
              ))}
            </TableBody>
          </Table>
        </div>
        <div className="flex items-center gap-2">
          <Button onClick={() => void save()} disabled={saving || !dirty}>
            保存
          </Button>
          <Button variant="outline" onClick={() => res.reload()} disabled={saving}>
            刷新
          </Button>
        </div>
      </CardContent>
    </Card>
  )
}
