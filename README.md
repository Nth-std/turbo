# turbo — terminal download accelerator

Сегментные параллельные загрузки для терминала: люди и агенты качают быстрее там, где сервер режет скорость одного соединения, а повторные загрузки отдаются мгновенно из локального кэша.

## Откуда берётся ускорение

- **Сегменты через HTTP Range**: N независимых TCP-соединений пишут разные диапазоны файла (`WriteAt` в sparse `.part`). До ~N× против одного соединения на троттлящих серверах.
- **Докачка (resume)**: Ctrl-C или обрыв не теряют прогресс — состояние в `<file>.turbo.json` (валидация по ETag/Last-Modified/размеру), повторный запуск продолжает.
- **Кэш демона**: URL-keyed store в системном кэше ОС — повторные загрузки отдаются мгновенно (главный выигрыш для агентов).
- **Fallback**: сервер без Range → одиночный поток, целостность сохраняется.
- **Честный бенчмарк**: `turbo bench` сравнивает turbo N=1 / turbo N=8 / curl.

## Когда ускорения НЕ будет (честно)

- Сервер (CDN типа Fastly/Cloudflare) уже отдаёт полную скорость канала на одно соединение → упрёмся в канал.
- Канал занят параллельными задачами.
Проверяйте своим сценарием: `turbo bench <url>`.

## Установка

Одной строкой (macOS / Linux; бинарник → /usr/local/bin, без sudo → ~/.local/bin):

    curl -fsSL https://raw.githubusercontent.com/Nth-std/turbo/main/install.sh | sh

Через Go:

    go install github.com/Nth-std/turbo@latest

## Сборка из исходников

    make build          # ./turbo
    make dist           # tar.gz для darwin/linux (arm64/amd64) в dist/

## Использование

### Прямые загрузки

    turbo get <url>                    # имя файла из URL
    turbo get <url> -o out.bin -N 16   # свои путь и число соединений
    turbo get -q <url> -o f.bin        # agent-friendly: тихо, чистый exit-код
    turbo get <url> -H 'Authorization: Bearer ...'
    turbo bench <url> [-N 8]           # сравнение с curl

### Демон (всегда работает)

    turbo serve                        # прокси + кэш + очередь на 127.0.0.1:8973
    turbo add <url> [-o out]           # поставить в очередь
    turbo jobs                         # статус задач
    turbo cache list | clear           # локальный кэш

### Прозрачное ускорение для агентов и brew

    turbo install-shims
    # затем в ~/.zshrc:
    export PATH="$HOME/.turbo/bin:$PATH"          # curl/wget ускоряются автоматически
    export HOMEBREW_CURL_PATH="$HOME/.turbo/bin/curl"  # бутылки brew через turbo (экспериментально)

Шимы ускоряют только простые GET-скачивания (`curl -L -o file url`); всё остальное
(POST, HEAD, stdout-потоки) прозрачно уходит в настоящий curl/wget.

Через прокси демона (plain HTTP):

    export http_proxy=http://127.0.0.1:8973   # MISS = сегментная загрузка, повтор = мгновенно из кэша

HTTPS через прокси туннелируется (CONNECT) без ускорения — MITM сознательно не делается.

## Архитектура

- `internal/dl` — движок: probe (Range bytes=0-0 → size/ETag), сегментные воркеры, retry с backoff, resume через sidecar JSON, single-stream fallback.
- `internal/cache` — URL-keyed кэш (sha256(url) → data+meta), TTL, Adopt без копирования.
- `internal/daemon` — forward proxy (HTTP ускоряется, CONNECT туннель), JSON API очереди (add/jobs/status).
- `internal/shim` — curl/wget-совместимые шимы с консервативным passthrough.
- `main.go` — CLI.

## Тест-сервер

`.tmp-test/segserver.go` — тестовый двойник файлообменника (Range + троттлинг на соединение):

    go run .tmp-test/segserver.go -f file.bin -addr 127.0.0.1:8972 -rate 3000000

## Идеи дальше

- SFTP/SCP-поддержка, параллельная очередь пакетов для brew (несколько бутылок сразу).
- Валидация кэша по ETag (If-None-Match), а не только TTL.
- launchd/launchctl-плейст для автостарта демона.
