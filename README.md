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

В `TS_AUTHKEY` укажи ключ регистрации устройства в своей сети Tailscale. В `TS_EXIT_NODE` укажи Tailscale IP или имя устройства, настроенного как exit node. Ключ используется при первой регистрации. Состояние контейнера сохраняется в томе `tailscale_state`. Для сервера заполни эти же поля в `deploy/.env`. Для локального запуска и сервера можно создать по отдельному одноразовому ключу. [Настройки Docker](https://tailscale.com/docs/features/containers/docker/docker-params) · [Выбор exit node](https://tailscale.com/docs/features/exit-nodes/use)

Запусти:

```bash
tools/run.sh
```

---
![](docs/artwork/avatar.debug.jpg)
