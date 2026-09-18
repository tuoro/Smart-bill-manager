import { expect, test, type Page } from '@playwright/test'
import type { ChatConnector, Session } from '../src/data/client'

const session: Session = {
  user: {
    id: '00000000-0000-4000-8000-000000000101',
    email: 'owner@example.test',
    display_name: '合成管理员',
  },
  tenant: {
    id: '00000000-0000-4000-8000-000000000102',
    name: '合成团队',
    default_currency: 'CNY',
    timezone: 'Asia/Shanghai',
  },
  role: 'owner',
  capabilities: ['providers.manage', 'documents.process'],
  csrf_token: 'csrf-token',
  expires_at: '2099-01-01T00:00:00Z',
}

let sequence = 0

function connector(overrides: Partial<ChatConnector> = {}): ChatConnector {
  sequence += 1
  return {
    id: `00000000-0000-4000-8000-${String(sequence).padStart(12, '0')}`,
    platform: 'dingtalk',
    display_name: '',
    corp_id: '',
    app_key: 'dingxxxx',
    has_secret: true,
    detection_status: 'pending',
    detection_checked_at: null,
    detection_message: '',
    active: false,
    version: 1,
    updated_at: '2026-09-11T00:00:00Z',
    ...overrides,
  }
}

async function setup(page: Page) {
  const state = {
    items: [] as ChatConnector[],
    creates: [] as Record<string, unknown>[],
    errors: [] as string[],
  }
  const replace = (updated: ChatConnector) => {
    state.items = state.items.map((item) => (item.id === updated.id ? updated : item))
    return updated
  }
  const find = (url: string) => state.items.find((item) => url.includes(item.id))!
  page.on('pageerror', (error) => state.errors.push(error.message))
  await page.route('**/api/v1/session', (route) => route.fulfill({ json: session }))
  await page.route('**/api/v1/chat-connectors', async (route) => {
    const method = route.request().method()
    if (method === 'GET') return route.fulfill({ json: { items: state.items } })
    if (method === 'POST') {
      const body = route.request().postDataJSON()
      state.creates.push(body)
      const created = connector({ display_name: body.display_name, app_key: body.app_key })
      state.items.push(created)
      return route.fulfill({ status: 201, json: created })
    }
    return route.fallback()
  })
  await page.route('**/api/v1/chat-connectors/*/detect', (route) => {
    const current = find(route.request().url())
    return route.fulfill({
      json: replace({
        ...current,
        detection_status: 'passed',
        detection_message: '令牌换取成功',
        detection_checked_at: '2026-09-11T01:00:00Z',
      }),
    })
  })
  await page.route('**/api/v1/chat-connectors/*/activate', (route) =>
    route.fulfill({ json: replace({ ...find(route.request().url()), active: true }) }),
  )
  await page.route('**/api/v1/chat-connectors/*/deactivate', (route) =>
    route.fulfill({ json: replace({ ...find(route.request().url()), active: false }) }),
  )
  return state
}

// 新增 → 检测 → 启用是唯一路径；密钥只上送一次，页面上永远看不到它。
// 多家企业各用自己的钉钉时，一个工作区可以并列接入多个机器人。
test('钉钉收单：新增、检测、启用、停用，可并列多个机器人，密钥不回显', async ({ page }) => {
  const state = await setup(page)
  await page.goto('/settings/dingtalk')
  await expect(page.getByRole('heading', { level: 1, name: '钉钉收单' })).toBeVisible()
  await expect(page.getByText('尚未配置')).toBeVisible()

  await page.getByLabel('名称（可选）').fill('甲公司')
  await page.getByLabel('AppKey').fill('dingabc')
  await page.getByLabel('AppSecret').fill('super-secret')
  await page.getByRole('button', { name: '添加机器人', exact: true }).click()
  const first = page.getByRole('article', { name: '甲公司' })
  await expect(first.getByText('已设置（不回显）')).toBeVisible()
  expect(state.creates).toEqual([
    {
      platform: 'dingtalk',
      display_name: '甲公司',
      app_key: 'dingabc',
      app_secret: 'super-secret',
    },
  ])
  // 密钥输入框清空、页面任何地方都不出现明文。
  await expect(page.getByLabel('AppSecret')).toHaveValue('')
  await expect(page.locator('body')).not.toContainText('super-secret')

  // 没检测通过前启用按钮禁用。
  const activate = first.getByRole('button', { name: '启用', exact: true })
  await expect(activate).toBeDisabled()
  await first.getByRole('button', { name: '检测凭据', exact: true }).click()
  await expect(first.getByText('检测通过')).toBeVisible()
  await expect(first.getByText('令牌换取成功')).toBeVisible()
  await expect(activate).toBeEnabled()
  await activate.click()
  await expect(first.getByText('已启用')).toBeVisible()
  await expect(
    page.locator('.connector-note').getByRole('link', { name: '账号与密码' }),
  ).toBeVisible()

  // 第二家企业的机器人与第一个并列，互不影响。
  await page.getByLabel('名称（可选）').fill('乙公司')
  await page.getByLabel('AppKey').fill('dingdef')
  await page.getByLabel('AppSecret').fill('another-secret')
  await page.getByRole('button', { name: '添加机器人', exact: true }).click()
  const second = page.getByRole('article', { name: '乙公司' })
  await expect(second.getByText('未启用')).toBeVisible()
  await expect(first.getByText('已启用')).toBeVisible()

  await first.getByRole('button', { name: '停用', exact: true }).click()
  await expect(first.getByText('未启用')).toBeVisible()
  expect(state.errors).toEqual([])
})
