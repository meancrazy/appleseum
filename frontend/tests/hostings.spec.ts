import { devices } from '@playwright/test'
import { test, expect, fakeApi } from './fixtures.ts'

for (const width of [375, 1_280]) {
  test(`hosting clears its selection, stays on Files, toggles one-time mode, and reuses active hosting at ${width}px`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 900 })
    await page.clock.install()
    const control = await fakeApi(page)
    let autoStop = true
    const active = () => ({
      id: 'test-hosting',
      url: 'itms-services://localhost/?action=download-manifest&url=https%3A%2F%2F192.168.50.10%3A8443%2Fmanifests%2Ftest.plist',
      qrUrl: '',
      count: 1,
      icon: '',
      name: 'Test app',
      targetDsid: '',
      targetAccount: '',
      autoStop,
    })
    let postRequests = 0
    const putPayloads: unknown[] = []
    await page.route('**/api/hostings', async (route) => {
      postRequests++
      const body = route.request().postDataJSON()
      expect(body.ids).toEqual(['01900000-0000-7000-8000-000000000001'])
      expect(body.autoStop).toBe(true)
      control.setHosting(active())
      await route.fulfill({ status: 201, json: active() })
    })
    await page.route('**/api/hostings/test-hosting', async (route) => {
      if (route.request().method() === 'PUT') {
        const body = route.request().postDataJSON()
        putPayloads.push(body)
        if (body.autoStop !== null) autoStop = body.autoStop
        control.setHosting(active())
      }
      await route.fulfill({ json: active() })
    })
    await page.goto('/')
    await page.getByRole('checkbox', { name: 'Example App', exact: true }).click()
    await page.getByRole('link', { name: 'Загрузки', exact: true }).click()
    const selected = page
      .locator('.downloads-table')
      .getByRole('checkbox', { name: 'Example App', exact: true, includeHidden: true })
    const start = page.getByRole('button', { name: 'Установить', exact: true })
    await selected.click()
    await start.click()
    const dialog = page.getByRole('dialog', { name: 'Приложения готовы' })
    await expect(dialog).toBeVisible()
    await expect(selected).toHaveAttribute('aria-checked', 'false')
    const oneTime = dialog.getByRole('switch', { name: 'Одноразовая раздача', exact: true })
    await expect(oneTime).toHaveAttribute('aria-checked', 'true')
    await oneTime.click()
    await expect(oneTime).toHaveAttribute('aria-checked', 'false')
    expect(putPayloads).toEqual([{ autoStop: false }])

    await dialog.getByRole('button', { name: 'Закрыть', exact: true }).click()
    const segments = page.getByRole('group', { name: 'Раздел загрузок', exact: true })
    await expect(segments.getByRole('button', { name: 'Файлы', exact: true })).toHaveAttribute(
      'aria-pressed',
      'true',
    )
    await expect(segments.getByRole('button', { name: /^Раздачи/ })).toContainText('1')
    await expect(start).toBeDisabled()

    await selected.click()
    await start.click()
    await expect(dialog).toBeVisible()
    await expect(oneTime).toHaveAttribute('aria-checked', 'false')
    expect(postRequests).toBe(2)
  })
}

test('install link opens in place without displaying its raw URL', async ({ page }) => {
  await page.addInitScript(() => {
    Object.defineProperty(navigator, 'userAgent', {
      value:
        'Mozilla/5.0 (iPhone; CPU iPhone OS 18_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/26.0 Mobile/15E148 Safari/604.1',
    })
  })
  await fakeApi(page)
  await page.goto('/')
  await page.getByRole('link', { name: 'Загрузки', exact: true }).click()
  await page.getByRole('checkbox', { name: 'Example App', exact: true }).click()
  await page.getByRole('button', { name: /^Установить/ }).click()
  const dialog = page.getByRole('dialog', { name: 'Приложения готовы' })
  await expect(dialog).toBeVisible()
  const open = dialog.getByRole('link', { name: 'Установить', exact: true })
  await expect(open).not.toHaveAttribute('target', '_blank')
  await expect(open).toHaveAttribute('href', /^itms-services:\/\//)
  await expect(dialog.getByRole('textbox')).toHaveCount(0)
  await expect(
    dialog.getByRole('button', { name: 'скопировать ссылку', exact: true }),
  ).toBeVisible()
})

test('copy install link over HTTP without displaying a link field', async ({ page }) => {
  await fakeApi(page)
  let qrRequests = 0
  await page.route('**/api/hostings/*/qr*', (route) => {
    qrRequests++
    return route.fallback()
  })
  await page.goto('/downloads')
  await page.evaluate(() => {
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: undefined })
    document.execCommand = (command) => {
      const input = document.activeElement as HTMLTextAreaElement
      if (command !== 'copy' || input.tagName !== 'TEXTAREA') return false
      document.documentElement.dataset.copiedInstallLink = input.value
      return true
    }
  })
  await page.getByRole('checkbox', { name: 'Example App', exact: true }).click()
  await page.getByRole('button', { name: /^Установить/ }).click()
  const dialog = page.getByRole('dialog', { name: 'Приложения готовы' })
  await expect(dialog.getByRole('link', { name: 'Установить', exact: true })).toHaveCount(0)
  const qrImage = dialog.getByRole('img', { name: 'QR-код для установки приложений', exact: true })
  await expect(qrImage).toBeVisible()
  await expect(qrImage).toHaveAttribute('src', /^data:image\/svg\+xml;charset=utf-8,/)
  expect(qrRequests).toBe(0)
  await dialog.getByRole('button', { name: 'скопировать ссылку', exact: true }).click()
  const toast = page.locator('.notification-card')
  await expect(toast).toBeVisible()
  await expect(toast).toHaveAttribute('role', 'status')
  await expect(toast).toContainText('Ссылка скопирована')
  await toast.getByRole('button', { name: 'Закрыть', exact: true }).click()
  await expect(toast).toHaveCount(0)
  await expect(dialog).toBeVisible()
  const copied = await page.locator('html').getAttribute('data-copied-install-link')
  const manifestUrl = new URL(new URL(copied!).searchParams.get('url')!)
  expect(manifestUrl.searchParams.get('trace_id')).toMatch(/^[a-z0-9]{7}$/)
  expect(manifestUrl.searchParams.get('lang')).toBe('ru')
  await expect(page.locator('textarea')).toHaveCount(0)
})

test('desktop QR passively tracks installation progress once scanned', async ({ page }) => {
  await page.clock.install()
  await fakeApi(page)
  let progress = { stage: 'waiting', percent: 0, skipped: 0 }
  const seenTraces: string[] = []
  await page.route('**/api/hostings/*/progress/*', (route) => {
    seenTraces.push(new URL(route.request().url()).pathname.split('/').at(-1)!)
    return route.fulfill({ json: progress })
  })
  await page.goto('/downloads')
  await page.getByRole('checkbox', { name: 'Example App', exact: true }).click()
  await page.getByRole('button', { name: /^Установить/ }).click()
  const dialog = page.getByRole('dialog', { name: 'Приложения готовы' })
  await expect(
    dialog.getByRole('img', { name: 'QR-код для установки приложений', exact: true }),
  ).toBeVisible()
  await page.clock.runFor(11_000)
  expect(seenTraces.length).toBeGreaterThan(0)
  expect(seenTraces[0]).toMatch(/^[a-z0-9]{7}$/)
  await expect(dialog.locator('.install-feedback')).toHaveCount(0)
  await expect(dialog.getByRole('alert')).toHaveCount(0)

  progress = { stage: 'manifest', percent: 0, skipped: 0 }
  await page.clock.runFor(1_100)
  await expect(dialog.getByRole('status')).toHaveText('Загрузка манифеста…')

  progress = { stage: 'transferring', percent: 43, skipped: 0 }
  await page.clock.runFor(1_100)
  await expect(dialog.getByRole('status')).toHaveText('Загрузка IPA-файлов (43%)…')

  progress = { stage: 'complete', percent: 100, skipped: 0 }
  await page.clock.runFor(1_100)
  await expect(dialog.getByRole('status')).toContainText('Все файлы переданы')
})

test('desktop falls back to Safari instructions when qrUrl is absent', async ({ page }) => {
  const env = await fakeApi(page)
  await page.route('**/api/hostings', async (route) => {
    if (route.request().method() !== 'POST') return route.fallback()
    const hosting = {
      id: 'test-hosting',
      url: 'itms-services://localhost/?action=download-manifest&url=https%3A%2F%2F192.168.50.10%3A8443%2Fmanifests%2Ftest.plist',
      qrUrl: '',
      count: 1,
      icon: '',
    }
    env.setHosting(hosting)
    await route.fulfill({ status: 201, json: hosting })
  })
  await page.goto('/downloads')
  await page.getByRole('checkbox', { name: 'Example App', exact: true }).click()
  await page.getByRole('button', { name: /^Установить/ }).click()
  const dialog = page.getByRole('dialog', { name: 'Приложения готовы' })
  await expect(dialog).toContainText('Откройте эту страницу в Safari на iPhone/iPad')
  await expect(dialog.locator('img.hosting-qr-image')).toHaveCount(0)
})

test('non-Safari iOS browser skips QR and passively tracks copied link', async ({ page }) => {
  await page.clock.install()
  await page.addInitScript(() => {
    Object.defineProperty(navigator, 'userAgent', {
      value:
        'Mozilla/5.0 (iPhone; CPU iPhone OS 18_6 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) CriOS/131.0.0.0 Mobile/15E148 Safari/604.1',
    })
    Object.defineProperty(navigator, 'clipboard', { configurable: true, value: undefined })
    document.execCommand = (command) => {
      const input = document.activeElement as HTMLTextAreaElement
      if (command !== 'copy' || input.tagName !== 'TEXTAREA') return false
      document.documentElement.dataset.copiedInstallLink = input.value
      return true
    }
  })
  await fakeApi(page)
  let qrRequests = 0
  let progress = { stage: 'waiting', percent: 0, skipped: 0 }
  const traces: string[] = []
  await page.route('**/api/hostings/*/qr*', (route) => {
    qrRequests++
    return route.fallback()
  })
  await page.route('**/api/hostings/*/progress/*', (route) => {
    traces.push(new URL(route.request().url()).pathname.split('/').at(-1)!)
    return route.fulfill({ json: progress })
  })
  await page.goto('/downloads')
  await page.getByRole('checkbox', { name: 'Example App', exact: true }).click()
  await page.getByRole('button', { name: /^Установить/ }).click()
  const dialog = page.getByRole('dialog', { name: 'Приложения готовы' })
  await expect(dialog).toContainText('Откройте эту страницу в Safari на iPhone/iPad')
  await expect(dialog.locator('img.hosting-qr-image')).toHaveCount(0)
  expect(qrRequests).toBe(0)
  expect(traces).toHaveLength(0)

  await dialog.getByRole('button', { name: 'Скопировать ссылку', exact: true }).click()
  await expect(page.getByRole('status').filter({ hasText: 'Ссылка скопирована' })).toBeVisible()
  const copied = await page.locator('html').getAttribute('data-copied-install-link')
  const trace = new URL(new URL(copied!).searchParams.get('url')!).searchParams.get('trace_id')!
  expect(trace).toMatch(/^[a-z0-9]{7}$/)
  await expect.poll(() => traces.includes(trace)).toBe(true)
  await expect(dialog.locator('.install-feedback')).toHaveCount(0)

  progress = { stage: 'manifest', percent: 0, skipped: 0 }
  await page.clock.runFor(1_100)
  await expect(dialog.getByRole('status')).toHaveText('Загрузка манифеста…')
})

for (const width of [375, 1_280]) {
  test(`hosting DNS verification failure keeps selection and explains two-device recovery at ${width}px`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 900 })
    const control = await fakeApi(page)
    control.setState({ mode: { ish: true } })
    await page.route('**/api/hostings', (route) =>
      route.fulfill({ status: 502, json: { code: 'delivery_verification_failed' } }),
    )
    await page.goto('/downloads')
    const selected = page.getByRole('checkbox', { name: 'Example App', exact: true })
    await selected.click()
    await page.getByRole('button', { name: 'Установить', exact: true }).click()
    const error = page.getByRole('alert')
    await expect(error).toHaveText(
      'Локальная установка на этом устройстве недоступна. Используйте режим "два устройства".',
    )
    await expect(error.getByRole('link', { name: 'режим "два устройства"' })).toHaveAttribute(
      'href',
      'https://github.com/hyperion-cs/appleseum/blob/main/README_RU.md#2.1.1-two-devices',
    )
    await expect(selected).toHaveAttribute('aria-checked', 'true')
    const failure = page.getByRole('dialog', { name: 'Действие не выполнено', exact: true })
    await expect(failure).toBeVisible()
    await expect(page.locator('.notice')).toHaveCount(0)
    await expect(page.locator('.hostings-section')).toHaveCount(0)
    await failure.getByRole('button', { name: 'Понятно', exact: true }).click()
    await page.getByRole('button', { name: 'English', exact: true }).click()
    await page.getByRole('button', { name: 'Install', exact: true }).click()
    await expect(error).toHaveText(
      'Installation on this device is unavailable. Use "two devices" mode.',
    )
    await expect(error.getByRole('link', { name: '"two devices" mode' })).toHaveAttribute(
      'href',
      'https://github.com/hyperion-cs/appleseum/blob/main/README.md#2.1.1-two-devices',
    )
    await expect(selected).toHaveAttribute('aria-checked', 'true')
  })
}

for (const device of ['iPhone 13', 'iPad Mini']) {
  test.describe(`explicit installation on ${device}`, () => {
    const profile = devices[device]!
    test.use({
      viewport: profile.viewport,
      userAgent: profile.userAgent,
      deviceScaleFactor: profile.deviceScaleFactor,
      isMobile: profile.isMobile,
      hasTouch: profile.hasTouch,
    })
    for (const delay of [0, 500]) {
      test(`starting hosting never activates installation with ${delay}ms response`, async ({
        page,
      }) => {
        await page.addInitScript(() => {
          document.addEventListener(
            'click',
            (event) => {
              const link = event.target instanceof Element ? event.target.closest('a[href]') : null
              if (!link?.getAttribute('href')?.startsWith('itms-services:')) return
              // Observe the handoff without invoking a system installer during the test.
              event.preventDefault()
              const root = document.documentElement
              root.dataset.installActivations = String(
                Number(root.dataset.installActivations || '0') + 1,
              )
            },
            true,
          )
          Object.defineProperty(navigator, 'clipboard', { configurable: true, value: undefined })
          document.execCommand = (command) => command === 'copy'
        })
        let popups = 0
        page.on('popup', () => popups++)
        await fakeApi(page)
        await page.route('**/api/hostings', async (route) => {
          if (delay) await new Promise((resolve) => setTimeout(resolve, delay))
          await route.fallback()
        })
        await page.goto('/downloads')
        await page.getByRole('checkbox', { name: 'Example App', exact: true }).tap()
        await page.getByRole('button', { name: 'Установить', exact: true }).tap()
        const dialog = page.getByRole('dialog', { name: 'Приложения готовы' })
        await expect(dialog).toBeVisible()
        const install = dialog.getByRole('link', { name: 'Установить', exact: true })
        await expect(install).toBeVisible()
        await expect(install).not.toBeFocused()
        await expect(dialog).toBeFocused()
        // Give a delayed touch compatibility click time to reach the newly opened dialog.
        await page.waitForTimeout(400)
        await expect(dialog.locator('.install-feedback')).toHaveCount(0)
        await expect(page.locator('html')).not.toHaveAttribute('data-install-activations')
        expect(popups).toBe(0)
        await dialog.getByRole('button', { name: 'скопировать ссылку', exact: true }).tap()
        const toast = page.locator('.notification-card')
        await expect(toast).toBeVisible()
        await expect(toast).toContainText('Ссылка скопирована')
        await expect(page.locator('html')).not.toHaveAttribute('data-install-activations')
        await expect(dialog.locator('.install-feedback')).toHaveCount(0)
        await install.tap()
        await expect(page.locator('html')).toHaveAttribute('data-install-activations', '1')
        await expect(dialog.locator('.install-feedback')).toBeVisible()
        await dialog.getByRole('button', { name: 'Закрыть', exact: true }).tap()
        await expect(dialog).toHaveCount(0)
        await page
          .getByRole('group', { name: 'Раздел загрузок', exact: true })
          .getByRole('button', { name: /^Раздачи/ })
          .tap()
        await page.getByRole('button', { name: 'Открыть раздачу — Test app', exact: true }).tap()
        await expect(dialog).toBeVisible()
        await expect(dialog.locator('.install-feedback')).toHaveCount(0)
        await expect(page.locator('html')).toHaveAttribute('data-install-activations', '1')
      })
    }
  })
}

test('hidden hosting sessions do not poll and opening the section fetches current items', async ({
  page,
}) => {
  await page.clock.install()
  const control = await fakeApi(page)
  control.setHosting({ id: 'test-hosting', url: 'about:blank', qrUrl: '', count: 1, icon: '' })
  let reads = 0
  await page.route('**/api/hostings?*', (route) => {
    reads++
    return route.fallback()
  })
  await page.goto('/downloads')
  const picker = page.getByRole('group', { name: 'Раздел загрузок', exact: true })
  await expect(picker).toBeVisible()
  await expect(picker.getByRole('button', { name: 'Файлы', exact: true })).toHaveAttribute(
    'aria-pressed',
    'true',
  )
  await page.clock.runFor(7_800)
  expect(reads).toBe(0)
  await picker.getByRole('button', { name: /^Раздачи/ }).click()
  await expect(page.locator('.hostings-table').getByText('Test app', { exact: true })).toBeVisible()
  expect(reads).toBeGreaterThan(0)
  await picker.getByRole('button', { name: 'Файлы', exact: true }).click()
  const previous = reads
  await page.clock.runFor(7_800)
  expect(reads).toBe(previous)
  await expect(page.locator('.downloads-table')).toBeVisible()
})

for (const width of [375, 1_440]) {
  test(`hostings have independent controls, cursor pages and bulk stop at ${width}px`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 1_000 })
    const pageSize = width > 600 ? 5 : 3
    await page.addInitScript(
      (size) => localStorage.setItem('appleseum.pageSize.hosting', String(size)),
      pageSize,
    )
    const control = await fakeApi(page)
    let hostings = Array.from({ length: 13 }, (_, i) => ({
      id: `hosting-${i + 1}`,
      name: `Hosted app ${String(i + 1).padStart(2, '0')}`,
      icon: '',
      count: i + 1,
      owner: `user${i}@example.test`,
      createdAt: '2026-11-10T12:00:00Z',
      url: 'about:blank#hosting-' + (i + 1),
    }))
    control.setState({ hostingCount: hostings.length, mode: { service: true } })
    const requests: string[] = [],
      stopped: string[][] = []
    await page.route('**/api/hostings?**', async (route) => {
      const query = new URL(route.request().url()).searchParams
      expect(query.has('offset')).toBe(false)
      requests.push(query.toString())
      const found = hostings.filter((hosting) =>
        hosting.name.toLowerCase().includes((query.get('q') ?? '').toLowerCase()),
      )
      const limit = Number(query.get('limit') ?? 5),
        cursor = query.get('cursor') ?? ''
      const boundary = found.findIndex((hosting) => hosting.id === cursor)
      const start = cursor
        ? query.get('move') === 'prev'
          ? Math.max(0, boundary - limit)
          : boundary + 1
        : 0
      await route.fulfill({
        json: {
          items: found.slice(start, start + limit).map((row) => ({ ...row, cursor: row.id })),
          total: found.length,
          next: start + limit < found.length,
          previous: start > 0,
        },
      })
    })
    await page.route('**/api/hostings/selection', (route) =>
      route.fulfill({
        json: {
          ids: hostings
            .filter((hosting) =>
              hosting.name
                .toLowerCase()
                .includes((route.request().postDataJSON().query ?? '').toLowerCase()),
            )
            .map((hosting) => hosting.id),
        },
      }),
    )
    await page.route('**/api/hostings/*', async (route) => {
      const path = new URL(route.request().url()).pathname
      if (path.endsWith('/stop')) {
        const ids = route.request().postDataJSON().ids as string[]
        stopped.push(ids)
        hostings = hostings.filter((hosting) => !ids.includes(hosting.id))
        control.setState({ hostingCount: hostings.length })
        return route.fulfill({ status: 204 })
      }
      const hosting = hostings.find((hosting) => path.endsWith('/' + hosting.id))
      return hosting ? route.fulfill({ json: hosting }) : route.fallback()
    })
    await page.goto('/downloads')
    await page.getByRole('button', { name: /^Раздачи/ }).click()
    const region = page.getByRole('region', { name: 'Раздачи', exact: true })
    const table = region.getByRole('table', { name: 'Раздачи', exact: true })
    await expect(table.locator('tbody tr')).toHaveCount(pageSize)
    await expect(page.locator('.downloads-table')).toBeHidden()
    await expect(page.locator('.table-wrap:visible')).toHaveCount(1)
    if (width > 600) {
      expect(
        await table.locator('thead').evaluate((el) => el.getBoundingClientRect().height),
      ).toBeLessThanOrEqual(44)
    }
    await expect(table.locator('thead')).toContainText('Начало раздачи')
    await expect(table.locator('thead')).not.toContainText('Файлов')
    await expect(region.getByRole('button', { name: 'Ещё', exact: true })).toHaveCount(
      width > 600 ? 0 : 1,
    )
    const firstRow = table.locator('tbody tr').first()
    const firstCheck = firstRow.getByRole('checkbox')
    await firstRow.getByText('Hosted app 01', { exact: true }).click()
    await expect(firstCheck).toHaveAttribute('aria-checked', 'true')
    await firstCheck.click()
    await expect(firstCheck).toHaveAttribute('aria-checked', 'false')
    if (width > 600) {
      await table.locator('thead').getByRole('checkbox').click()
      await expect(table.locator('tbody [aria-checked="true"]')).toHaveCount(pageSize)
      await table.locator('thead').getByRole('checkbox').click()
      await expect(table.locator('tbody [aria-checked="true"]')).toHaveCount(0)
    }
    await firstCheck.click()
    await expect(firstCheck).toHaveAttribute('aria-checked', 'true')
    if (width > 600) {
      await region.getByRole('button', { name: 'Открыть раздачу', exact: true }).click()
    } else {
      await region.getByRole('button', { name: 'Ещё', exact: true }).click()
      await page
        .getByRole('dialog', { name: 'Ещё', exact: true })
        .getByRole('button', { name: 'Детали', exact: true })
        .click()
    }
    const view = page.getByRole('dialog', { name: 'Приложения готовы', exact: true })
    await expect(view).toBeVisible()
    await view.getByRole('button', { name: 'Закрыть', exact: true }).click()
    await expect(firstCheck).toHaveAttribute('aria-checked', 'true')
    await firstCheck.click()
    await expect(firstCheck).toHaveAttribute('aria-checked', 'false')
    await table.getByRole('checkbox', { name: 'Hosted app 01', exact: true }).click()
    await region.getByRole('button', { name: 'Вперёд', exact: true }).click()
    await expect(
      table.getByText(`Hosted app ${String(pageSize + 1).padStart(2, '0')}`, { exact: true }),
    ).toBeVisible()
    await table
      .getByRole('checkbox', {
        name: `Hosted app ${String(pageSize + 1).padStart(2, '0')}`,
        exact: true,
      })
      .click()
    await region.getByRole('button', { name: 'Остановить', exact: true }).click()
    const confirm = page.getByRole('dialog', {
      name: 'Остановить выбранные раздачи?',
      exact: true,
    })
    await confirm.getByRole('button', { name: 'Остановить', exact: true }).click()
    await expect.poll(() => stopped.length).toBe(1)
    expect(stopped[0].sort()).toEqual(['hosting-1', `hosting-${pageSize + 1}`].sort())
    expect(
      requests.some((query) => new URLSearchParams(query).get('cursor') === `hosting-${pageSize}`),
    ).toBe(true)
    const search = region.getByRole('searchbox', { name: 'Поиск раздач', exact: true })
    await search.fill('Hosted app 13')
    await expect(table.locator('tbody tr')).toHaveCount(1)
    await expect(table.getByText('Hosted app 13', { exact: true })).toBeVisible()
    await expect(search).toBeVisible()
    await expect(table.getByRole('checkbox', { name: 'Hosted app 13', exact: true })).toBeVisible()
    if (width <= 600) {
      await region.getByRole('button', { name: 'Ещё', exact: true }).click()
      const menu = page.getByRole('dialog', { name: 'Ещё', exact: true })
      const options = menu.locator('.sort-options')
      await expect(options).toBeVisible()
      await expect(options.locator('.chosen')).toContainText('По убыванию')
      const name = options.getByRole('button').filter({ hasText: 'Приложение' })
      await name.click()
      await expect(menu).toBeVisible()
      await expect(name).toHaveClass(/\bchosen\b/)
      await expect(name).toContainText('По возрастанию')
      await name.click()
      await expect(name).toContainText('По убыванию')
      await expect(options.locator('svg')).toHaveCount(0)
      await menu.getByRole('button', { name: 'Закрыть', exact: true }).click()
    }
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  })
}

for (const width of [375, 1_440]) {
  test(`a single hosting session uses compact controls and follows count changes at ${width}px`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 900 })
    await page.clock.install()
    const control = await fakeApi(page)
    const first = {
      id: 'hosting-one',
      name: 'Hosted app',
      icon: '',
      count: 2,
      owner: 'user@example.test',
      createdAt: '2026-11-10T12:00:00Z',
      url: 'about:blank#one',
    }
    const second = { ...first, id: 'hosting-two', name: 'Other hosting', url: 'about:blank#two' }
    let hostings = [first]
    control.setState({ hostingCount: hostings.length, mode: { service: true } })
    const stopped: string[][] = []
    await page.route('**/api/hostings?**', (route) => {
      const query = new URL(route.request().url()).searchParams
      const items = hostings.filter((hosting) => hosting.name.includes(query.get('q') ?? ''))
      return route.fulfill({ json: { items, total: items.length, next: false, previous: false } })
    })
    await page.route('**/api/hostings/*', (route) => {
      const path = new URL(route.request().url()).pathname
      if (path.endsWith('/stop')) {
        const ids = route.request().postDataJSON().ids as string[]
        stopped.push(ids)
        if (stopped.length === 1)
          return route.fulfill({ status: 503, json: { code: 'storage_failed' } })
        hostings = hostings.filter((hosting) => !ids.includes(hosting.id))
        control.setState({ hostingCount: hostings.length })
        return route.fulfill({ status: 204 })
      }
      const hosting = hostings.find((hosting) => path.endsWith('/' + hosting.id))
      return hosting ? route.fulfill({ json: hosting }) : route.fallback()
    })
    await page.goto('/downloads')
    await page.getByRole('button', { name: /^Раздачи/ }).click()
    const region = page.getByRole('region', { name: 'Раздачи', exact: true })
    const table = region.getByRole('table')
    await expect(table.getByText(first.name, { exact: true })).toBeVisible()
    await expect(region.locator('.toolbar, thead, .pagination, [role=checkbox]')).toHaveCount(0)
    await expect(table.getByText('и ещё 1 шт.', { exact: true })).toBeVisible()
    await table.getByText(first.name, { exact: true }).click()
    await expect(table.locator('tr.selected')).toHaveCount(0)
    await region.getByRole('button', { name: 'Открыть раздачу — Hosted app', exact: true }).click()
    await page.getByRole('dialog').getByRole('button', { name: 'Закрыть', exact: true }).click()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)

    hostings = [first, second]
    control.setState({ hostingCount: hostings.length })
    await page.clock.runFor(2_600)
    const search = region.getByRole('searchbox', { name: 'Поиск раздач', exact: true })
    await expect(search).toBeVisible()
    await expect(table.locator('tbody tr')).toHaveCount(2)
    await search.fill('Other')
    await page.clock.runFor(300)
    await expect(table.locator('tbody tr')).toHaveCount(1)
    await expect(search).toBeVisible()
    await table.getByRole('checkbox', { name: second.name, exact: true }).click()
    hostings = [first]
    control.setState({ hostingCount: hostings.length })
    await page.clock.runFor(2_900)
    await expect(table.getByText(first.name, { exact: true })).toBeVisible()
    await expect(region.locator('.toolbar, thead, .pagination, [role=checkbox]')).toHaveCount(0)

    const stop = region.getByRole('button', { name: 'Остановить — Hosted app', exact: true })
    await stop.click()
    const confirm = page.getByRole('dialog', { name: 'Остановить раздачу?', exact: true })
    await expect(confirm).toBeVisible()
    await confirm.getByRole('button', { name: 'Отмена', exact: true }).click()
    expect(stopped).toEqual([])
    await stop.click()
    await confirm.getByRole('button', { name: 'Остановить', exact: true }).click()
    const failure = page.getByRole('dialog', { name: 'Действие не выполнено', exact: true })
    await expect(failure.getByRole('alert')).toHaveText('Не удалось сохранить данные на сервере.')
    await expect(table.getByText(first.name, { exact: true })).toBeVisible()
    await failure.getByRole('button', { name: 'Понятно', exact: true }).click()
    await page.waitForFunction(() => !history.state?.modal)
    await stop.click()
    await confirm.getByRole('button', { name: 'Остановить', exact: true }).click()
    await expect(region).toHaveCount(0)
    await expect(page.locator('.segmented-control')).toHaveCount(0)
    await expect(page.locator('.downloads-table')).toBeVisible()
    expect(stopped).toEqual([[first.id], [first.id]])
  })
}

test('local guests keep Hosting open when the hosting count changes and state is polled', async ({
  page,
}) => {
  await page.setViewportSize({ width: 375, height: 900 })
  await fakeApi(page, false)
  await page.clock.install()
  await page.goto('/downloads')
  await page.getByRole('checkbox', { name: 'Example App', exact: true }).click()
  await page.getByRole('button', { name: 'Установить', exact: true }).click()
  await page.getByRole('dialog').getByRole('button', { name: 'Закрыть', exact: true }).click()
  const hosting = page.locator('.library-sections').getByRole('button', { name: /^Раздачи/ })
  await hosting.click()
  await expect(hosting).toHaveAttribute('aria-pressed', 'true')
  await page.clock.runFor(5_200)
  await expect(hosting).toHaveAttribute('aria-pressed', 'true')
  await expect(page.locator('.hostings-table')).toBeVisible()
  await expect(page.locator('.downloads-table')).toBeHidden()
})

test('auto-stopped hosting switches to stopped view, hides QR and controls, and survives state 404', async ({
  page,
}) => {
  await page.clock.install()
  const control = await fakeApi(page)
  let progress = { stage: 'waiting', percent: 0, skipped: 0, autoStopped: false }
  await page.route('**/api/hostings/*/progress/*', (route) => route.fulfill({ json: progress }))
  await page.goto('/downloads')
  await page.getByRole('checkbox', { name: 'Example App', exact: true }).click()
  await page.getByRole('button', { name: /^Установить/ }).click()
  const dialog = page.getByRole('dialog', { name: 'Приложения готовы', exact: true })
  await expect(
    dialog.getByRole('img', { name: 'QR-код для установки приложений', exact: true }),
  ).toBeVisible()

  progress = { stage: 'complete', percent: 100, skipped: 0, autoStopped: true }
  control.setHosting(null)
  await page.clock.runFor(3_000)

  const stopped = page.getByRole('dialog', { name: 'Файлы переданы', exact: true })
  await expect(stopped).toBeVisible()
  await expect(stopped.getByRole('status')).toHaveText('Все файлы переданы на устройство.')
  await expect(stopped).toContainText('экране "Домой" на устройстве.')
  await expect(stopped).not.toContainText('Браузер можно свернуть')
  await expect(stopped.getByRole('img')).toHaveCount(0)
  await expect(stopped.getByRole('button', { name: /скопировать ссылку/i })).toHaveCount(0)
  await expect(stopped.getByRole('switch')).toHaveCount(0)
})

test('unified dialog falls back to prepare on mismatched bound target and restores QR when switched back', async ({
  page,
}) => {
  const control = await fakeApi(page)
  const appItem = {
    id: '01900000-0000-7000-8000-000000000001',
    name: 'Bound App',
    icon: '',
    productId: '',
    bundleName: '',
    canManage: true,
    fairPlay: 'bound',
    sinfUserHex: '11111111',
    accountHint: 'a@example.test; 0x11111111',
    canUnbind: false,
    signature: 'ok',
    codeSignStatus: 'apple_app_store',
    codeSignIntegrity: 'valid',
    hasProvisioningProfile: false,
    profileType: '',
    profileDeviceCount: 0,
    profileExpired: false,
    certExpired: false,
  }
  await page.route('**/api/hostings/preflight', (route) =>
    route.fulfill({
      json: {
        items: [appItem],
        keys: [
          {
            dsid: '1',
            label: 'a@example.test',
            userHex: '11111111',
            keyIds: [5],
            source: 'auto',
            current: true,
            updatedAt: '2026-10-25T10:00:00Z',
          },
          {
            dsid: '2',
            label: 'b@example.test',
            userHex: '22222222',
            keyIds: [5],
            source: 'imported',
            current: false,
            updatedAt: '2026-10-25T10:00:00Z',
          },
        ],
        currentAccountUserHex: '11111111',
      },
    }),
  )
  let replaceCalls = 0
  await page.route('**/api/hostings', async (route) => {
    if (route.request().method() === 'POST' && route.request().postDataJSON()?.replaceId) {
      replaceCalls++
    }
    await route.fallback()
  })
  await page.goto('/downloads')
  await page.getByRole('checkbox', { name: 'Example App', exact: true }).click()
  await page.getByRole('button', { name: /^Установить/ }).click()

  const activeDialog = page.getByRole('dialog', {
    name: 'Приложения готовы',
    exact: true,
  })
  await expect(activeDialog).toBeVisible()
  const trigger = activeDialog.getByRole('button', { name: 'Целевой аккаунт Apple', exact: true })
  await trigger.click()
  const picker = page.getByRole('dialog', { name: 'Целевой аккаунт Apple', exact: true })
  await picker.getByRole('option', { name: /b@example\.test/ }).click()

  const prepareDialog = page.getByRole('dialog', { name: 'Подготовка к установке', exact: true })
  await expect(prepareDialog).toBeVisible()
  await expect(prepareDialog.locator('.prepare-table')).toContainText('Bound App')
  expect(replaceCalls).toBe(0)

  await prepareDialog.getByRole('button', { name: 'Целевой аккаунт Apple', exact: true }).click()
  await page
    .getByRole('dialog', { name: 'Целевой аккаунт Apple', exact: true })
    .getByRole('option', { name: /a@example\.test/ })
    .click()
  await expect(activeDialog).toBeVisible()
  expect(replaceCalls).toBe(0)
  control.setHosting(null)
})

test('acquiring a new key from active QR dialog opens prepare view when bound mismatch remains', async ({
  page,
}) => {
  await fakeApi(page)
  const keys = [
    {
      dsid: '1',
      label: 'a@example.test',
      userHex: '11111111',
      keyIds: [5],
      source: 'auto',
      current: true,
      updatedAt: '2026-10-25T10:00:00Z',
    },
  ]
  const boundItem = {
    id: '01900000-0000-7000-8000-000000000001',
    name: 'Bound App',
    icon: '',
    productId: '',
    bundleName: '',
    canManage: true,
    fairPlay: 'bound',
    sinfUserHex: '11111111',
    accountHint: 'a@example.test; 0x11111111',
    canUnbind: false,
    signature: 'ok',
    codeSignStatus: 'apple_app_store',
    codeSignIntegrity: 'valid',
    hasProvisioningProfile: false,
    profileType: '',
    profileDeviceCount: 0,
    profileExpired: false,
    certExpired: false,
  }
  await page.route('**/api/hostings/preflight', (route) =>
    route.fulfill({
      json: {
        items: [boundItem],
        keys,
        currentAccountUserHex: '11111111',
      },
    }),
  )
  await page.route('**/api/drm-keys/one-time-login', (route) => {
    const acquired = {
      dsid: '2',
      label: 'c@example.test',
      userHex: '33333333',
      keyIds: [5],
      source: 'imported',
      current: false,
      updatedAt: '2026-10-25T10:05:00Z',
    }
    keys.push(acquired)
    return route.fulfill({ json: acquired })
  })
  let replaceCalls = 0
  await page.route('**/api/hostings', async (route) => {
    if (route.request().method() === 'POST' && route.request().postDataJSON()?.replaceId) {
      replaceCalls++
    }
    await route.fallback()
  })

  await page.goto('/downloads')
  await page.getByRole('checkbox', { name: 'Example App', exact: true }).click()
  await page.getByRole('button', { name: /^Установить/ }).click()

  const activeDialog = page.getByRole('dialog', {
    name: 'Приложения готовы',
    exact: true,
  })
  await expect(activeDialog).toBeVisible()
  await activeDialog.getByRole('button', { name: 'Целевой аккаунт Apple', exact: true }).click()
  await page
    .getByRole('dialog', { name: 'Целевой аккаунт Apple', exact: true })
    .getByRole('option', { name: 'Другой аккаунт', exact: true })
    .click()

  const drmDialog = page.getByRole('dialog', { name: 'DRM-ключ аккаунта', exact: true })
  await drmDialog.getByRole('textbox').first().fill('c@example.test')
  await drmDialog.locator('input[type="password"]').fill('secret123')
  await drmDialog.getByRole('button', { name: 'Получить ключ', exact: true }).click()

  const prepareDialog = page.getByRole('dialog', { name: 'Подготовка к установке', exact: true })
  await expect(prepareDialog).toBeVisible()
  await expect(prepareDialog.locator('.prepare-table')).toContainText('Bound App')
  await expect(
    prepareDialog.getByRole('button', { name: 'Целевой аккаунт Apple', exact: true }),
  ).toContainText('c@example.test (0x33333333)')
  expect(replaceCalls).toBe(0)

  await prepareDialog.getByRole('button', { name: 'Целевой аккаунт Apple', exact: true }).click()
  await page
    .getByRole('dialog', { name: 'Целевой аккаунт Apple', exact: true })
    .getByRole('option', { name: /a@example\.test/ })
    .click()
  await expect(activeDialog).toBeVisible()
  expect(replaceCalls).toBe(0)
})

test('host anyway on bound IPA resyncs target dropdown to bound account', async ({ page }) => {
  const control = await fakeApi(page)
  const boundItem = {
    id: '01900000-0000-7000-8000-000000000001',
    name: 'Bound App',
    icon: '',
    productId: '',
    bundleName: '',
    canManage: true,
    fairPlay: 'bound',
    sinfUserHex: '11111111',
    accountHint: 'a@example.test; 0x11111111',
    canUnbind: false,
    signature: 'ok',
    codeSignStatus: 'apple_app_store',
    codeSignIntegrity: 'valid',
    hasProvisioningProfile: false,
    profileType: '',
    profileDeviceCount: 0,
    profileExpired: false,
    certExpired: false,
  }
  await page.route('**/api/hostings/preflight', (route) =>
    route.fulfill({
      json: {
        items: [boundItem],
        keys: [
          {
            dsid: '1',
            label: 'a@example.test',
            userHex: '11111111',
            keyIds: [5],
            source: 'auto',
            current: true,
            updatedAt: '2026-10-25T10:00:00Z',
          },
          {
            dsid: '2',
            label: 'b@example.test',
            userHex: '22222222',
            keyIds: [5],
            source: 'imported',
            current: false,
            updatedAt: '2026-10-25T10:00:00Z',
          },
        ],
        currentAccountUserHex: '11111111',
      },
    }),
  )
  await page.route('**/api/hostings', async (route) => {
    if (route.request().method() === 'POST') {
      const hosted = {
        id: 'test-hosting',
        url: 'itms-services://localhost/?action=download-manifest&url=https%3A%2F%2F192.168.50.10%3A8443%2Fmanifests%2Ftest.plist',
        qrUrl:
          'itms-services://?action=download-manifest&url=https%3A%2F%2F192.168.50.10%3A8443%2Fmanifests%2Ftest.plist',
        count: 1,
        icon: '',
        targetDsid: '',
        targetAccount: 'a@example.test; 0x11111111',
        autoStop: true,
      }
      control.setHosting(hosted)
      return route.fulfill({ status: 201, json: hosted })
    }
    return route.fallback()
  })

  await page.goto('/downloads')
  await page.getByRole('checkbox', { name: 'Example App', exact: true }).click()
  await page.getByRole('button', { name: /^Установить/ }).click()

  const activeDialog = page.getByRole('dialog', {
    name: 'Приложения готовы',
    exact: true,
  })
  await expect(activeDialog).toBeVisible()
  await activeDialog.getByRole('button', { name: 'Целевой аккаунт Apple', exact: true }).click()
  await page
    .getByRole('dialog', { name: 'Целевой аккаунт Apple', exact: true })
    .getByRole('option', { name: /b@example\.test/ })
    .click()

  const prepareDialog = page.getByRole('dialog', { name: 'Подготовка к установке', exact: true })
  await prepareDialog.getByRole('button', { name: 'Всё равно установить', exact: true }).click()

  await expect(activeDialog).toBeVisible()
  await expect(
    activeDialog.getByRole('button', { name: 'Целевой аккаунт Apple', exact: true }),
  ).toContainText('a@example.test (0x11111111)')
})

test('acquiring a key that matches active bound hosting skips redundant replace request', async ({
  page,
}) => {
  const control = await fakeApi(page)
  const keys = [
    {
      dsid: '2',
      label: 'b@example.test',
      userHex: '22222222',
      keyIds: [5],
      source: 'imported',
      current: false,
      updatedAt: '2026-10-25T10:00:00Z',
    },
  ]
  const boundItem = {
    id: '01900000-0000-7000-8000-000000000001',
    name: 'Bound App',
    icon: '',
    productId: '',
    bundleName: '',
    canManage: true,
    fairPlay: 'bound',
    sinfUserHex: '11111111',
    accountHint: 'a@example.test; 0x11111111',
    canUnbind: false,
    signature: 'ok',
    codeSignStatus: 'apple_app_store',
    codeSignIntegrity: 'valid',
    hasProvisioningProfile: false,
    profileType: '',
    profileDeviceCount: 0,
    profileExpired: false,
    certExpired: false,
  }
  await page.route('**/api/hostings/preflight', (route) =>
    route.fulfill({
      json: {
        items: [boundItem],
        keys,
        currentAccountUserHex: '22222222',
      },
    }),
  )
  await page.route('**/api/drm-keys/one-time-login', (route) => {
    const acquired = {
      dsid: '1',
      label: 'a@example.test',
      userHex: '11111111',
      keyIds: [5],
      source: 'imported',
      current: false,
      updatedAt: '2026-10-25T10:05:00Z',
    }
    keys.push(acquired)
    return route.fulfill({ json: acquired })
  })
  let replaceCalls = 0
  await page.route('**/api/hostings', async (route) => {
    if (route.request().method() === 'POST') {
      const body = route.request().postDataJSON()
      if (body?.replaceId) replaceCalls++
      const hosted = {
        id: 'test-hosting',
        url: 'itms-services://localhost/?action=download-manifest&url=https%3A%2F%2F192.168.50.10%3A8443%2Fmanifests%2Ftest.plist',
        qrUrl:
          'itms-services://?action=download-manifest&url=https%3A%2F%2F192.168.50.10%3A8443%2Fmanifests%2Ftest.plist',
        count: 1,
        icon: '',
        targetDsid: '',
        targetAccount: 'a@example.test; 0x11111111',
        autoStop: true,
      }
      control.setHosting(hosted)
      return route.fulfill({ status: 201, json: hosted })
    }
    return route.fallback()
  })

  await page.goto('/downloads')
  await page.getByRole('checkbox', { name: 'Example App', exact: true }).click()
  await page.getByRole('button', { name: /^Установить/ }).click()

  const prepareDialog = page.getByRole('dialog', { name: 'Подготовка к установке', exact: true })
  await prepareDialog.getByRole('button', { name: 'Всё равно установить', exact: true }).click()

  const activeDialog = page.getByRole('dialog', {
    name: 'Приложения готовы',
    exact: true,
  })
  await expect(activeDialog).toBeVisible()
  await activeDialog.getByRole('button', { name: 'Целевой аккаунт Apple', exact: true }).click()
  await page
    .getByRole('dialog', { name: 'Целевой аккаунт Apple', exact: true })
    .getByRole('option', { name: 'Другой аккаунт', exact: true })
    .click()

  const drmDialog = page.getByRole('dialog', { name: 'DRM-ключ аккаунта', exact: true })
  await drmDialog.getByRole('textbox').first().fill('a@example.test')
  await drmDialog.locator('input[type="password"]').fill('secret123')
  await drmDialog.getByRole('button', { name: 'Получить ключ', exact: true }).click()

  await expect(activeDialog).toBeVisible()
  await expect(
    activeDialog.getByRole('button', { name: 'Целевой аккаунт Apple', exact: true }),
  ).toContainText('a@example.test (0x11111111)')
  expect(replaceCalls).toBe(0)
})

test('desktop QR hides on active one-time transfer, rotates on failure, and stays active for multi-use', async ({
  page,
}) => {
  await page.clock.install()
  const control = await fakeApi(page)
  const statuses = new Map<
    string,
    { stage: string; percent: number; skipped: number; autoStopped?: boolean }
  >()
  let defaultStatus = { stage: 'waiting', percent: 0, skipped: 0, autoStopped: false }
  const seenTraces: string[] = []
  await page.route('**/api/hostings/*/progress/*', (route) => {
    const trace = new URL(route.request().url()).pathname.split('/').at(-1)!
    seenTraces.push(trace)
    return route.fulfill({ json: statuses.get(trace) ?? defaultStatus })
  })

  // One-time hosting
  await page.goto('/downloads')
  await page.getByRole('checkbox', { name: 'Example App', exact: true }).click()
  await page.getByRole('button', { name: /^Установить/ }).click()
  const dialog = page.getByRole('dialog', { name: 'Приложения готовы' })
  const qr = dialog.getByRole('img', { name: 'QR-код для установки приложений', exact: true })
  const copy = dialog.getByRole('button', { name: 'скопировать ссылку', exact: true })
  const toggle = dialog.getByRole('switch', { name: 'Одноразовая раздача', exact: true })
  await expect(qr).toBeVisible()
  await expect(copy).toBeVisible()
  const firstTrace = seenTraces[0]!
  expect(firstTrace).toMatch(/^[a-z0-9]{7}$/)

  defaultStatus = { stage: 'manifest', percent: 0, skipped: 0, autoStopped: false }
  await page.clock.runFor(1_100)
  await expect(dialog.getByRole('status')).toHaveText('Загрузка манифеста…')
  await expect(qr).toHaveCount(0)
  await expect(copy).toHaveCount(0)
  await expect(toggle).toBeDisabled()

  defaultStatus = { stage: 'transferring', percent: 45, skipped: 0, autoStopped: false }
  await page.clock.runFor(1_100)
  await expect(qr).toHaveCount(0)
  await expect(copy).toHaveCount(0)

  // Warning restores QR & copy.
  defaultStatus = { stage: 'interrupted', percent: 45, skipped: 0, autoStopped: false }
  await page.clock.runFor(1_100)
  await expect(dialog.getByRole('alert')).toContainText('Скачивание прервалось')
  await expect(qr).toBeVisible()
  await expect(copy).toBeVisible()

  // Failure unlocks toggle, rotates QR trace, and preserves error banner while waiting.
  statuses.set(firstTrace, { stage: 'failed', percent: 0, skipped: 0, autoStopped: false })
  defaultStatus = { stage: 'waiting', percent: 0, skipped: 0, autoStopped: false }
  await page.clock.runFor(1_100)
  await expect(dialog.getByRole('alert')).toContainText('Не удалось передать манифест')
  await expect(qr).toBeVisible()
  await expect(toggle).toBeEnabled()
  await page.clock.runFor(1_100)
  await expect.poll(() => seenTraces.at(-1)).not.toBe(firstTrace)
  const rotatedTrace = seenTraces.at(-1)!
  await expect(dialog.getByRole('alert')).toContainText('Не удалось передать манифест')

  // Scanning the rotated QR starts transferring, hides QR again, and finishes with autoStopped.
  statuses.set(rotatedTrace, { stage: 'transferring', percent: 70, skipped: 0, autoStopped: false })
  await page.clock.runFor(1_100)
  await expect(dialog.getByRole('status')).toHaveText('Загрузка IPA-файлов (70%)…')
  await expect(dialog.getByRole('alert')).toHaveCount(0)
  await expect(qr).toHaveCount(0)
  await expect(copy).toHaveCount(0)

  statuses.set(rotatedTrace, { stage: 'complete', percent: 100, skipped: 0, autoStopped: true })
  await page.clock.runFor(1_100)
  const stopped = page.getByRole('dialog', { name: 'Файлы переданы', exact: true })
  await expect(stopped).toBeVisible()
  await expect(stopped.getByRole('status')).toHaveText('Все файлы переданы на устройство.')
  await expect(stopped).toContainText('экране "Домой" на устройстве.')
  await expect(stopped).not.toContainText('Браузер можно свернуть')
  await expect(
    stopped.getByRole('img', { name: 'QR-код для установки приложений', exact: true }),
  ).toHaveCount(0)
  await expect(
    stopped.getByRole('button', { name: 'скопировать ссылку', exact: true }),
  ).toHaveCount(0)

  // Multi-use hosting keeps QR & copy visible and active while transferring, and unlocks toggle on complete.
  await stopped.getByRole('button', { name: 'Закрыть', exact: true }).click()
  const multiHosting = {
    id: 'test-hosting-multi',
    url: 'itms-services://localhost/?action=download-manifest&url=https%3A%2F%2F192.168.50.10%3A8443%2Fmanifests%2Ftest.plist',
    qrUrl:
      'itms-services://?action=download-manifest&url=https%3A%2F%2F192.168.50.10%3A8443%2Fmanifests%2Ftest.plist',
    count: 1,
    icon: '',
    autoStop: false,
  }
  control.setHosting(multiHosting)
  await page.route('**/api/hostings', (route) =>
    route.request().method() === 'POST'
      ? route.fulfill({ status: 201, json: multiHosting })
      : route.fallback(),
  )
  await page.route('**/api/hostings/test-hosting-multi', (route) =>
    route.fulfill({ json: multiHosting }),
  )
  statuses.clear()
  defaultStatus = { stage: 'waiting', percent: 0, skipped: 0, autoStopped: false }
  await page.goto('/downloads')
  await page.getByRole('checkbox', { name: 'Example App', exact: true }).click()
  await page.getByRole('button', { name: /^Установить/ }).click()
  const multiDialog = page.getByRole('dialog', { name: 'Приложения готовы' })
  const multiQr = multiDialog.getByRole('img', {
    name: 'QR-код для установки приложений',
    exact: true,
  })
  const multiCopy = multiDialog.getByRole('button', { name: 'скопировать ссылку', exact: true })
  const multiToggle = multiDialog.getByRole('switch', {
    name: 'Одноразовая раздача',
    exact: true,
  })
  await expect(multiQr).toBeVisible()
  defaultStatus = { stage: 'transferring', percent: 35, skipped: 0, autoStopped: false }
  await page.clock.runFor(1_100)
  await expect(multiDialog.getByRole('status')).toHaveText('Загрузка IPA-файлов (35%)…')
  await expect(multiQr).toBeVisible()
  await expect(multiCopy).toBeEnabled()
  await expect(multiToggle).toBeDisabled()
  defaultStatus = { stage: 'complete', percent: 100, skipped: 0, autoStopped: false }
  await page.clock.runFor(1_100)
  await expect(multiToggle).toBeEnabled()
})

test.describe('short target account sheet on mobile', () => {
  test.use({
    viewport: { width: 390, height: 844 },
    hasTouch: true,
    isMobile: true,
  })
  test('fits short target account list without empty 50dvh space', async ({ page }) => {
    await fakeApi(page)
    await page.route('**/api/hostings/preflight', (route) =>
      route.fulfill({
        json: {
          items: [
            {
              id: '01900000-0000-7000-8000-000000000001',
              name: 'Example App',
              icon: '',
              productId: '',
              bundleName: '',
              canManage: true,
              fairPlay: 'portable',
              sinfUserHex: '',
              accountHint: '',
              canUnbind: false,
              signature: 'ok',
              codeSignStatus: 'apple_app_store',
              codeSignIntegrity: 'valid',
              hasProvisioningProfile: false,
              profileType: '',
              profileDeviceCount: 0,
              profileExpired: false,
              certExpired: false,
            },
          ],
          keys: [
            {
              dsid: '1',
              label: 'a@example.test',
              userHex: '11111111',
              keyIds: [5],
              source: 'auto',
              current: true,
              updatedAt: '2026-10-25T10:00:00Z',
            },
            {
              dsid: '2',
              label: 'b@example.test',
              userHex: '22222222',
              keyIds: [5],
              source: 'imported',
              current: false,
              updatedAt: '2026-10-25T10:00:00Z',
            },
          ],
          currentAccountUserHex: '11111111',
        },
      }),
    )
    await page.goto('/downloads')
    await page.getByRole('checkbox', { name: 'Example App', exact: true }).tap()
    await page.getByRole('button', { name: /^Установить/ }).tap()
    const activeDialog = page.getByRole('dialog', {
      name: 'Приложения готовы',
      exact: true,
    })
    await expect(activeDialog).toBeVisible()
    await activeDialog.getByRole('button', { name: 'Целевой аккаунт Apple', exact: true }).tap()
    const sheet = page.getByRole('dialog', { name: 'Целевой аккаунт Apple', exact: true })
    await expect(sheet).toHaveClass(/sheet-modal/)
    const bounds = await sheet.boundingBox()
    expect(bounds!.height).toBeLessThan(844 * 0.45)
  })
})
