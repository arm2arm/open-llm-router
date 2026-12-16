import { expect, type APIRequestContext, type Page } from '@playwright/test'
import { readFileSync } from 'node:fs'

// This journey runs inside the local-auth suite's disposable router/database.
export async function checkAgentAccess(
  page: Page,
  request: APIRequestContext,
  base: string,
  password: string,
) {
  const errors: string[] = []
  page.on('pageerror', (error) => errors.push(error.message))
  await page.goto(`${base}/portal/sign-in/local`)
  await page.getByLabel('Local username', { exact: true }).fill('admin')
  await page.getByLabel('Local password', { exact: true }).fill(password)
  await page.getByRole('button', { name: 'Sign in with local account' }).click()
  await page.getByRole('link', { name: 'Agent access', exact: true }).click()
  await expect(
    page.getByRole('heading', { name: 'Connection address' }),
  ).toBeVisible()
  const label = `Browser agent ${Date.now()}`
  await page.getByRole('button', { name: 'Create administration key' }).click()
  await page.getByLabel('Agent or purpose').fill(label)
  await page.getByRole('checkbox', { name: /^admin_keys:delegate/ }).check()
  await page.getByRole('button', { name: 'Continue', exact: true }).click()
  await page.getByRole('button', { name: 'Add my detected address' }).click()
  await page.getByRole('button', { name: 'Continue', exact: true }).click()
  await page.getByRole('button', { name: 'Continue', exact: true }).click()
  await expect(
    page.getByRole('heading', { name: 'Review access' }),
  ).toBeVisible()
  await page
    .getByRole('dialog')
    .getByRole('button', { name: 'Create key', exact: true })
    .click()
  await expect(
    page.getByRole('heading', { name: 'Save your administration key' }),
  ).toBeVisible()
  const secret = await page
    .locator('[aria-label="New administration key"]')
    .innerText()
  expect(/^olr-admin-[A-Za-z0-9_-]{43}$/.test(secret)).toBe(true)
  const auth = { Authorization: `Bearer ${secret}` }
  expect(
    (
      await request.get(`${base}/api/admin/v1/identity`, { headers: auth })
    ).status(),
  ).toBe(200)
  expect(
    (
      await request.post(`${base}/api/admin/v1/read/list_admin_keys`, {
        headers: auth,
        data: {},
      })
    ).status(),
  ).toBe(403)
  await page.getByRole('button', { name: 'I saved the key' }).click()
  expect((await page.locator('body').innerText()).includes(secret)).toBe(false)
  for (const name of [
    'Download Hermes configuration',
    'Download generic MCP example',
  ]) {
    const downloading = page.waitForEvent('download')
    await page.getByRole('button', { name, exact: true }).click()
    const download = await downloading
    const file = await download.path()
    expect(file).toBeTruthy()
    const setup = readFileSync(file!, 'utf8')
    expect(setup.includes('${OLR_ADMIN_API_KEY}')).toBe(true)
    expect(setup.includes(secret)).toBe(false)
    expect(setup.includes(`${base}/api/admin/v1/mcp`)).toBe(true)
  }
  expect(
    await page.evaluate(
      (value) =>
        [...Object.values(localStorage), ...Object.values(sessionStorage)].some(
          (item) => item.includes(value),
        ),
      secret,
    ),
  ).toBe(false)
  // The global allowlist is a ceiling over every key's own networks.
  const identityStatus = async () =>
    (
      await request.get(`${base}/api/admin/v1/identity`, { headers: auth })
    ).status()
  const globalNetworks = page.getByLabel('Global IP addresses or CIDRs')
  await page.getByRole('button', { name: 'Edit global allowlist' }).click()
  await globalNetworks.fill('192.0.2.0/24')
  await page.getByRole('button', { name: 'Save global allowlist' }).click()
  await expect(page.getByText('Allowed: 192.0.2.0/24')).toBeVisible()
  await expect(
    page.getByText(/^Blocked by the global IP allowlist/).first(),
  ).toBeVisible()
  expect(await identityStatus()).toBe(403)
  await page.getByRole('button', { name: 'Edit global allowlist' }).click()
  await globalNetworks.fill('')
  await page.getByRole('button', { name: 'Remove global allowlist' }).click()
  await expect(
    page.getByText('Not set. Each key’s own networks apply.'),
  ).toBeVisible()
  expect(await identityStatus()).toBe(200)
  const card = page
    .getByRole('article')
    .filter({ has: page.getByRole('heading', { name: label, exact: true }) })
  await card
    .getByRole('button', { name: 'Restrict access', exact: true })
    .click()
  await page
    .getByRole('dialog')
    .getByLabel('usage:read', { exact: true })
    .uncheck()
  await expect(
    page.getByRole('dialog').getByLabel('Expires at'),
  ).toHaveAttribute('type', 'datetime-local')
  await page
    .getByRole('dialog')
    .getByRole('button', { name: 'Restrict access', exact: true })
    .click()
  await expect(page.getByRole('dialog')).toHaveCount(0)
  expect(
    (
      await request.post(`${base}/api/admin/v1/read/get_usage`, {
        headers: auth,
        data: {},
      })
    ).status(),
  ).toBe(403)
  await card.getByRole('button', { name: 'Rotate key', exact: true }).click()
  await expect(page.getByLabel('Agent or purpose')).toHaveValue(
    `${label} replacement`,
  )
  const dialog = page.getByRole('dialog')
  const next = dialog.getByRole('button', { name: 'Continue', exact: true })
  const create = dialog.getByRole('button', { name: 'Create key', exact: true })
  const back = dialog.getByRole('button', { name: 'Back', exact: true })
  await next.click()
  const networks = dialog.getByLabel('Approved IP addresses or CIDRs')
  const originalNetworks = await networks.inputValue()
  await networks.fill(`${originalNetworks}\n198.51.100.0/24`)
  await next.click()
  await next.click()
  await create.click()
  await expect(dialog.getByRole('alert')).toContainText(
    'Network 198.51.100.0/24 is outside the original',
  )
  await expect(dialog.getByRole('link', { name: /Sign in again/ })).toHaveCount(
    0,
  )
  await back.click()
  await back.click()
  await networks.fill(originalNetworks)
  await next.click()
  await next.click()
  await create.click()
  const replacement = await page
    .locator('[aria-label="New administration key"]')
    .innerText()
  expect(replacement).not.toBe(secret)
  const replacementAuth = { Authorization: `Bearer ${replacement}` }
  expect(
    (
      await request.get(`${base}/api/admin/v1/identity`, {
        headers: replacementAuth,
      })
    ).status(),
  ).toBe(200)
  await page.getByRole('button', { name: 'I saved the key' }).click()
  await card.getByRole('button', { name: 'Revoke', exact: true }).click()
  await page.getByRole('button', { name: 'Revoke key', exact: true }).click()
  await expect(card.getByText('Revoked', { exact: true })).toBeVisible()
  expect(
    (
      await request.get(`${base}/api/admin/v1/identity`, { headers: auth })
    ).status(),
  ).toBe(401)
  expect(
    (
      await request.get(`${base}/api/admin/v1/identity`, {
        headers: replacementAuth,
      })
    ).status(),
  ).toBe(200)
  const replacementCard = page.getByRole('article').filter({
    has: page.getByRole('heading', {
      name: `${label} replacement`,
      exact: true,
    }),
  })
  await replacementCard
    .getByRole('button', { name: 'Revoke', exact: true })
    .click()
  await page.getByRole('button', { name: 'Revoke key', exact: true }).click()
  await expect(
    replacementCard.getByText('Revoked', { exact: true }),
  ).toBeVisible()
  // An expired recent sign-in is explained before creation, and signing in
  // again returns to the review step with the wizard's choices intact.
  const session = '**/portal/api/auth/session'
  await page.route(session, async (route) => {
    const response = await route.fetch()
    await route.fulfill({
      response,
      json: { ...(await response.json()), recent_sign_in_seconds: 0 },
    })
  })
  await page.reload()
  const resumed = `${label} after sign-in`
  await page.getByRole('button', { name: 'Create administration key' }).click()
  await page.getByLabel('Agent or purpose').fill(resumed)
  await next.click()
  await page.getByRole('button', { name: 'Add my detected address' }).click()
  await next.click()
  await next.click()
  await expect(dialog.getByRole('status')).toContainText(
    'needs a sign-in within the last 15 minutes',
  )
  await page.unroute(session)
  await dialog
    .getByRole('link', { name: 'Sign in again as local administrator' })
    .click()
  await page.getByLabel('Local username', { exact: true }).fill('admin')
  await page.getByLabel('Local password', { exact: true }).fill(password)
  await page.getByRole('button', { name: 'Sign in with local account' }).click()
  await expect(
    page.getByRole('heading', { name: 'Review access' }),
  ).toBeVisible()
  await expect(dialog.getByText(resumed, { exact: false })).toBeVisible()
  await expect(dialog.getByRole('status')).toHaveCount(0)
  await create.click()
  await expect(
    page.getByRole('heading', { name: 'Save your administration key' }),
  ).toBeVisible()
  await page.getByRole('button', { name: 'I saved the key' }).click()
  expect(
    await page.evaluate(() => sessionStorage.getItem('olr-agent-key-draft')),
  ).toBeNull()
  expect(errors).toEqual([])
}
