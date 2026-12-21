import { test, expect, fakeApi } from './fixtures.ts'
import type { DrmAccountStatus } from '../src/api/types.ts'

for (const width of [390, 1_280]) {
  test(`profile shows DRM key status and retries after freeing a slot at ${width}px`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 844 })
    await fakeApi(page)

    let drm: DrmAccountStatus = {
      status: 'limit_reached',
      error: 'drm_slot_limit',
      userHex: '',
      keyIds: [],
      updatedAt: '',
    }
    let retries = 0

    await page.route('**/api/profile', (route) =>
      route.fulfill({
        json: {
          catalogApps: 2,
          delistedApps: 1,
          signedInAt: '',
          passwordSaved: true,
          drm,
        },
      }),
    )
    await page.route('**/api/drm-keys/retry', async (route) => {
      retries++
      drm = {
        status: 'ready',
        error: '',
        userHex: '12345678',
        keyIds: [5],
        updatedAt: '2026-10-25T10:05:00Z',
      }
      await route.fulfill({ status: 202 })
    })

    await page.goto('/profile')
    await expect(page.getByText('Не получен: занято 5 / 5 слотов', { exact: true })).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)

    await page.getByRole('button', { name: 'Получить', exact: true }).click()
    await expect.poll(() => retries).toBe(1)
    await expect(page.getByText('Получен', { exact: true })).toBeVisible()
  })

  test(`settings DRM keyring supports import, export without base64 jargon, and delete at ${width}px`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 900 })
    await fakeApi(page, true, false, false, true)
    await page.goto('/settings')

    await expect(
      page.getByRole('heading', { name: 'Связка DRM-ключей', exact: true }),
    ).toBeVisible()
    await expect(page.locator('.drm-table').getByText('Текущий', { exact: true })).toBeVisible()
    await expect(
      page
        .locator('.drm-table tbody')
        .getByText(width < 600 ? 'DSID: 12345 (0x12345678)' : '12345', { exact: true }),
    ).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)

    const secondToken = Buffer.from(
      JSON.stringify({
        v: 1,
        dsid: '99887766',
        user: 'aabbccdd',
        keys: [{ id: 42, key: '00112233445566778899aabbccddeeff' }],
        label: 'second@example.test',
      }),
    ).toString('base64')

    await page.getByRole('button', { name: 'Добавить ключ', exact: true }).click()
    const importDialog = page.getByRole('dialog', { name: 'Добавить DRM-ключ', exact: true })
    await expect(importDialog).toBeVisible()
    await importDialog.getByRole('button', { name: 'Добавить ключ вручную', exact: true }).click()
    expect((await importDialog.innerText()).toLowerCase()).not.toContain('base64')
    await importDialog
      .getByLabel('Метка аккаунта (необязательно)', { exact: true })
      .fill('Second Account')
    await importDialog.getByLabel('Содержимое ключа', { exact: true }).fill(secondToken)
    await importDialog.getByRole('button', { name: 'Добавить', exact: true }).click()
    await expect(importDialog).toHaveCount(0)
    await expect(page.getByText('Second Account', { exact: true })).toBeVisible()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)

    const secondRow = page.locator('.drm-table tbody tr').filter({ hasText: '99887766' })
    await secondRow.getByRole('checkbox').click()
    if (width < 600) {
      await page.locator('.drm-panel').getByRole('button', { name: 'Ещё', exact: true }).click()
      await page
        .getByRole('dialog', { name: 'Ещё', exact: true })
        .getByRole('button', { name: 'Экспорт', exact: true })
        .click()
    } else {
      await page.locator('.drm-panel').getByRole('button', { name: 'Экспорт', exact: true }).click()
    }
    const exportDialog = page.getByRole('dialog', { name: 'Экспортировать DRM-ключ', exact: true })
    await expect(
      exportDialog.getByRole('button', { name: 'Скопировать', exact: true }),
    ).toBeVisible()
    await expect(
      exportDialog.getByRole('button', { name: 'Скачать файл', exact: true }),
    ).toBeVisible()
    expect((await exportDialog.innerText()).toLowerCase()).not.toContain('base64')
    await exportDialog.getByRole('button', { name: 'Закрыть', exact: true }).click()
    await expect(exportDialog).toHaveCount(0)

    await page.locator('.drm-panel').getByRole('button', { name: 'Удалить', exact: true }).click()
    const delDialog = page.getByRole('dialog', { name: 'Удалить DRM-ключ?', exact: true })
    await delDialog.getByRole('button', { name: 'Удалить', exact: true }).click()
    await expect(delDialog).toHaveCount(0)
    await expect(page.getByText('Second Account', { exact: true })).toHaveCount(0)

    // Auto-import from a JSON file keeps the optional label and avoids populating the textarea.
    await page.getByRole('button', { name: 'Добавить ключ', exact: true }).click()
    const fileDialog = page.getByRole('dialog', { name: 'Добавить DRM-ключ', exact: true })
    await fileDialog.getByRole('button', { name: 'Добавить ключ вручную', exact: true }).click()
    const fileInput = fileDialog.locator('input[type="file"]')
    const textarea = fileDialog.getByLabel('Содержимое ключа', { exact: true })
    await fileInput.setInputFiles({
      name: 'empty.json',
      mimeType: 'application/json',
      buffer: Buffer.from('   '),
    })
    await expect(fileDialog.getByRole('alert')).toBeVisible()
    await expect(textarea).toHaveValue('')

    await fileDialog.getByLabel('Метка аккаунта (необязательно)', { exact: true }).fill('File Key')
    await fileInput.setInputFiles({
      name: 'drm-key.json',
      mimeType: 'application/json',
      buffer: Buffer.from(
        JSON.stringify({
          v: 1,
          dsid: '55443322',
          user: '11223344',
          keys: [{ id: 7, key: 'ffeeddccbbaa99887766554433221100' }],
          label: 'ignored@example.test',
        }),
      ),
    })
    await expect(fileDialog).toHaveCount(0)
    await expect(page.getByText('File Key', { exact: true })).toBeVisible()
  })
}

test('package details dialog displays live DRM verification result on priv box', async ({
  page,
}) => {
  await fakeApi(page)
  await page.route('**/api/library/details/*', (route) =>
    route.fulfill({
      json: {
        id: '01900000-0000-7000-8000-000000000001',
        appId: '1001',
        name: 'Example App',
        bundle: 'com.example.app',
        developer: 'Example Developer',
        developerUrl: 'https://apps.apple.com/developer/id123456',
        version: '1.0',
        minimumOs: '16.0',
        size: 1_234_567,
        createdAt: '2026-10-25T10:00:00Z',
        canManage: false,
        codeSign: {
          status: 'apple_app_store',
          integrity: 'valid',
          signature: 'ok',
          signer: 'Apple iPhone OS Application Signing',
          issuer: 'Apple iPhone Certification Authority',
          teamId: 'TEAM123456',
          identifier: 'com.example.app',
          hasCodeResources: true,
          hasProvisioningProfile: false,
          profileType: '',
          profileDeviceCount: 0,
          profileExpiresAt: '',
          profileExpired: false,
          certExpiresAt: '',
          certExpired: false,
          hasPreEncryptHashes: true,
        },
        fairPlay: {
          encrypted: true,
          sinf: 'bound',
          recipe: 'absent',
          canUnbind: true,
          canBindCurrentAccount: true,
          canBindAnyAccount: true,
          metadata: 'catalog',
          privacy: 'sinf_traces',
          accountHint: 'fixture@example.test; 0x12345678',
          portableManifest: 'absent',
          portableRecipeCount: 0,
          portableVerify: '',
          manifestSinfPaths: ['Payload/Example.app/SC_Info/Example.sinf'],
          manifestReplicationCount: 0,
        },
        sinfs: [
          {
            path: 'Payload/Example.app/SC_Info/Example.sinf',
            size: 1_032,
            format: 'apph',
            scheme: 'itun',
            userHex: '12345678',
            keyId: 5,
            ivivHex: '00112233445566778899aabbccddeeff',
            name: 'fixture@example.test',
            righ: [],
            privSize: 440,
            privSha256: '0123456789abcdef',
            signSize: 128,
            signZero: false,
            signSha256: 'fedcba9876543210',
            synthetic: false,
            itemMatch: true,
            vendorMatch: true,
            keyMatched: true,
            privVerified: true,
            machoVerify: 'verified',
            userCurrent: true,
            userInKeyring: true,
            userLabel: 'fixture@example.test',
          },
        ],
      },
    }),
  )
  await page.goto('/downloads')
  await page
    .locator('.downloads-table')
    .getByRole('checkbox', { name: 'Example App', exact: true })
    .click()
  await page.getByRole('button', { name: 'Детали', exact: true }).click()
  const dialog = page.getByRole('dialog', { name: 'Детали приложения', exact: true })
  await dialog.getByRole('button', { name: /Анализатор SINF/ }).click()
  await expect(dialog.getByText('проверено DRM-ключом', { exact: false })).toBeVisible()
})

for (const width of [390, 1_280]) {
  test(`hosting prepare shows current keyless account for matching bound app at ${width}px`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 844 })
    await fakeApi(page)
    await page.route('**/api/hostings/preflight', (route) =>
      route.fulfill({
        json: {
          items: [
            {
              id: '01900000-0000-7000-8000-000000000001',
              name: 'Example App',
              icon: '',
              canManage: true,
              fairPlay: 'bound',
              sinfUserHex: '12345678',
              accountHint: 'example@example.test; 0x12345678',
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
          keys: [],
          currentAccountUserHex: '12345678',
        },
      }),
    )
    let sentTargetDsid: string | undefined
    await page.route('**/api/hostings', async (route) => {
      if (route.request().method() === 'POST') {
        const body = route.request().postDataJSON() as { targetDsid?: string }
        sentTargetDsid = body.targetDsid
      }
      await route.fallback()
    })

    await page.goto('/downloads')
    await page
      .locator('.downloads-table')
      .getByRole('checkbox', { name: 'Example App', exact: true })
      .click()
    await page
      .locator('.toolbar .actions')
      .getByRole('button', { name: /Установить/ })
      .click()

    const dialog = page.getByRole('dialog', {
      name: 'Приложения готовы',
      exact: true,
    })
    await expect(dialog).toBeVisible()
    await expect.poll(() => sentTargetDsid).toBe('')
    const trigger = dialog.getByRole('button', { name: 'Целевой аккаунт Apple', exact: true })
    await expect(trigger).toBeVisible()
    await expect(trigger).toContainText('example@example.test (0x12345678)')
    await expect(trigger).toContainText('Текущий аккаунт; без DRM-ключа')

    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
    const dialogBox = await dialog.boundingBox()
    const triggerBox = await trigger.boundingBox()
    expect(dialogBox).not.toBeNull()
    expect(triggerBox).not.toBeNull()
    expect(triggerBox!.x + triggerBox!.width).toBeLessThanOrEqual(
      dialogBox!.x + dialogBox!.width + 1,
    )
  })

  test(`hosting prepare proposes sinf accounts and switches between two bound apps at ${width}px`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 844 })
    await fakeApi(page)
    await page.route('**/api/hostings/preflight', (route) =>
      route.fulfill({
        json: {
          items: [
            {
              id: '01900000-0000-7000-8000-000000000001',
              name: 'Alpha App',
              icon: '',
              canManage: true,
              fairPlay: 'bound',
              sinfUserHex: 'aaaaaaaa',
              accountHint: 'very.long.account.name.alpha@example.test; Alpha Owner; 0xaaaaaaaa',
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
            {
              id: '01900000-0000-7000-8000-000000000002',
              name: 'Beta App',
              icon: '',
              canManage: true,
              fairPlay: 'bound',
              sinfUserHex: 'bbbbbbbb',
              accountHint: 'beta@example.test; 0xbbbbbbbb',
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
          keys: [],
          currentAccountUserHex: '',
        },
      }),
    )

    await page.goto('/downloads')
    await page
      .locator('.downloads-table')
      .getByRole('checkbox', { name: 'Example App', exact: true })
      .click()
    await page
      .locator('.toolbar .actions')
      .getByRole('button', { name: /Установить/ })
      .click()

    const dialog = page.getByRole('dialog', { name: 'Подготовка к установке', exact: true })
    await expect(dialog).toBeVisible()
    const trigger = dialog.getByRole('button', { name: 'Целевой аккаунт Apple', exact: true })
    await expect(trigger).toContainText('very.long.account.name.alpha@example.test (0xaaaaaaaa)')
    await expect(trigger).toContainText('Из файла; без DRM-ключа')
    await expect(
      dialog.getByText('1 из 2 приложений готово к установке.', { exact: true }),
    ).toBeVisible()
    await expect(dialog.locator('.prepare-table')).toContainText('Beta App')
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)

    await trigger.click()
    const picker = page.getByRole('dialog', { name: 'Целевой аккаунт Apple', exact: true })
    await expect(picker).toBeVisible()
    const pickerBox = await picker.boundingBox()
    expect(pickerBox).not.toBeNull()
    expect(pickerBox!.x + pickerBox!.width).toBeLessThanOrEqual(width + 1)
    await picker.getByRole('option', { name: /beta@example\.test/ }).click()

    await expect(trigger).toContainText('beta@example.test (0xbbbbbbbb)')
    await expect(dialog.locator('.prepare-table')).toContainText('Alpha App')
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  })

  test(`hosting prepare shows target selector and blocks portable hosting without matching DRM key at ${width}px`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 844 })
    await fakeApi(page)
    let currentAccountUserHex = ''
    await page.route('**/api/hostings/preflight', (route) =>
      route.fulfill({
        json: {
          items: [
            {
              id: '01900000-0000-7000-8000-000000000001',
              name: 'Portable App',
              icon: '',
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
          keys: [],
          currentAccountUserHex,
        },
      }),
    )

    await page.goto('/downloads')
    await page
      .locator('.downloads-table')
      .getByRole('checkbox', { name: 'Example App', exact: true })
      .click()
    await page
      .locator('.toolbar .actions')
      .getByRole('button', { name: /Установить/ })
      .click()

    const dialog = page.getByRole('dialog', { name: 'Подготовка к установке', exact: true })
    const trigger = dialog.getByRole('button', { name: 'Целевой аккаунт Apple', exact: true })
    await expect(trigger).toBeVisible()
    await expect(trigger).toContainText('Не выбран')
    await expect(
      dialog.getByText(
        'Добавьте целевой аккаунт Apple, чтобы установить выбранные приложения на iPhone.',
        {
          exact: true,
        },
      ),
    ).toBeVisible()
    await expect(dialog.getByRole('button', { name: 'Установить', exact: true })).toBeDisabled()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)

    await dialog.getByRole('button', { name: 'Отмена', exact: true }).click()
    await expect(dialog).toHaveCount(0)

    currentAccountUserHex = '12345678'
    await page
      .locator('.toolbar .actions')
      .getByRole('button', { name: /Установить/ })
      .click()
    await expect(trigger).toContainText('example@example.test (0x12345678)')
    await expect(trigger).toContainText('Текущий аккаунт; без DRM-ключа')
    await expect(
      dialog.getByText('Для отвязанных приложений нужен DRM-ключ выбранного аккаунта.', {
        exact: true,
      }),
    ).toBeVisible()
    await expect(dialog.getByRole('button', { name: 'Установить', exact: true })).toBeDisabled()
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)
  })
}

for (const width of [375, 1_280]) {
  test(`export warns before downloading mixed open and DRM-bound apps at ${width}px`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 844 })
    await fakeApi(page)
    await page.route('**/api/hostings/preflight', (route) =>
      route.fulfill({
        json: {
          items: [
            {
              id: '01900000-0000-7000-8000-000000000001',
              name: 'Open App',
              icon: '',
              canManage: true,
              fairPlay: 'open',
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
            {
              id: '01900000-0000-7000-8000-000000000002',
              name: 'Bound App',
              icon: '',
              canManage: true,
              fairPlay: 'bound',
              sinfUserHex: 'bbbbbbbb',
              accountHint: 'other@example.test',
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
          keys: [],
          currentAccountUserHex: '',
        },
      }),
    )
    const exportRequests: Array<{ mode?: string; targetDsid?: string }> = []
    await page.route('**/api/library/export', (route) => {
      exportRequests.push(route.request().postDataJSON() as { mode?: string; targetDsid?: string })
      return route.fulfill({ status: 201, json: { url: '/api/library/exports/1' } })
    })

    await page.goto('/downloads')
    await page
      .locator('.downloads-table')
      .getByRole('checkbox', { name: 'Example App', exact: true })
      .click()
    await page.getByRole('button', { name: 'Ещё', exact: true }).click()
    await page.getByRole('button', { name: 'Экспорт .ipa', exact: true }).click()

    expect(exportRequests).toHaveLength(0)
    const dialog = page.getByRole('dialog', { name: 'Экспорт файлов', exact: true })
    await expect(dialog).toBeVisible()
    await expect(dialog.getByRole('button', { name: 'Переносимый', exact: true })).toHaveCount(0)
    await expect(dialog).toContainText('Bound App')
    await expect(dialog).toContainText('other@example.test')
    await expect(
      dialog.getByRole('button', { name: 'Получить DRM-ключ', exact: true }),
    ).toHaveCount(0)
    await expect(dialog).toContainText('Деталях')
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)

    await dialog.getByRole('button', { name: 'Скачать как есть', exact: true }).click()
    await expect.poll(() => exportRequests.length).toBe(1)
    expect(exportRequests[0]?.mode).toBe('portable')
    await expect(dialog).toHaveCount(0)
  })

  test(`export shows both mode selector and bound warning for portable and bound apps at ${width}px`, async ({
    page,
  }) => {
    await page.setViewportSize({ width, height: 844 })
    await fakeApi(page)
    await page.route('**/api/hostings/preflight', (route) =>
      route.fulfill({
        json: {
          items: [
            {
              id: '01900000-0000-7000-8000-000000000001',
              name: 'Portable App',
              icon: '',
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
            {
              id: '01900000-0000-7000-8000-000000000002',
              name: 'Bound App',
              icon: '',
              canManage: true,
              fairPlay: 'bound',
              sinfUserHex: 'bbbbbbbb',
              accountHint: 'other@example.test',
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
              dsid: '1001',
              label: 'alpha@example.test',
              userHex: 'aaaaaaaa',
              keyIds: [1],
              current: true,
              source: 'imported',
              updatedAt: '2026-10-20T10:00:00Z',
            },
          ],
          currentAccountUserHex: 'aaaaaaaa',
        },
      }),
    )
    const exportRequests: Array<{ mode?: string; targetDsid?: string }> = []
    await page.route('**/api/library/export', (route) => {
      exportRequests.push(route.request().postDataJSON() as { mode?: string; targetDsid?: string })
      return route.fulfill({ status: 201, json: { url: '/api/library/exports/1' } })
    })

    await page.goto('/downloads')
    await page
      .locator('.downloads-table')
      .getByRole('checkbox', { name: 'Example App', exact: true })
      .click()
    await page.getByRole('button', { name: 'Ещё', exact: true }).click()
    await page.getByRole('button', { name: 'Экспорт .ipa', exact: true }).click()

    const dialog = page.getByRole('dialog', { name: 'Режим экспорта', exact: true })
    await expect(dialog).toBeVisible()
    await expect(dialog.getByRole('button', { name: 'Переносимый', exact: true })).toBeVisible()
    await expect(
      dialog.getByRole('button', { name: 'Под один аккаунт', exact: true }),
    ).toBeVisible()
    await expect(dialog.locator('.export-table')).toContainText('Bound App')
    await expect(
      dialog.getByRole('button', { name: 'Скачать как есть', exact: true }),
    ).toBeVisible()

    await dialog.getByRole('button', { name: 'Под один аккаунт', exact: true }).click()
    await expect(dialog.locator('.export-table')).toContainText(
      'Привязано к другому аккаунту (other@example.test) — останется с исходной привязкой',
    )
    expect(await page.evaluate(() => document.documentElement.scrollWidth <= innerWidth)).toBe(true)

    await dialog.getByRole('button', { name: 'Скачать как есть', exact: true }).click()
    await expect.poll(() => exportRequests.length).toBe(1)
    expect(exportRequests[0]?.mode).toBe('account')
    expect(exportRequests[0]?.targetDsid).toBe('1001')
    await expect(dialog).toHaveCount(0)
  })
}
