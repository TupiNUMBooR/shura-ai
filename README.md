# Шура | ИИ-помощница

Шура 💜 — хитрая цифровая девчонка на базе ChatGPT, живущая в мессенджере MAX. Поможет разобраться с чем угодно, подкинет неожиданную идею и иногда подколет. Ну, разберёмся!

![Шура — ИИ-помощница](docs/artwork/banner3.avif)

![Latest Release](https://img.shields.io/github/v/release/TupiNUMBooR/shura-ai)
![Release Date](https://img.shields.io/github/release-date/TupiNUMBooR/shura-ai)
![Build](https://img.shields.io/github/actions/workflow/status/TupiNUMBooR/shura-ai/release.yml?label=build&logo=githubactions)

![Top Lang](https://img.shields.io/github/languages/top/TupiNUMBooR/shura-ai?logo=go)
![License](https://img.shields.io/github/license/TupiNUMBooR/shura-ai)

[Шура в MAX](https://web.max.ru/829005994) · [GitHub](https://github.com/TupiNUMBooR/shura-ai)

<img src="docs/artwork/qr.png" alt="QR-код" width="300">

## Настройка

Склонируй эти репозитории в ту же папку, где лежит `shura-ai`.

- [docker-logs-to-max](https://github.com/TupiNUMBooR/docker-logs-to-max)
- [max-gateway](https://github.com/TupiNUMBooR/max-gateway)
- [openai-gateway](https://github.com/TupiNUMBooR/openai-gateway)
- [yookassa-gateway](https://github.com/TupiNUMBooR/yookassa-gateway)
- [npd-gateway](https://github.com/TupiNUMBooR/npd-gateway)

Создай `.env` в корне репозитория и заполни переменные:

```dotenv
# OpenAI
OPENAI_API_KEY=

# Tailscale для OpenAI
TS_AUTHKEY=
TS_EXIT_NODE=

# MAX и логи
MAX_BOT_TOKEN=
MAX_DEBUG_CHAT_ID=
MAX_ALERT_CHAT_ID=

# ЮKassa
YOOKASSA_SHOP_ID=
YOOKASSA_SECRET_KEY=

# НПД
NPD_INN=
NPD_PASSWORD=
```

Запусти:

```bash
tools/run.sh
```

## Деплой

Укажи сервер и абсолютный путь к каталогу проекта в корневом `.env`.

```dotenv
SSH_ADDRESS=user@server
REMOTE_DIR=/opt/shura-ai
```

Заполни серверные переменные в `deploy/.env`. Если файл `.env` уже есть на сервере, его можно использовать и без локальной копии `deploy/.env`.

```bash
bash tools/server-deploy.sh
```

Скрипт переносит `deploy/compose.yml` и, если есть, `deploy/.env`. Затем скачивает образы, перезапускает сервисы и показывает логи. После выхода из просмотра логов открывается оболочка в каталоге деплоя.

- `bash tools/server-ssh.sh` открывает оболочку в каталоге деплоя. В ней можно выполнить `docker compose logs -f --tail=200` или `docker compose down`.
- `bash tools/server-sftp.sh` открывает SFTP в каталоге деплоя. Например, `get -R data` скачает папку `data` в локальный подкаталог `user/` с отметкой времени.

---
![](docs/artwork/avatar.debug.jpg)
