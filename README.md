# Шура | ИИ-помощница

Шура 💜 — хитрая цифровая девчонка на базе ChatGPT, живущая в мессенджере MAX. Поможет разобраться с чем угодно, подкинет неожиданную идею и иногда подколет. Ну, разберёмся!

![Banner](docs/artwork/banner2.jpg)

![Latest Release](https://img.shields.io/github/v/release/TupiNUMBooR/shura-ai)
![Release Date](https://img.shields.io/github/release-date/TupiNUMBooR/shura-ai)
![Build](https://img.shields.io/github/actions/workflow/status/TupiNUMBooR/shura-ai/release.yml?label=build&logo=githubactions)  
![Top Lang](https://img.shields.io/github/languages/top/TupiNUMBooR/shura-ai?logo=gnubash)

<img src="docs/artwork/qr.png" alt="QR-код" width="300">

## Настройка

Создай `.env` в корне репозитория и укажи:

- `OPENAI_API_KEY` — [ключ OpenAI](https://platform.openai.com/api-keys).
- `MAX_BOT_TOKEN` — токен бота из [MAX для партнёров](https://business.max.ru).
- `MAX_DEBUG_CHAT_ID` — ID чата для отладочных логов.
- `MAX_ALERT_CHAT_ID` — ID чата для предупреждений и ошибок.

Релизный workflow собирает корневой Dockerfile и публикует образ `ghcr.io/tupinumboor/shura-ai`.

---
![](docs/avatar-debug.jpg)
