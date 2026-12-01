import assert from 'node:assert/strict'
import { createRequire } from 'node:module'

const { chromium } = createRequire(import.meta.url)(process.env.OMNIRELAY_PLAYWRIGHT_MODULE)
const origin = process.env.H3_ORIGIN
const browser = await chromium.launch({ executablePath: process.env.OMNIRELAY_CHROME, args: ['--no-sandbox'] })

async function session(username) {
  const context = await browser.newContext({ ignoreHTTPSErrors: true })
  const login = await context.request.post(origin + '/auth/login', {
    headers: { Origin: origin }, data: { username, password: process.env.H3_PASSWORD },
  })
  assert.equal(login.status(), 204)
  return context
}

try {
  const creator = await session('manager')
  const me = await (await creator.request.get(origin + '/api/v1/me')).json()
  for (const [status, name] of [['active', '进行中交付'], ['planned', '下期交付']]) {
    const created = await creator.request.post(origin + '/api/v1/projects', {
      headers: { Origin: origin, 'X-CSRF-Token': me.csrf_token, 'Idempotency-Key': crypto.randomUUID() },
      data: { name, status },
    })
    assert.equal(created.status(), 200, await created.text())
  }
  await creator.close()

  const admin = await session('admin')
  const page = await admin.newPage()
  await page.goto(origin + '/#/projects')
  await page.getByRole('link', { name: '进行中交付' }).waitFor()
  assert.equal(await page.getByRole('link', { name: '下期交付' }).count(), 0)
  await page.getByRole('button', { name: '筛选与选择' }).click()
  const phase = page.getByRole('combobox', { name: '项目阶段' })
  assert.equal(await phase.inputValue(), 'active')
  await phase.selectOption('')
  await page.getByRole('button', { name: '收起', exact: true }).click()
  const planned = page.getByRole('link', { name: '下期交付' })
  const href = await planned.getAttribute('href')
  await planned.click()
  await page.getByRole('button', { name: '项目设置' }).click()
  await page.getByRole('textbox', { name: '项目名称' }).fill('已核验交付')
  await page.getByRole('button', { name: '保存设置' }).click()
  await page.getByRole('heading', { name: '已核验交付', exact: true }).first().waitFor()

  const projectPath = '/api/v1' + href.slice(1).replace(/\/overview$/, '')
  const members = await (await admin.request.get(origin + projectPath + '/members')).json()
  assert.deepEqual(members.data.members.map(m => m.account_id), ['manager'])
  assert.equal(members.data.can_manage, true)
  const ordinary = await session('second')
  assert.equal((await ordinary.request.get(origin + projectPath + '/overview')).status(), 404)
  const directory = await (await ordinary.request.get(origin + '/api/v1/projects')).json()
  assert.equal(directory.total, 0)
} finally {
  await browser.close()
}
