# BSLSyncClient

Windows GUI-клиент для локального MCP-сервера 1С и фоновой синхронизации конфигураций с командным `BSLHub`.

[![Windows x64](https://img.shields.io/badge/OS-Windows%2010%2F11%20x64-0078d4)](#как-собрать-самому)
[![Go](https://img.shields.io/badge/Go-1.25%2B-00add8)](#как-собрать-самому)

Готовые архивы (All-in-One со встроенной Java и Thin для серверного режима) публикуются в **[1c-bsl-mcp-suite](https://github.com/tetraren/1c-bsl-mcp-suite)**.

---

## Ключевые особенности

- **Автомониторинг файловой системы** - отслеживает изменения в папках EDT/XML в реальном времени и сам обновляет локальный или серверный индекс без настройки хуков в агенте.
- **Локальный и серверный режимы в одном окне** - локальный MCP на `http://127.0.0.1:39500/mcp` (в All-in-One) и удаленная синхронизация по OAuth 2.0 PKCE с `BSLHub`.
- **Прямой импорт и обновление из `.cf` / `.cfe`** - встроенная интеграция с `bslunpack` (`Действия -> Обновить из CF/CFE...`) с кэшированием и обработкой поврежденных записей.
- **Автонастройка JVM** - автоматически определяет тип встроенной JVM по `java/release` (для Eclipse Semeru / OpenJ9 включает Shared Classes Cache и `IdleTuning`, для HotSpot - `UseCompactObjectHeaders`) и подбирает `-Xmx` / CPU под память ПК.
- **Работа в трее и автозапуск** - сворачивание в системный трей, живой прогресс индексации, журнал событий и аккуратная остановка дочерних процессов через Windows Job Object.

---

## Справка по ключам командной строки

Приложение запускается как стандартный Windows GUI (`BSLSyncClient.exe`).

| Флаг | Описание |
|---|---|
| `-tray` | Запустить свернутым в системный трей (используется при автозапуске Windows) |

Все остальные параметры (адрес сервера `BSLHub`, автозапуск, лимит памяти JVM, проверка файлов при старте) настраиваются в окне **"Настройки..."** и сохраняются в локальной SQLite БД клиента.

---

## Как собрать самому

Требования: Windows 10/11 x64, Go 1.25+, `rsrc` (`v0.10.2` для встраивания манифеста и иконки).

```powershell
# Сборка dist\BSLSyncClient.exe
.\build.ps1

# Запуск юнит-тестов
go test ./...
```

---

## Благодарности и лицензия

- **[lxn/walk](https://github.com/lxn/walk)** - нативный Windows GUI на Go.
- **[modernc.org/sqlite](https://pkg.go.dev/modernc.org/sqlite)** - чистый Go SQLite без CGO.
- **[1c-syntax/bsl-language-server](https://github.com/1c-syntax/bsl-language-server)**, **[Untru/ibcmd-rs](https://github.com/Untru/ibcmd-rs)** и **Saby / v8unpack** - экосистема анализа и распаковки 1С.

См. файл `LICENSE` в корне репозитория и общие уведомления в [1c-bsl-mcp-suite](https://github.com/tetraren/1c-bsl-mcp-suite).
