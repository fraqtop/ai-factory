# llm-gateway и sing-box

Локальный OpenAI-совместимый failover-шлюз `llm-gateway` (Node 3, `127.0.0.1:8318`)
и headless `sing-box` (Node 3, mixed-инбаунд `127.0.0.1:12334`) для выборочной
маршрутизации облачных LLM API без вмешательства в локальную сеть.

## Сборка llm-gateway

```bash
cd orchestrator
go build -o ../bin/llm-gateway ./cmd/llm-gateway
```

Бинарник: `/home/fraq/projects/ai-factory/bin/llm-gateway`. Только стандартная
библиотека Go, внешних зависимостей нет.

## Конфигурация llm-gateway (Node 3)

1. `deploy/llm-gateway/config.example.json` → `/etc/llm-gateway/config.json`,
   заменить `<PORT>` на реальные порты llama-swap (Node 2) и omlx (Node 1).
2. `deploy/llm-gateway/env.example` → `/etc/llm-gateway/env`, подставить реальные
   ключи (`OPENROUTER_API_KEY`, `GROQ_API_KEY`, `GEMINI_API_KEY`, `OPENCODE_API_KEY`).
3. Установить юнит и запустить:

```bash
sudo cp deploy/llm-gateway/llm-gateway.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now llm-gateway
curl -s http://127.0.0.1:8318/healthz   # ok
```

Цели с `use_proxy: true` (Gemini, OpenRouter, Groq, OpenCode Free) идут через
HTTP-прокси `http://127.0.0.1:12334`; локальные цели (llama-swap, omlx) — всегда
напрямую, игнорируя `HTTP_PROXY`/`HTTPS_PROXY`.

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
# суточное обновление подписки:
sudo cp deploy/sing-box/sing-box-update.{service,timer} /etc/systemd/system/
sudo systemctl daemon-reload && sudo systemctl enable --now sing-box-update.timer
```

5. Проверка маршрутов:

```bash
# облако через прокси sing-box:
curl -x http://127.0.0.1:12334 -sS https://openrouter.ai/api/v1/models | head -c 200
# локальная нода напрямую (без прокси):
curl -s http://192.168.137.1:<PORT>/v1/models | head -c 200
```

## OpenCode

В конфиге провайдера OpenCode указать `baseURL: "http://127.0.0.1:8318/v1"`
(шлюз llm-gateway). Глобальные `HTTP_PROXY`/`HTTPS_PROXY` не выставлять:
прокси для облачных целей шлюз включает сам (`use_proxy: true`), а локальные
цели всегда ходят напрямую.