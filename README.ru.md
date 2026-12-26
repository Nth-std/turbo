# turbo — ускоритель загрузок для терминала

![release](https://img.shields.io/github/v/release/Nth-std/turbo) ![license](https://img.shields.io/github/license/Nth-std/turbo) ![platforms](https://img.shields.io/badge/platform-macOS%20%7C%20Linux%20%7C%20Windows-blue)

[English](README.md) | **Русский**

Сегментные параллельные загрузки для терминала — для людей и агентов. Работает из коробки, ставится одной строкой.

## Почему быстрее

- **Сегменты через HTTP Range**: N независимых TCP-соединений пишут разные диапазоны файла — до ~N× на серверах с лимитом скорости на соединение (файлообменники, высокий RTT).
- **Адаптивная очередь кусков**: файл делится на ~4 диапазона на соединение, и каждый свободный воркер всегда берёт самый большой недокачанный. Медленные или подвисшие соединения просто получают меньше работы — хвост качает тот, кто свободен (только это даёт ~2× против фиксированных сегментов на неровных серверах при том же числе соединений).
- **Зеркала** (`-m`): диапазоны ходят по нескольким URL одного файла с проверкой совпадения размера — обходит лимит общей полосы на хост и на лету обходит упавший CDN-узел.
- **Ретраи, не сбавляющие скорость**: оборвавшийся кусок повторяется быстро (backoff 0.5с), при повторных сбоях уходит другому воркеру/хосту — пара мёртвых соединений больше не сваливает загрузку в single-stream.
- **SFTP**: те же сегменты по отдельным SSH-соединениям (ssh-agent/ключи, хосты проверяются по known_hosts).
- **Кэш демона**: URL-keyed store — повторные загрузки отдаются мгновенно; устаревшие записи проверяются запросом `If-None-Match` (304 → мгновенный HIT, иначе обновление).
- **`turbo brew`**: бутылки Homebrew качаются параллельно через turbo-шим, затем `brew install` льёт из кэша.
- **Fallback**: сервер без Range → одиночный поток; целостность сохраняется всегда.
- **Докачка**: Ctrl-C или обрыв не теряют прогресс (sidecar `<file>.turbo.json`, валидация по ETag/размеру).

## Установка

macOS / Linux (бинарник → `/usr/local/bin`, без sudo → `~/.local/bin`):

    curl -fsSL https://raw.githubusercontent.com/Nth-std/turbo/main/install.sh | sh

Windows (PowerShell, ставится в `%LOCALAPPDATA%\Programs\turbo`, путь добавляется в user PATH):

    irm https://raw.githubusercontent.com/Nth-std/turbo/main/install.ps1 | iex

Через Go:

    go install github.com/Nth-std/turbo@latest

## Быстрый старт

    turbo get <url>                    # скачать (имя из URL), прогресс, докачка
    turbo get -q <url> -o f.bin        # agent-friendly: тихо, чистый exit-код
    turbo bench <url> [-N 8]           # turbo N=1 vs turbo N=N vs curl

Зеркала, контрольные суммы, несколько файлов сразу:

    turbo get -N 16 -m https://mirror1/f.iso -m https://mirror2/f.iso https://main/f.iso
    turbo get -sha256 <64-hex> <url>   # проверка суммы после загрузки, при несовпадении файл удаляется
    turbo get url1 url2 url3           # batch: файлы качаются параллельно

Демон «всегда работает» (автостарт при логине):

    turbo service install              # launchd (macOS) или systemd --user (Linux)
    turbo status                       # демон + кэш
    turbo service uninstall            # убрать

Параллельные бутылки Homebrew:

    turbo brew install wget jq ripgrep # бутылки prefetch-ятся параллельно, brew льёт из кэша
    turbo brew fetch wget jq           # только параллельная загрузка бутылок

SFTP:

    turbo get sftp://user@host/path/file.bin -N 8

## Прозрачное ускорение для агентов и шелла

    turbo install-shims
    # в ~/.zshrc:
    export PATH="$HOME/.turbo/bin:$PATH"               # curl/wget ускоряются автоматически
    export HOMEBREW_CURL_PATH="$HOME/.turbo/bin/curl"  # даже голый brew качает через turbo

Шимы ускоряют только простые GET-скачивания (`curl -L -o file url`); всё остальное (POST, HEAD, stdout) прозрачно уходит в настоящий curl/wget.

Локальный прокси демона (plain HTTP): `MISS` = сегментная загрузка в кэш, повтор = мгновенно из кэша.

    export http_proxy=http://127.0.0.1:8973

HTTPS туннелируется (CONNECT) без MITM — сознательное решение, ничего не ставится в системное доверие.

## Все команды

| Команда | Что делает |
|---|---|
| `turbo get <url>` | сегментная загрузка + докачка (`-o`, `-N`, `-q`, `-H`, `-U`, `-timeout`, `-m зеркало`, `-sha256`) |
| `turbo get url1 url2 …` | batch-режим: несколько файлов параллельно |
| `turbo bench <url>` | сравнение turbo N=1 / N=N / curl |
| `turbo serve` | демон: прокси + кэш + очередь (`-addr`, `-cache-ttl`) |
| `turbo service install/uninstall` | автостарт демона (launchd/systemd) |
| `turbo add <url> [-o out]` / `turbo jobs` | очередь загрузок демона |
| `turbo cache list/clear` | локальный кэш |
| `turbo brew <args…>` | brew с параллельным prefetch бутылок |
| `turbo curl/wget <args…>` | совместимые шимы |
| `turbo install-shims` / `turbo status` | установка шимов / обзор демона |

## Архитектура

- `internal/dl` — HTTP-движок (probe → адаптивная очередь диапазонов через `WriteAt` → retry/ребаланс → resume → single fallback) и SFTP-движок (параллельные SSH-сессии).
- `internal/cache` — URL-keyed кэш, TTL + ETag-ревалидация.
- `internal/daemon` — forward proxy (HTTP ускоряется, CONNECT туннель), JSON API очереди.
- `internal/brew` — параллельный prefetch бутылок (`brew fetch` × N через turbo-шим).
- `internal/service` — launchd / systemd --user юниты.
- `internal/shim` — curl/wget-совместимые шимы (Windows: `.cmd`).

## Замеры

Локальная лаборатория (файл 128 МБ, скорость соединений намеренно неровная 1–4 МБ/с — профиль медленного файлового хоста; у обоих движков N=8):

| движок | время | скорость |
|---|---|---|
| curl (1 поток) | ~2 мин | ~1 МБ/с |
| turbo v0.3 (фикс. сегменты) | 16.3 с | 8.2 МБ/с |
| turbo v0.4 (адаптивная очередь) | **8.1 с** | **16.6 МБ/с** |
| turbo v0.4, N=16 | **4.0 с** | **33.4 МБ/с** |

Два хоста, у каждого общий лимит полосы 8 МБ/с (зеркало через `-m`):

| источник | скорость |
|---|---|
| один лимитированный хост | 8.4 МБ/с |
| хост + зеркало | **16.7 МБ/с** |

Каждый прогон проверен SHA-256. Замерь сам: `turbo bench <url>`.

Реальная сеть, большие CDN (VSCode/Microsoft, GitHub): у обеих сторон ~2–3 МБ/с — эти CDN режут полосу на клиента по IP, и ни один загрузчик не перепрыгнет это. Что turbo всё равно добавляет: он автоматически поднимает упавшие соединения (curl может зависнуть или упасть посреди передачи) и проверяет зеркала на совпадение размеров.

Выигрыш от параллельности дают хосты с лимитом **на соединение** — файловые хостинги, медленные зеркала, SFTP, высокий RTT. `turbo bench <url>` покажет, какой у тебя случай.

## Честные ограничения

- CDN, которые не режут соединение (Fastly и др.), уже отдают полную скорость канала — там ускорения нет; `turbo bench` покажет.
- HTTPS через прокси туннелируется без ускорения (MITM сознательно не делается).
- SFTP требует ssh-доступ (агент или `~/.ssh/id_*`).

## Тест-серверы

`.tmp-test/` — тестовые двойники: `segserver.go` (HTTP с троттлингом и Range), `sftpserver.go` (SFTP с паролем).

## Лицензия

MIT — [LICENSE](LICENSE).
