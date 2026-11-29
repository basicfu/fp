import { test, expect, vi, afterEach } from 'vitest'
import { render, screen, waitFor, fireEvent } from '@testing-library/react'
import { toast } from 'sonner'
import RateLimitsPanel from './RateLimitsPanel'
import type { RateRule } from '@/lib/types'

afterEach(() => {
  vi.unstubAllGlobals()
  vi.restoreAllMocks()
})

const rule = (over: Partial<RateRule>): RateRule => ({
  key: 'login_fail_ip',
  group: '登录',
  label: '登录失败',
  dim: 'ip',
  dimLabel: '按 IP',
  kind: 'fail',
  resetOnSuccess: true,
  executor: 'fp',
  engine: 'redis',
  observe: false,
  msg: '尝试过于频繁',
  defaults: [
    { window: '15m', limit: 5 },
    { window: '1h', limit: 10 },
  ],
  tiers: [],
  ...over,
})

const rules: RateRule[] = [
  rule({}),
  rule({
    key: 'send_code',
    group: '发码',
    label: '发码',
    kind: 'request',
    resetOnSuccess: false,
    observe: true,
    executor: 'kkdesk',
    tiers: [{ window: '1m', limit: 3 }],
    defaults: [{ window: '1m', limit: 1 }],
  }),
  rule({ key: 'host_conn', group: '发码', label: '被控连接', executor: 'host', kind: 'request', resetOnSuccess: false }),
]

function stub(putStatus = 200) {
  const calls: Array<{ method: string; body: unknown }> = []
  const fn = vi.fn(async (_url: string, init?: RequestInit) => {
    const method = init?.method ?? 'GET'
    calls.push({ method, body: init?.body ? JSON.parse(init.body as string) : undefined })
    if (method === 'PUT') {
      return putStatus === 200
        ? new Response(JSON.stringify({ seq: 8 }), { status: 200 })
        : new Response(JSON.stringify({ code: 'CONFIG_VERSION_CONFLICT', msg: 'x' }), { status: putStatus })
    }
    return new Response(JSON.stringify({ seq: 7, rules }), { status: 200 })
  })
  vi.stubGlobal('fetch', fn)
  return calls
}

const input = (name: string) => screen.getByLabelText(name) as HTMLInputElement

test('按 group 归组，展示计法/执行端/观察/默认标记', async () => {
  stub()
  render(<RateLimitsPanel appId="app-1" />)
  await screen.findByText('登录失败')
  expect(screen.getByText('登录')).toBeTruthy()
  expect(screen.getByText('发码', { selector: 'td.font-medium' })).toBeTruthy()
  expect(screen.getByText('成功后清零')).toBeTruthy()
  expect(screen.getByText('被控端本地')).toBeTruthy()
  expect(screen.getAllByText('观察').length).toBeGreaterThan(1)
  // 未配置的规则：输入框为空，默认值作占位，并标"默认"
  expect(input('登录失败 档1窗口').value).toBe('')
  expect(input('登录失败 档1窗口').placeholder).toBe('15m')
  expect(screen.getAllByText('默认').length).toBe(2)
  expect(input('发码 档1窗口').value).toBe('1m')
})

test('只提交改过的规则并带 seq，成功后刷新', async () => {
  const calls = stub()
  render(<RateLimitsPanel appId="app-1" />)
  await screen.findByText('登录失败')
  fireEvent.change(input('发码 档1次数'), { target: { value: '9' } })
  fireEvent.click(screen.getByRole('button', { name: '保存' }))

  await waitFor(() => expect(calls.some((c) => c.method === 'PUT')).toBe(true))
  expect(calls.find((c) => c.method === 'PUT')!.body).toEqual({
    seq: 7,
    rules: { send_code: [{ window: '1m', limit: 9 }] },
  })
  await waitFor(() => expect(calls.filter((c) => c.method === 'GET').length).toBe(2))
})

test('编辑默认规则的档 2 时默认档位被带入，不会因档 1 为空被拒', async () => {
  const calls = stub()
  render(<RateLimitsPanel appId="app-1" />)
  await screen.findByText('登录失败')
  fireEvent.change(input('登录失败 档2次数'), { target: { value: '12' } })
  expect(input('登录失败 档1窗口').value).toBe('15m')
  fireEvent.click(screen.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(calls.some((c) => c.method === 'PUT')).toBe(true))
  expect((calls.find((c) => c.method === 'PUT')!.body as { rules: unknown }).rules).toEqual({
    login_fail_ip: [
      { window: '15m', limit: 5 },
      { window: '1h', limit: 12 },
    ],
  })
})

test('"恢复默认"提交空数组', async () => {
  const calls = stub()
  render(<RateLimitsPanel appId="app-1" />)
  await screen.findByText('登录失败')
  fireEvent.click(screen.getByRole('button', { name: '恢复默认 发码' }))
  fireEvent.click(screen.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(calls.some((c) => c.method === 'PUT')).toBe(true))
  expect((calls.find((c) => c.method === 'PUT')!.body as { rules: unknown }).rules).toEqual({ send_code: [] })
})

test('校验失败不发请求，行内显示原因', async () => {
  const calls = stub()
  const errorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'id')
  render(<RateLimitsPanel appId="app-1" />)
  await screen.findByText('登录失败')
  fireEvent.change(input('发码 档2窗口'), { target: { value: '30s' } })
  fireEvent.change(input('发码 档2次数'), { target: { value: '9' } })
  fireEvent.click(screen.getByRole('button', { name: '保存' }))
  await screen.findByText('档 2 窗口必须大于档 1')
  expect(errorSpy).toHaveBeenCalled()
  expect(calls.some((c) => c.method === 'PUT')).toBe(false)
})

test('409 冲突提示刷新后重试', async () => {
  stub(409)
  const errorSpy = vi.spyOn(toast, 'error').mockImplementation(() => 'id')
  render(<RateLimitsPanel appId="app-1" />)
  await screen.findByText('登录失败')
  fireEvent.change(input('发码 档1次数'), { target: { value: '9' } })
  fireEvent.click(screen.getByRole('button', { name: '保存' }))
  await waitFor(() => expect(errorSpy).toHaveBeenCalledWith('配置已被修改，请刷新后重试'))
})
