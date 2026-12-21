<p align="center">
  <img src="../../packaging/zond.svg" alt="Логотип Zond" width="96" height="96" />
</p>

<h1 align="center">Zond</h1>

<p align="center">
  <strong>Локальный настольный клиент для REST и unary gRPC API.</strong><br />
  Создан на Go, <a href="https://wails.io/">Wails v3</a> и веб-интерфейсе без внешних зависимостей — без облачных аккаунтов и телеметрии.
</p>

<p align="center">
  <a href="../../README.md">English</a> · <strong>Русский</strong>
</p>

<p align="center">
  <a href="#о-проекте">О проекте</a> ·
  <a href="#основные-возможности">Возможности</a> ·
  <a href="#установка">Установка</a> ·
  <a href="#горячие-клавиши">Горячие клавиши</a> ·
  <a href="#данные-и-журналы">Данные и журналы</a> ·
  <a href="#безопасность">Безопасность</a> ·
  <a href="#лицензия">Лицензия</a>
</p>

---

## О проекте

**Zond** — компактное локальное настольное приложение для изучения, тестирования и отладки **REST** и **unary gRPC** сервисов.

Workspaces, коллекции и окружения хранятся прямо на диске в обычных версионированных JSON-файлах — их удобно хранить и делиться ими через Git. При этом секреты остаются исключительно в системном хранилище ключей ОС и никогда не попадают в файлы workspace или экспорт.

Zond создан для повседневной работы с API, где контракты регулярно меняются, окружения требуют строгих границ безопасности, а вам нужен быстрый нативный клиент без обязательной регистрации, облачной синхронизации и лишних зависимостей в рантайме.

## Основные возможности

- **REST и unary gRPC в одном workspace**
  - Отправка HTTP-запросов (`JSON`, `form-urlencoded`, `multipart/form-data`, raw, binary) и unary gRPC вызовов через `dynamicpb` и `protojson` (с поддержкой `int64`, `bytes`, `enum`, `Timestamp`, `Any`, initial metadata, trailers и `google.rpc.Status` details).
- **Импорт контрактов и умное слияние**
  - Импорт локальных `.proto` файлов и папок (с корнями импортов и встроенными `google/api` и `google/rpc`), gRPC Server Reflection (`v1` с fallback на `v1alpha`, передачей TLS и metadata), а также Swagger 2.0 и OpenAPI 3.0/3.1 (JSON/YAML, из файла или по URL с `ETag` / `If-Modified-Since`).
  - Умное слияние сохраняет все пользовательские варианты запросов, помечает затронутые варианты статусом «требует проверки» (с кнопкой **Отправить всё равно») и архивирует исчезнувшие операции с возможностью перепривязки.
- **Окружения, авторизация и секреты в хранилище ОС**
  - Произвольные окружения в рамках workspace (`dev`, `stage`, `qa` и др.) с однопроходной подстановкой переменных `{{var}}`.
  - Хранение секретов в **macOS Keychain**, **Linux Secret Service** или **Windows Credential Manager** (`go-keyring`) с fallback в память сессии — секреты никогда не пишутся в JSON workspace, экспорт, черновики, кеш или журналы.
  - Ручная Bearer-авторизация и автоматический вход через HTTP с извлечением значений по RFC 6901 JSON Pointer и дедупликацией через `singleflight`.
- **Строгий контроль сети и TLS**
  - Доверенные получатели секретов для каждого окружения с connect-time проверкой IP (блокировка link-local / cloud metadata диапазонов и DNS rebinding).
  - Гибкие TLS-профили: системный CA, внутренний PEM CA, mTLS, plaintext на loopback и явный режим insecure с предупреждением.
  - Поддержка HTTP(S)-прокси (включая gRPC `CONNECT` tunnel), отсутствие автоматических HTTP-редиректов и автоматического понижения TLS.
- **Совместимость с Git и безопасный переносимый экспорт**
  - По умолчанию workspaces сохраняются в `~/.zond` (или в любую выбранную папку) в версионированном JSON без секретов и абсолютных путей.
  - Переносимый JSON-экспорт включает очищенный `FileDescriptorSet` и никогда не экспортирует секреты, локальные привязки файлов, прокси, доверенные хосты и настройки insecure TLS.
- **Лёгкий нативный интерфейс**
  - Нативная оболочка на Go + Wails v3 со встроенным UI без сторонних npm-пакетов, светлой/тёмной/системной темой, палитрой команд и локализацией на английском и русском языках.

## Установка

Zond поддерживает **macOS 13+**, **Linux** (Ubuntu 24.04+ / Debian 13+ или совместимые дистрибутивы с GTK4 и WebKitGTK 6.0) и **Windows 10/11** (с Microsoft Edge WebView2 Runtime).

### Готовые сборки

Скачайте сборку для вашей платформы на странице [GitHub Releases](https://github.com/pparshin/zond/releases):

#### macOS (13+, Universal `arm64` / `amd64`)

**Вариант А — Homebrew (после публикации tap-репозитория):**

```bash
brew install --cask pparshin/tap/zond
```

**Вариант Б — установщик `.dmg` (рекомендуется при ручной загрузке):**

1. Скачайте `Zond-<version>-darwin.dmg` и откройте образ.
2. Перетащите `Zond.app` в папку `Applications`.

*(В каждый релиз также прикладывается архив `Zond-<version>-darwin.zip`.)*

> **Примечание (ad-hoc сборка без сертификата Developer ID):** при первом запуске скачанной неподписанной сборки macOS Gatekeeper может заблокировать приложение. Откройте **Системные настройки → Конфиденциальность и безопасность** и разрешите запуск `Zond.app`, либо снимите атрибут карантина командой:
>
> ```bash
> xattr -dr com.apple.quarantine /Applications/Zond.app
> ```

#### Linux — Debian / Ubuntu (`.deb`)

```bash
sudo apt install ./zond_<version>_amd64.deb
```

#### Linux — Архив (`.tar.gz`)

Убедитесь, что в системе установлены `libgtk-4-1` и `libwebkitgtk-6.0-4`, затем распакуйте архив и запустите приложение:

```bash
tar -xzf zond-<version>-linux-amd64.tar.gz
cd zond-<version>-linux-amd64
./zond
```

#### Windows (10/11, `amd64`)

1. Скачайте `zond-<version>-windows-amd64.zip` и распакуйте архив.
2. Запустите `zond.exe` (требуется [Microsoft Edge WebView2 Runtime](https://developer.microsoft.com/en-us/microsoft-edge/webview2/), предустановлен в Windows 11 и актуальной Windows 10).

### Сборка из исходников

#### Требования

- **Go 1.27+** (в соответствии с `go.mod`; `CGO_ENABLED=1` на macOS/Linux, `CGO_ENABLED=0` на Windows)
- **macOS 13+**: Xcode Command Line Tools (`xcode-select --install`)
- **Linux (Ubuntu 24.04+ / Debian 13+)**:
  ```bash
  sudo apt update && sudo apt install -y libgtk-4-dev libwebkitgtk-6.0-dev pkg-config
  ```
  *(Для сборки `.deb`-пакетов дополнительно установите `dpkg-dev`.)*
- **Windows 10/11**: Microsoft Edge WebView2 Runtime (опционально `go-winres` для встраивания иконки `.ico` и метаданных версии в `zond.exe`)

#### Сборка и запуск

```bash
git clone https://github.com/pparshin/zond.git
cd zond

# Обычная сборка
make build

# Релизная сборка с уменьшением размера (-trimpath)
make build-release

# Запуск
./bin/zond
```

#### Упаковка

```bash
# macOS Zond.app + .zip + .dmg (укажите UNIVERSAL=1 для сборки под arm64 + amd64)
./packaging/macos/build_app.sh

# Linux .deb и .tar.gz
./packaging/linux/build_deb.sh
./packaging/linux/build_tarball.sh

# Windows .zip (поддерживает кросс-сборку с macOS/Linux, либо build_zip.ps1 на Windows)
./packaging/windows/build_zip.sh
```

#### Тесты и линтер

```bash
make test   # Тесты с -race -count=1
make lint   # Проверка golangci-lint
make check  # Форматирование, линтер и тесты
```

## Горячие клавиши

| Действие | macOS | Linux / Windows |
| --- | --- | --- |
| Отправить запрос | `⌘ + Enter` | `Ctrl + Enter` |
| Сохранить запрос или вариант | `⌘ + S` | `Ctrl + S` |
| Открыть палитру команд | `⌘ + K` | `Ctrl + K` |
| Поиск по ответу | `⌘ + F` | `Ctrl + F` |
| Скрыть / показать боковую панель | `⌘ + B` | `Ctrl + B` |
| Скрыть / показать панель ответа | `⌘ + J` | `Ctrl + J` |
| Открыть настройки | `⌘ + ,` | `Ctrl + ,` |

## Данные и журналы

- **Workspaces по умолчанию**: `~/.zond` (можно переопределить через `ZOND_WORKSPACES_DIR` или выбрать другую папку при создании workspace).
- **Журнал**:
  - macOS: `~/Library/Logs/Zond/zond.log`
  - Linux: `~/.local/state/zond/zond.log`
  - Windows: `%LocalAppData%\zond\logs\zond.log`
  - Ротация по размеру; переопределяется через `ZOND_LOG_DIR`, также открывается через **Справка → Открыть журнал**.
- **Настройки и локальные привязки**: каталог `zond` внутри `os.UserConfigDir()` (переопределяется через `ZOND_CONFIG_DIR`).
- **Черновики, кеш Reflection и последние ответы**: каталог `zond` внутри `os.UserCacheDir()` (переопределяется через `ZOND_CACHE_DIR`).

## Безопасность

Безопасность заложена в архитектуру Zond: изоляция WebView, хранение секретов в хранилище ключей ОС, проверка доверенных получателей и IP-адресов на этапе подключения, а также изоляция файловой системы через `os.Root` для недоверенных контрактов. Подробнее о модели угроз и правилах сообщения об уязвимостях — в [SECURITY.md](../../SECURITY.md).

## Лицензия

MIT — подробнее в [LICENSE](../../LICENSE), включая сводку лицензий сторонних зависимостей.
