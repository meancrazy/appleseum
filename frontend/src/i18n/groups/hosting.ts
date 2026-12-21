// Hosting: active hosting sessions and installation.
export const ru = {
  searchHostings: 'Поиск раздач',
  hostingOwner: 'Владелец',
  hostingStarted: 'Начало раздачи',
  noHostings: 'Активных раздач нет',
  viewHosting: 'Открыть раздачу',
  confirmStopHosting: 'Остановить раздачу?',
  confirmStopHostings: 'Остановить выбранные раздачи?',
  hostingMimicryListTitle: 'Выбранные приложения',
  hostingTitle: 'Приложения готовы',
  hostingSafariRequired: (publicMode: boolean) =>
    `Откройте эту страницу в Safari на iPhone/iPad${publicMode ? '' : ' в той же локальной сети'} и следуйте инструкциям установки.`,
  hostingCopyAlternative:
    'Можно также скопировать ссылку и вставить её в адресную строку Safari на устройстве.',
  hostingQrIntro: (publicMode: boolean) =>
    `Отсканируйте QR-код камерой iPhone/iPad${publicMode ? '' : ' в той же локальной сети'} и подтвердите установку.`,
  hostingQrAlt: 'QR-код для установки приложений',
  hostingQrCopyBefore: 'Либо можно ',
  hostingQrCopyAfter: ' и вставить её в адресную строку Safari на устройстве.',
  hostingCopyInline: 'скопировать ссылку',
  hostingLinkCopied: 'Ссылка скопирована',
  hostingText: 'Нажмите "Установить" и подтвердите установку в системном окне iOS.',
  copy: 'Скопировать ссылку',
  install: 'Установить',
  hostingPreparing: 'Подготовка…',
  deliveryVerificationBefore: 'Локальная установка на этом устройстве недоступна. Используйте ',
  deliveryVerificationLink: 'режим "два устройства"',
  deliveryVerificationAfter: '.',
  deliveryVerificationUrl:
    'https://github.com/hyperion-cs/appleseum/blob/main/README_RU.md#2.1.1-two-devices',
  installConfirm: 'Подтвердите установку в системном окне iOS.',
  installManifest: 'Загрузка манифеста…',
  installWaitingIpa: 'Манифест передан. Ожидаем начала скачивания.',
  installTransferring: (percent: number) => `Загрузка IPA-файлов (${percent}%)…`,
  installComplete: 'Все файлы переданы. Раздача остаётся активной.',
  installCompleteAutoStopped: 'Все файлы переданы на устройство.',
  installDevice: (device: string) => `Устройство: ${device}`,
  hostingStoppedTitle: 'Файлы переданы',
  hostingOneTime: 'Одноразовая раздача',
  hostingOneTimeHint: 'Завершится автоматически после передачи всех приложений.',
  installSkipped: (count: number) =>
    `Все запрошенные файлы переданы. Ещё ${count} шт. устройство не запросило — вероятно, они уже установлены.`,
  installNothingRequested:
    'Устройство не стало скачивать приложения — вероятно, они уже установлены.',
  installHomeScreen: (onIos: boolean): string =>
    onIos
      ? 'Завершение установки проверьте на экране "Домой". Браузер можно свернуть.'
      : 'Завершение установки проверьте на экране "Домой" на устройстве.',
  hostingFallbackBefore: 'Если установка не началась, можно попробовать ',
  hostingFallbackAfter: ' и вставить её в адресную строку Safari.',
  copied: 'Скопировано',
  stop: 'Остановить',
  stopHostingText: 'Передача приложений на устройства прекратится.',
  hostingPrepareTitle: 'Подготовка к установке',
  hostingTargetKey: 'Целевой аккаунт Apple',
  hostingTargetOtherAccount: 'Другой аккаунт',
  hostingTargetNone: 'Не выбран',
  hostingTargetCurrentNoKey: 'Текущий аккаунт; без DRM-ключа',
  hostingTargetFromFileNoKey: 'Из файла; без DRM-ключа',
  hostingReady: (count: number) =>
    count === 1
      ? 'Выбранное приложение готово к установке.'
      : `Все выбранные приложения (${count} шт.) готовы к установке.`,
  hostingReadyPartial: (ready: number, total: number) => {
    const readySingular = ready % 10 === 1 && ready % 100 !== 11
    const totalNoun = total % 10 === 1 && total % 100 !== 11 ? 'приложения' : 'приложений'
    return `${ready} из ${total} ${totalNoun} ${readySingular ? 'готово' : 'готовы'} к установке.`
  },
  hostingPortableNeedKey: 'Добавьте целевой аккаунт Apple, чтобы установить выбранные приложения.',
  hostingPortableNeedKeyForSelected:
    'Для отвязанных приложений нужен DRM-ключ выбранного аккаунта.',
  hostingIssuesHeading: (count: number) => `Не удастся установить: ${count} шт.`,
  hostingWarningsHeading: (count: number) => `Ограничения установки: ${count} шт.`,
  hostingIssueReason: 'Причина',
  hostingIssueMissingLicense: 'Нет лицензии FairPlay',
  hostingIssueForeignCanUnbind: (account: string) =>
    account ? `Другой аккаунт (${account}) — можно отвязать` : 'Другой аккаунт — можно отвязать',
  hostingIssueForeignNeedKey: (account: string) =>
    account
      ? `Привязано к аккаунту (${account}), для которого нет DRM-ключа — получить его можно в "Деталях" приложения`
      : 'Привязано к другому аккаунту, для которого нет DRM-ключа — получить его можно в "Деталях" приложения',
  hostingSigReasonUnsigned: 'Нет подписи кода',
  hostingSigReasonSelfSigned: 'Самоподписано / сторонний сертификат',
  hostingSigReasonInvalid: 'Подпись повреждена',
  hostingSigReasonDeveloper: 'Сертификат разработчика / Enterprise',
  hostingSigReasonEnterprise: 'Корпоративный сертификат (Enterprise — нужно доверие профилю)',
  hostingSigReasonAdHoc: 'Сборка Ad Hoc (только для устройств из профиля)',
  hostingSigReasonAdHocDevices: (count: number) =>
    `Сборка Ad Hoc (только для ${count} ${count % 10 === 1 && count % 100 !== 11 ? 'устройства' : 'устройств'} из профиля)`,
  hostingSigReasonDevelopment: 'Сборка для разработки (только для устройств из профиля)',
  hostingSigReasonDevelopmentDevices: (count: number) =>
    `Сборка для разработки (только для ${count} ${count % 10 === 1 && count % 100 !== 11 ? 'устройства' : 'устройств'} из профиля)`,
  hostingSigReasonAppStoreUpload: 'Сборка для App Store Connect — напрямую не установится',
  hostingSigReasonTestFlight: 'Бета-сборка TestFlight (только для тестовых устройств)',
  hostingSigReasonNoProfile: 'Нет профиля (provisioning profile) — не установится',
  hostingSigExpiredProfile: 'профиль истёк',
  hostingSigExpiredCert: 'сертификат истёк',
  hostingSigExpiredBoth: 'профиль и сертификат истекли',
  hostingSigReasonIntegrityExec: 'Нарушена целостность кода',
  hostingSigReasonIntegrityMeta: 'Нарушена целостность метаданных',
  hostingSigReasonIntegrityBoth: 'Нарушена целостность кода и метаданных',
  hostingSigReasonOther: 'Нет подписи App Store',
  hostingUnbindAll: (count: number) => `Отвязать (${count} шт.)`,
  hostingGetDrmKey: 'Добавить аккаунт Apple',
  hostAnyway: 'Всё равно установить',
  oneTimeDrmTitle: 'DRM-ключ аккаунта',
  oneTimeDrmTabLogin: 'Вход в Apple ID',
  oneTimeDrmTabImport: 'Добавить ключ вручную',
  oneTimeDrmLoginHint:
    'Вход здесь нужен только для получения DRM-ключа в связку — текущий аккаунт Appleseum останется прежним.',
  oneTimeDrmAccountHint: (hint: string) => `Ожидаемый аккаунт: ${hint}`,
  oneTimeDrmFetch: 'Получить ключ',
  oneTimeDrmVerify: 'Подтвердить код',
  oneTimeDrmAddConfirm: 'Добавить',
}

export const en: typeof ru = {
  searchHostings: 'Search hosting',
  hostingOwner: 'Owner',
  hostingStarted: 'Started',
  noHostings: 'No active hosting',
  viewHosting: 'View hosting',
  confirmStopHosting: 'Stop hosting?',
  confirmStopHostings: 'Stop selected hosting sessions?',
  hostingMimicryListTitle: 'Selected apps',
  hostingTitle: 'Apps are ready',
  hostingSafariRequired: (publicMode: boolean) =>
    `Open this page in Safari on your iPhone/iPad${publicMode ? '' : ' on the same local network'} and follow the installation instructions.`,
  hostingCopyAlternative:
    'Alternatively, copy the link and paste it into the Safari address bar on your device.',
  hostingQrIntro: (publicMode: boolean) =>
    `Scan the QR code with your iPhone/iPad camera${publicMode ? '' : ' on the same local network'} and confirm the installation.`,
  hostingQrAlt: 'QR code to install apps',
  hostingQrCopyBefore: 'Or you can ',
  hostingQrCopyAfter: ' and paste it into the Safari address bar on your device.',
  hostingCopyInline: 'copy the link',
  hostingLinkCopied: 'Link copied',
  hostingText: 'Tap Install, then confirm the installation in the iOS system prompt.',
  copy: 'Copy link',
  install: 'Install',
  hostingPreparing: 'Preparing…',
  deliveryVerificationBefore: 'Installation on this device is unavailable. Use ',
  deliveryVerificationLink: '"two devices" mode',
  deliveryVerificationAfter: '.',
  deliveryVerificationUrl:
    'https://github.com/hyperion-cs/appleseum/blob/main/README.md#2.1.1-two-devices',
  installConfirm: 'Confirm the installation in the iOS system prompt.',
  installManifest: 'Downloading the manifest…',
  installWaitingIpa: 'Manifest sent. Waiting for the download to start.',
  installTransferring: (percent: number) => `Downloading IPA files (${percent}%)…`,
  installComplete: 'All files have been sent. Hosting remains active.',
  installCompleteAutoStopped: 'All files have been sent to your device.',
  installDevice: (device: string) => `Device: ${device}`,
  hostingStoppedTitle: 'Files sent',
  hostingOneTime: 'One-time hosting',
  hostingOneTimeHint: 'Ends automatically after all apps are sent.',
  installSkipped: (count: number) =>
    `All requested files have been sent. The device did not request ${count} more ${count === 1 ? 'app' : 'apps'}, probably because ${count === 1 ? 'it is' : 'they are'} already installed.`,
  installNothingRequested:
    'The device did not download the apps, probably because they are already installed.',
  installHomeScreen: (onIos: boolean) =>
    onIos
      ? 'Check that installation has finished on your Home Screen. You can leave the browser in the background.'
      : 'Check that installation has finished on your device Home Screen.',
  hostingFallbackBefore: 'If installation did not start, you can try to ',
  hostingFallbackAfter: ' and paste it into the Safari address bar.',
  copied: 'Copied',
  stop: 'Stop',
  stopHostingText: 'App delivery to devices will stop.',
  hostingPrepareTitle: 'Prepare for installation',
  hostingTargetKey: 'Target Apple account',
  hostingTargetOtherAccount: 'Another account',
  hostingTargetNone: 'Not selected',
  hostingTargetCurrentNoKey: 'Current account; no DRM key',
  hostingTargetFromFileNoKey: 'From file; no DRM key',
  hostingReady: (count: number) =>
    count === 1
      ? 'The selected app is ready to install.'
      : `All ${count} selected apps are ready to install.`,
  hostingReadyPartial: (ready: number, total: number) =>
    ready === 1
      ? `1 of ${total} apps is ready to install.`
      : `${ready} of ${total} apps are ready to install.`,
  hostingPortableNeedKey: 'Add a target Apple account to install the selected apps.',
  hostingPortableNeedKeyForSelected: 'Unbound apps require a DRM key for the selected account.',
  hostingIssuesHeading: (count: number) => `Cannot be installed: ${count}`,
  hostingWarningsHeading: (count: number) => `Installation restrictions: ${count}`,
  hostingIssueReason: 'Reason',
  hostingIssueMissingLicense: 'Missing FairPlay license',
  hostingIssueForeignCanUnbind: (account: string) =>
    account ? `Another account (${account}) — can be unbound` : 'Another account — can be unbound',
  hostingIssueForeignNeedKey: (account: string) =>
    account
      ? `Bound to account (${account}) whose DRM key is missing — you can get it in app Details`
      : 'Bound to another account whose DRM key is missing — you can get it in app Details',
  hostingSigReasonUnsigned: 'Unsigned',
  hostingSigReasonSelfSigned: 'Self-signed / third-party certificate',
  hostingSigReasonInvalid: 'Invalid signature',
  hostingSigReasonDeveloper: 'Developer / Enterprise certificate',
  hostingSigReasonEnterprise: 'Enterprise certificate (requires trusting profile)',
  hostingSigReasonAdHoc: 'Ad Hoc build (provisioned devices only)',
  hostingSigReasonAdHocDevices: (count: number) =>
    `Ad Hoc build (${count} provisioned ${count === 1 ? 'device' : 'devices'} only)`,
  hostingSigReasonDevelopment: 'Development build (provisioned devices only)',
  hostingSigReasonDevelopmentDevices: (count: number) =>
    `Development build (${count} provisioned ${count === 1 ? 'device' : 'devices'} only)`,
  hostingSigReasonAppStoreUpload: 'App Store Connect upload build — cannot be installed directly',
  hostingSigReasonTestFlight: 'TestFlight beta build (test devices only)',
  hostingSigReasonNoProfile: 'Missing provisioning profile — will not install',
  hostingSigExpiredProfile: 'profile expired',
  hostingSigExpiredCert: 'certificate expired',
  hostingSigExpiredBoth: 'profile and certificate expired',
  hostingSigReasonIntegrityExec: 'Broken executable integrity',
  hostingSigReasonIntegrityMeta: 'Broken metadata integrity',
  hostingSigReasonIntegrityBoth: 'Broken executable and metadata integrity',
  hostingSigReasonOther: 'No App Store signature',
  hostingUnbindAll: (count: number) => `Unbind (${count})`,
  hostingGetDrmKey: 'Add Apple account',
  hostAnyway: 'Install anyway',
  oneTimeDrmTitle: 'Account DRM key',
  oneTimeDrmTabLogin: 'Sign in with Apple ID',
  oneTimeDrmTabImport: 'Add key manually',
  oneTimeDrmLoginHint:
    'Signing in here is only used to fetch the account’s DRM key into the keyring — your current Appleseum account stays unchanged.',
  oneTimeDrmAccountHint: (hint: string) => `Expected account: ${hint}`,
  oneTimeDrmFetch: 'Fetch DRM key',
  oneTimeDrmVerify: 'Submit code',
  oneTimeDrmAddConfirm: 'Add',
}
