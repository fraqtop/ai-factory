# llm-gateway и sing-box

Локальный OpenAI-совместимый failover-шлюз `llm-gateway` (Node 3, `127.0.0.1:8318`)
и headless `sing-box` (Node 3, mixed-инбаунд `127.0.0.1:12334`) для выборочной
маршрутизации облачных LLM API без вмешательства в локальную сеть.

## Сборка llm-gateway

```bash
cd orchestrator
go build -o ../bin/llm-gateway ./cmd/llm-gateway
```

Бинарник: `<repo>/bin/llm-gateway`. Только стандартная
библиотека Go, внешних зависимостей нет.

## Конфигурация llm-gateway (Node 3)

Опционально ставится интерактивным шагом `./deploy.sh` (вопрос «Установить
llm-gateway? [y/N]»): bootstrap'ит `config.local.json`/`.env` из шаблонов и
вызывает `deploy/llm-gateway/deploy.sh`. Ручная установка:

1. `deploy/llm-gateway/config.example.json` → `/etc/llm-gateway/config.json`
   (в шаблоне плейсхолдеры `REPLACE_ME_RTX_HOST`/`REPLACE_ME_OMLX_HOST` — подставьте
   реальные адреса llama-swap и omlx).
2. `deploy/llm-gateway/env.example` → `/etc/llm-gateway/env`, подставить реальные
   ключи (`GROQ_API_KEY`, `GEMINI_API_KEY`, `ZAI_API_KEY`, `OMLX_API_KEY`).
3. Установить юнит и запустить (в юните путь к бинарнику — плейсхолдер
   `__REPO_ROOT__`, рендерим его в корень репозитория):

```bash
sudo bash -c 'sed "s|__REPO_ROOT__|$PWD|" deploy/llm-gateway/llm-gateway.service > /etc/systemd/system/llm-gateway.service'
sudo systemctl daemon-reload
sudo systemctl enable --now llm-gateway
curl -s http://127.0.0.1:8318/healthz   # ok
```

Цели с `use_proxy: true` (Gemini, Groq, OpenCode Free) идут через
HTTP-прокси `http://127.0.0.1:12334`; локальные цели (llama-swap, omlx) — всегда
напрямую, игнорируя `HTTP_PROXY`/`HTTPS_PROXY`.
## Перевыкат llm-gateway
Одним скриптом `deploy/llm-gateway/deploy.sh` (или `ailgw-deploy` после
`source ai-factory.sh`), от обычного пользователя с sudo:
1. Собирает `bin/llm-gateway` из исходников.
2. Ставит конфиг из `deploy/llm-gateway/config.local.json` (gitignored — источник
   истины с реальными портами; живой `/etc`-конфиг руками не правится).
3. Копирует env-ключи из gitignored `deploy/llm-gateway/.env` (обновляет
   существующие, добавляет недостающие); если `.env` нет — живой env не меняется.
4. Ставит юнит (если изменился), `daemon-reload`, рестарт.
5. Проверка после рестарта: `healthz`; при неудаче автоматически восстанавливает
   бэкап `/etc/llm-gateway/config.json.bak`.

Одноразовая миграция живого конфига и env в репозиторий:
```bash
sudo cp /etc/llm-gateway/config.json deploy/llm-gateway/config.local.json
sudo chown "$USER" deploy/llm-gateway/config.local.json && chmod 600 deploy/llm-gateway/config.local.json
sudo cp /etc/llm-gateway/env deploy/llm-gateway/.env
sudo chown "$USER" deploy/llm-gateway/.env && chmod 600 deploy/llm-gateway/.env
```

## sing-box (Node 3)

1. Установить sing-box `1.12+` в `/usr/local/bin/sing-box`.
2. Создать файл URL-подписки (секрет, в git не коммитить):

```bash
sudo mkdir -p /etc/sing-box
echo 'https://key.vlesvpn.ru/<key>' | sudo tee /etc/sing-box/subscription.url
sudo chmod 0600 /etc/sing-box/subscription.url
```

3. Обновить конфиг (нужен `jq`: `sudo apt install jq`):

```bash
scripts/update-sing-box-sub.sh            # или: sudo ./scripts/update-sing-box-sub.sh
```

Скрипт берёт первый узел `vless://` из подписки (фильтр по имени узла:
`--filter NAME`), собирает outbound `proxy` и подставляет его в шаблон
`deploy/sing-box/config.example.json`, сохраняя `dns`, mixed-инбаунд
`127.0.0.1:12334`, правило `ip_is_private → direct`, список `domain_suffix`
и `final: "direct"`. Чужой конфиг целиком никогда не используется.
Сухой прогон для проверки: `DRY_RUN=1 OUTPUT_FILE=/tmp/out.json ./scripts/update-sing-box-sub.sh`.

4. Проверка и запуск:

```bash
sing-box check -c /etc/sing-box/config.json
sudo cp deploy/sing-box/sing-box.service /etc/systemd/system/
sudo systemctl enable --now sing-box
# суточное обновление подписки (в юните путь к скрипту — плейсхолдер __REPO_ROOT__):
sudo bash -c 'sed "s|__REPO_ROOT__|$PWD|" deploy/sing-box/sing-box-update.service > /etc/systemd/system/sing-box-update.service'
sudo cp deploy/sing-box/sing-box-update.timer /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now sing-box-update.timer
```

5. Проверка маршрутов:

```bash
# облако через прокси sing-box:
curl -x http://127.0.0.1:12334 -sS https://api.groq.com/openai/v1/models | head -c 200
# локальная нода напрямую (без прокси):
curl -s http://REPLACE_ME_RTX_HOST:8080/v1/models | head -c 200
```

## OpenCode

В конфиге провайдера OpenCode указать `baseURL: "http://127.0.0.1:8318/v1"`
(шлюз llm-gateway). Глобальные `HTTP_PROXY`/`HTTPS_PROXY` не выставлять:
прокси для облачных целей шлюз включает сам (`use_proxy: true`), а локальные
цели всегда ходят напрямую.