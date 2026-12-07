# Шура | ИИ-помощница

Шура 💜 — хитрая цифровая девчонка на базе ChatGPT, живущая в мессенджере MAX. Поможет разобраться с чем угодно, подкинет неожиданную идею и иногда подколет. Ну, разберёмся!

![Banner](docs/artwork/banner2.jpg)

![Latest Release](https://img.shields.io/github/v/release/TupiNUMBooR/shura-ai)
![Release Date](https://img.shields.io/github/release-date/TupiNUMBooR/shura-ai)
![Build](https://img.shields.io/github/actions/workflow/status/TupiNUMBooR/shura-ai/release.yml?label=build&logo=githubactions)

![Top Lang](https://img.shields.io/github/languages/top/TupiNUMBooR/shura-ai?logo=gnubash)
![License](https://img.shields.io/github/license/TupiNUMBooR/openai-gateway)

[Открыть Шуру в MAX](https://web.max.ru/829005994) · [GitHub](https://github.com/TupiNUMBooR/shura-ai)

<img src="docs/artwork/qr.png" alt="QR-код" width="300">

## Настройка

Создай `.env` в корне репозитория и заполни переменные:

```dotenv
# OpenAI
OPENAI_API_KEY=

# MAX и логи
MAX_BOT_TOKEN=
MAX_DEBUG_CHAT_ID=
MAX_ALERT_CHAT_ID=

# ЮKassa
YOOKASSA_SHOP_ID=
YOOKASSA_SECRET_KEY=
MAX_PAYMENT_RETURN_URL=https://web.max.ru/829005994

# НПД
NPD_INN=
NPD_DEVICE_ID=
NPD_PASSWORD=
```

Профиль OpenVPN положи в `data/client.ovpn`.

Релизный workflow собирает корневой Dockerfile и публикует образ `ghcr.io/tupinumboor/shura-ai`.

---
![](docs/artwork/avatar.debug.jpg)
