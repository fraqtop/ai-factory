# ai-factory

AI Software Factory — автономный пайплайн разработки: задача в Gitea с меткой `ai-ready`
запускает оркестратор, который гоняет агенты opencode (scout → architect → coder → reviewer),
пушит ветку, ждёт CI и создаёт Pull Request с запросом ревью у человека.

## Архитектура (кратко)

| Компонент | Роль |
|---|---|
| Gitea (контейнер) | репозитории, задачи (issues), метки, webhook-события |
| act_runner (контейнер) | CI: выполняет `.gitea/workflows` в целевых репозиториях |
| orchestrator (Go, systemd user-юнит) | слушает webhook `:8090`, управляет пайплайном агентов |
| opencode + агенты | headless-запуски ролей `scout/architect/coder/reviewer/fallback` |
| PostgreSQL + pgvector (контейнер) | хранение эмбеддингов кода (`code_chunks`) |
| Ollama + bge-m3 (на хосте) | эмбеддинги: `indexer` индексирует код, `mcp-search` ищет по нему |
| Prometheus / Grafana (контейнеры) | метрики оркестратора (`:8090/metrics`) |

## Требования

- Ubuntu 22.04+ (чистая установка), пользователь с `sudo` (не root).
- Интернет; ~2 ГБ RAM и несколько ГБ диска (образы контейнеров + модель bge-m3 ~1.2 ГБ).
- Репозиторий ai-factory склонирован на машину.

## Быстрый старт

```bash
cd ai-factory
./deploy.sh
```

Запускайте от обычного пользователя, НЕ от root: привилегированные шаги скрипт
выполняет сам через `sudo` (в начале запросит пароль), запуск от root отклоняется.

Скрипт идемпотентен: повторный запуск не ломает существующую установку
(существующие `.env`, `orchestrator.env`, `opencode.json` не перезаписываются).

Переопределение настроек через переменные окружения:

| Переменная | По умолчанию | Назначение |
|---|---|---|
| `HOST_IP` | авто-детект | IP хоста для Gitea/runner/prometheus/оркестратора |
| `GO_VERSION` | `1.27.3` | версия Go из `orchestrator/go.mod` |
| `OLLAMA_MODEL` | `bge-m3` | модель эмбеддингов (1024 измерения) |
| `HUMAN_REVIEWER` | `$USER` | логин человека-ревьюера в Gitea |
| `GF_SECURITY_ADMIN_PASSWORD` | генерируется | пароль Grafana |
| `GITEA_WEBHOOK_SECRET` | генерируется | secret webhook-подписи HMAC |
| `OPENCODE_DB_PATH` | `$HOME/.local/share/ai-factory/opencode.db` | путь к отдельной SQLite-базе сессий opencode для оркестратора |

## Что делает deploy.sh

1. Базовые пакеты (`git`, `curl`, `openssl` и пр.).
2. Docker + compose plugin, автозапуск, пользователь в группе `docker`.
3. Ollama (systemd-сервис) + скачивание `bge-m3`.
4. Go ≥ 1.27.3 (тарбол с go.dev, если своей нет).
5. opencode → `~/.opencode/bin/opencode`.
6. Сборка бинарников `orchestrator`, `indexer`, `mcp-search`, `eval-search` → `bin/`.
7. `.env` из шаблона: пароль Postgres фиксированный (см. «Замечания»), пароль Grafana — случайный.
8. Подстановка IP хоста в `docker-compose.yml` (runner) и `prometheus.yml`.
9. `orchestrator.env`: пути, URL, сгенерированный webhook-secret, отдельная `OPENCODE_DB`; `GITEA_TOKEN` — заглушка. В уже существующий `orchestrator.env` дописывается только недостающий `OPENCODE_DB`, остальное не трогается.
10. `docker compose up -d` postgres/gitea/prometheus/grafana (runner — только если уже есть токен).
11. Создаёт схему БД: расширение `pgvector` и таблицу `code_chunks` с HNSW-индексом
    (идемпотентно; в репозитории DDL нет, indexer/mcp-search ожидают готовую таблицу).
12. systemd user-юнит `ai-orchestrator.service` + `loginctl enable-linger` + запуск.
13. Shell-команды `ailogs`, `aires-orc`, `aires-mcp`, `aires-ind`, `aires-all` — идемпотентно добавляет `source <repo>/ai-factory.sh` в `~/.bashrc`.
14. Минимальный `~/.config/opencode/opencode.json` с MCP-сервером `code-search`.
15. Роли opencode (`agents/*.md`, `AGENTS.md`, `skills/`) и `~/.config/opencode/headless` (симлинки на `agents/` и `opencode.json`, без глобального `AGENTS.md`) — канонический источник в `deploy/opencode/`.
16. llm-gateway (опционально, спросит): сборка бинарника, установка конфига из gitignored `config.local.json` + env из `.env` в `/etc/llm-gateway`, systemd-юнит, enable+restart, проверка healthz (`deploy/llm-gateway/deploy.sh` / `ailgw-deploy`).
17. Проверка `http://127.0.0.1:8090/health` и итоговая сводка.

## Ручные шаги после деплоя

Это единственные шаги, которые нельзя автоматизировать (требуют UI/внешних данных).

### 1. Мастер-настройка Gitea

Открыть `http://<HOST_IP>:3000/install`, оставить настройки SQLite по умолчанию,
создать учётную запись администратора. Запомнить логин — он понадобится для токенов.

### 2. Токен регистрации runner

1. Gitea → **Site Administration → Actions → Runners → Create Registration Token**.
2. Вписать токен в `.env`: `GITEA_RUNNER_REGISTRATION_TOKEN=<токен>`.
3. Поднять runner: `sudo docker compose up -d runner`.
4. Проверить: в списке Runners появился `factory-runner` (или значение
   `GITEA_RUNNER_NAME` из `.env`) (online).

### 3. API-токен оркестратора (GITEA_TOKEN)

1. Gitea (под админом) → **Settings → Applications → Generate New Token**.
2. Scopes: `repo`, `issue`, `write:repository`, `write:issue`.
3. Вписать в `orchestrator.env`: `GITEA_TOKEN=<токен>`.
4. Перезапустить: `systemctl --user restart ai-orchestrator`.

### 4. Webhook в целевых репозиториях

Для каждого репозитория, который будет проходить через пайплайн:
**Settings → Hooks → Add Webhook → Gitea**:

- Target URL: `http://<HOST_IP>:8090/webhook/gitea`
- Secret: значение `GITEA_WEBHOOK_SECRET` из `orchestrator.env`
- События: **Issues**, **Pull Requests**, **Push** (push нужен для переиндексации `main`).

Метки (`ai-ready`, `ai-simple`, `ai-in-progress`, `ai-paused`, `ready-for-human`)
оркестратор создаёт сам — вручную ничего заводить не нужно.

### 5. LLM-провайдер opencode

Оркестратор вызывает `opencode run --agent <роль>`, поэтому нужен провайдер модели
в `~/.config/opencode/opencode.json` — любой OpenAI-совместимый endpoint (внешний
сервер, llama.cpp и т.п.). Скрипт создаёт только минимальный конфиг с MCP
`code-search`; секцию `providers` добавьте по образцу рабочего стенда.

Файлы ролей (`agents/*.md`, `AGENTS.md`, скиллы) deploy.sh разворачивает сам из
`deploy/opencode/` — это канонический источник: правьте промпты там и перезапускайте
`./deploy.sh` (шаг 15 копирует их в `~/.config/opencode/`, лишние файлы рядом не
трогает). Правка живых файлов в `~/.config/opencode/agents/` без переноса в репозиторий
будет потеряна при следующем запуске deploy.sh.

Для headless-агентов оркестратор дополнительно создаёт отдельный конфиг-каталог
`~/.config/opencode/headless` (симлинки на `agents/` и `opencode.json`, но без
глобального `AGENTS.md`) и передаёт `OPENCODE_CONFIG_DIR` + `OPENCODE_CONFIG_CONTENT`
с `policies`, отключающими плагины `context-mode`, `arkive-compact` и
`@opencode-cockpit/subagents` — так системный промпт и набор инструментов не
раздуваются на 64k-контекстных моделях. Если каталога нет, оркестратор пишет
предупреждение в лог и откатывается на глобальный конфиг (плагины всё равно
отключаются). Переопределить путь можно через `OPENCODE_HEADLESS_CONFIG_DIR`.
Для всех ролей кодеров (`llm-gateway/coder`, `coder-mid`, `coder-heavy`) в
`opencode.json` заданы лимиты `context: 131072`, `input: 126976` (цели
rtx-scout/tiel/qwen4 поддерживают 128k), а `compaction` — `buffer: 15%` и
`keep.tokens: 24000`: автоматическая компакция наступает примерно на ~108k
вместо ~54k и сохраняет больше свежего контекста. Роли `coder*.md` требуют после
последней правки запускать `go build ./...`, `go test -timeout 30s ./...` и
`go vet ./...`.

Sampling-параметры (`temperature`/`top_p`/`top_k`) задаются по ролям: одна и та же
модель может вести несколько этапов пайплайна, поэтому параметры выбираются по роли
агента и передаются в opencode как per-agent override через `OPENCODE_CONFIG_CONTENT`.
Встроенные дефолты: `scout=0.25:0.85:20`, `coder=0.2:0.9:20` (вся лестница coder —
coder/coder-mid/coder-heavy — и fallback), `architect=0.4:0.9:20`, `reviewer=0.5:0.92:25`
(и reviewer-fallback). Переопределение — два источника с приоритетом `default < env < file`:

- `ROLE_SAMPLING` в `orchestrator.env` — comma-separated записи
  `role=temperature:top_p:top_k` (например, `scout=0.25:0.85:20,coder=0.2:0.9:20`).
  Парсится один раз при старте: правки требуют рестарта через `aires-orc`. Кривые
  записи пропускаются с предупреждением в лог.
- `ROLE_SAMPLING_FILE` — путь к JSON-файлу (дефолт
  `~/.local/share/ai-factory/role-sampling.json`) формата
  `{"роль":{"temperature":…,"top_p":…,"top_k":…}}`; поля могут быть частичными —
  неуказанные наследуются из источника ниже приоритетом. Файл перечитывается перед
  каждым запуском opencode, поэтому правки применяются без рестарта; отсутствующий
  файл игнорируется.

Диапазоны: temperature [0,2], top_p (0,1], top_k ≥ 0; значения вне диапазона
игнорируются с предупреждением. Кастомные агенты, отсутствующие в дефолтах,
настраиваются по своему имени в любом из источников.

Без провайдера пайплайн не запустится (модель недоступна), но сам оркестратор и Gitea
будут работать.

### 6. CI (опционально)

Для репозиториев с `.gitea/workflows/*.yml` runner выполнит пайплайн CI, и оркестратор
дождётся статуса перед созданием PR. Без workflow пайплайн тоже работает —
оркестратор трактует отсутствие CI как `none` и идёт дальше.

### 7. Доставка в апстрим (GitHub/GitLab, опционально)

По умолчанию задача живёт только в Gitea (локальный PR). Чтобы готовая работа
доставлялась во внешний репозиторий, создайте файл маппинга
`~/.local/share/ai-factory/upstreams.json` — ключи это `owner/repo` репозитория
в Gitea:

```json
{
  "myorg/myrepo": {
    "provider": "github",
    "url": "https://github.com/myorg/myrepo.git",
    "base_branch": "main",
    "token_env": "GITHUB_TOKEN",
    "default_export": "pr"
  }
}
```

Поля записи (все кроме `provider`/`url` необязательны):

- `provider` — `github` или `gitlab`;
- `url` — git clone URL; для http(s) токен автоматически встраивается в URL,
  чтобы git аутентифицировался по HTTPS. Путь репозитория для GitHub API
  (`owner/repo`) выводится из этого URL — ключ Gitea может отличаться от
  владельца GitHub (например, `alice/ai-factory` → `alice-fork/ai-factory`);
- `api_base` — REST API (дефолты `https://api.github.com` / `https://gitlab.com/api/v4`);
- `project` — только GitLab: путь проекта (дефолт `owner/repo`);
- `base_branch` — дефолт `main`;
- `token_env` — имя env-переменной с токеном; саму переменную впишите в
  `orchestrator.env` и перезапустите `systemctl --user restart ai-orchestrator`;
- `default_export` — режим доставки по умолчанию: `none` | `push_main` | `pr`;
- `import_assigned` — по умолчанию `false`. `"import_assigned": true` включает
  фоновый импорт открытых задач внешнего репозитория, назначенных владельцу
  токена (`token_env`), в локальную Gitea: создаётся issue с метками `ai-auto`
  и `ai-upstream-pr` и строкой `Upstream issue: #<N>` в теле (по ней внешний
  PR/MR и `Closes #<N>` привязываются к исходной внешней задаче). Файл
  перечитывается на каждом тике — включение/выключение без рестарта.

Режим для конкретной задачи можно переопределить меткой issue (приоритет):
`ai-local-only` > `ai-upstream-pr` > `ai-push-main` > `default_export` > `none`.
Метки оркестратор создаёт сам. Режимы:

- `none` — только локально;
- `push_main` — пуш одного squash-коммита `feat: <title> (#N)` прямо в base-ветку апстрима;
- `pr` — пулится ветка `export/issue-<N>` (сеется от base-ветки апстрима), создаётся
  или переиспользуется Pull/Merge Request; ссылка комментится в issue Gitea и
  приходит в Telegram.

Номер `#N` в ветке `export/issue-<N>` и в заголовке `feat: <title> (#N)` берётся
из явного номера внешней задачи в title/body issue (`Upstream issue: #123`,
`External issue: 123`, ссылка `.../issues/123` или GitLab-ская `.../-/issues/123`),
иначе — номер Gitea. Тело внешнего PR/MR чистое: секции архитектора/кодера/
ревьюера и внутренние директивы (`Parent issue:`, `Closes/Fixes/Resolves #N`)
вырезаются, а `Closes #N` добавляется только при явном внешнем номере — иначе
закрылась бы случайная задача с таким же номером во внешнем репозитории.

Отложенная доставка (ручное одобрение): при `default_export: "none"` (или
метке `ai-local-only`) задача с `ai-ready` проходит локальный цикл и
останавливается на `ready-for-human` без внешнего PR. После ручного ревью
добавление метки `ai-upstream-pr` на открытый локальный PR `ai/issue-<N>`
(или на исходную Issue с уже открытым PR) сразу доставляет готовую ветку во
внешний репозиторий — один squash-коммит поверх свежего апстрим-base, внешний
PR/MR, ссылка в Issue и Telegram — без повторного прогона агентов и CI.
`ai-local-only` на самой Issue остаётся явным запретом и доставку блокирует.

Судьба открытого внешнего PR/MR отслеживается фоновым циклом
(`UPSTREAM_PR_SYNC_MINUTES`, дефолт 3 минуты, `<= 0` отключает): при слиянии
закрываются локальный PR и issue (штатный вебхук разблокирует dependents), при
закрытии без слияния — только локальный PR; новые комментарии внешних
ревьюеров уходят в авто-доработку (не более 3 раундов на PR, счётчик сбрасывает
метка `ai-revise`). Курсоры комментариев и счётчики атомарно сохраняются в
`UPSTREAM_STATE_FILE` (дефолт `~/.local/share/ai-factory/upstream-state.json`).

Импорт назначенных внешних задач (`import_assigned`) выполняется фоновым
поллером (`UPSTREAM_ISSUE_POLL_MINUTES`, дефолт 5 минут, `<= 0` отключает
поллер): открытые задачи, назначенные владельцу токена репозитория,
импортируются в Gitea с метками `ai-auto` + `ai-upstream-pr`; повторный импорт
исключён отметками `import:owner/repo#<N>` в `UPSTREAM_STATE_FILE` и маркером
`Upstream issue: #<N>` в теле уже существующих issue.

Файл перечитывается перед каждым вебхуком — правки применяются без рестарта
(рестарт нужен только если меняли сам путь через `UPSTREAM_REPOS_FILE` в
`orchestrator.env`). Нет файла или записи для репозитория — старое поведение,
никакой доставки. Ошибка доставки не валит задачу: оркестратор лишь комментит
предупреждение в issue и пишет warn в лог.

## Порты

| Порт | Сервис |
|---|---|
| 3000 | Gitea (HTTP) |
| 2222 | Gitea (SSH) |
| 3001 | Grafana |
| 5432 | PostgreSQL |
| 8090 | orchestrator (`/health`, `/webhook/gitea`, `/metrics`, `/status`) |
| 9090 | Prometheus |
| 11434 | Ollama (только localhost) |

## Shell-команды

`deploy.sh` идемпотентно добавляет `source <repo>/ai-factory.sh` в `~/.bashrc`, поэтому
в любом новом терминале доступны команды (в уже открытом — `source ~/.bashrc`):

| Команда | Действие |
|---|---|
| `aihelp` | справка: все команды фабрики с описаниями по категориям |
| `ailogs` | живой журнал оркестратора; вывод агентов строками `[agent:<роль>:out]` / `[agent:<роль>:err]` (аргументы уходят в journalctl, напр. `ailogs -n 200`) |
| `aires-orc` | перезапуск `ai-orchestrator.service` (штатно дожидается текущих задач) |
| `aires-mcp` | убить `mcp-search`; opencode поднимет его заново при следующем MCP-вызове |
| `aires-ind` | убить запущенный `indexer` (он одноразовый, запускается оркестратором на задачу) |
| `aires-all` | все три подряд |
| `aisync-roles` | синхронизировать роли из `deploy/opencode/` в `~/.config/opencode` (`agents/*.md`, `AGENTS.md`, `skills/`) — то же, что шаг 15 `deploy.sh`, без полного деплоя; headless-симлинки гарантируются |
| `ailgw-deploy` | перевыкат llm-gateway: сборка бинарника, конфиг из gitignored `config.local.json`, env-ключи из gitignored `.env` (нет `.env` — живой env не трогаем), юнит, рестарт, проверка healthz с авто-восстановлением бэкапа при неудаче (`deploy/llm-gateway/deploy.sh`) |
| `ailgw-models [окно]` | сводка по целям llm-gateway из журнала systemd (окно `journalctl --since`, по умолчанию «24 hours ago»): счётчики 200/429/402/404+410/5xx и время последнего успеха на пару (target, model); цели с 404/410/402 помечены как кандидаты на удаление из конфигов |
| `ailgw-trace [окно]` | наглядная сводка этапов по ролям и моделям из журнала llm-gateway (окно `journalctl --since`, по умолчанию «1 hour ago»): группы `(role, target, model)` в хронологическом порядке первого события (этапы задачи scout → architect → coder → reviewer), счётчики OK/SKIP/DEAD+FAIL и средний ms |
| `ai-notify-on` | включить Telegram-уведомления о событиях задач (например, авто-декомпозиция) |
| `ai-notify-off` | выключить их (состояние переживает рестарт демона) |
| `ai-notify-status` | текущее состояние: `on` / `off` |
| `aistop` | остановить очередь: забрать все задачи из очереди, навесить `ai-paused`, снять `ai-in-progress`; задачи запоминаются в `~/.local/share/ai-factory/stopped-tasks.json` (переживают рестарт демона) |
| `airesume` | вернуть остановленные задачи в очередь: снять `ai-paused`, вернуть trigger-метку, заново поставить их в обработку |
| `aistatus` | статус фабрики: какие задачи выполняются и на каком этапе, глубина очереди, состояние draining (пусто — «Factory is idle») |

Команды `ai-notify-*` управляют Telegram-уведомлениями о событиях задач: сейчас
единственный такой пуш — автоматическая декомпозиция задачи, упёршейся в таймаут
кодера (`🧩 Задача owner/repo #N (заголовок) упёрлась в таймаут кодера и
автоматически разбита архитектором на M подзадач: …`). Раньше они же пушали
«смену ноды» Mac↔RTX; статическая карта нод удалена (issue #43), роли пайплайна
ходят через llm-gateway. Выключенное состояние хранится в файле-флаге
`<WORKSPACES_DIR>/.node-notify-disabled` и переживает рестарты; по умолчанию
уведомления включены (`NODE_NOTIFY_DEFAULT=true` в `orchestrator.env`). Те же
эндпоинты доступны по HTTP: `GET /notify/nodes`, `GET|POST /notify/nodes/on`,
`GET|POST /notify/nodes/off` (порт 8090).

## База сессий opencode (изоляция от интерактивного opencode)

Оркестратор запускает headless-агентов `opencode run --standalone`, но opencode по
умолчанию хранит сессии в общей SQLite-базе `~/.local/share/opencode/opencode.db`.
Эту же базу использует интерактивный `opencode` и его фоновый сервис
`opencode serve --service`. При паузе задачи оркестратор убивает процесс агента
через `SIGKILL`, поэтому сессия остаётся в базе помеченной как busy; запущенный
позже сервис opencode может сам продолжить её («The server restarted while you were
working…»), продолжать дёргать LLM и править воркспейс, хотя задача на паузе.

Чтобы этого не происходило, фабрика использует отдельную базу:

- путь по умолчанию: `~/.local/share/ai-factory/opencode.db` (переопределяется
  `OPENCODE_DB_PATH` при запуске `deploy.sh`);
- `deploy.sh` создаёт каталог и прописывает `OPENCODE_DB=...` в `orchestrator.env`
  (для нового файла — сразу, в существующий — дописывает, если её ещё нет);
- через `EnvironmentFile` переменная `OPENCODE_DB` попадает в окружение оркестратора
  и наследуется всеми его `opencode run --standalone`;
- интерактивный opencode продолжает работать со своей
  `~/.local/share/opencode/opencode.db`; сессии фабрики с ним не пересекаются.

Посмотреть сессии фабрики:

```bash
OPENCODE_DB=~/.local/share/ai-factory/opencode.db opencode session list --standalone
```

Конфиг, агенты, скиллы, MCP и провайдеры по-прежнему читаются из
`~/.config/opencode` (headless-роли — из `~/.config/opencode/headless`) — отдельная
база хранит только сессии.

## Диагностика

```bash
systemctl --user status ai-orchestrator
journalctl --user -u ai-orchestrator -f      # логи оркестратора
sudo docker compose ps && sudo docker compose logs -f gitea
curl http://127.0.0.1:8090/health            # -> ok
curl http://127.0.0.1:11434/api/version      # Ollama жив
```

Типичные проблемы:

- **Webhook не приходит** — проверьте secret и что `GITEA_WEBHOOK_SECRET` в
  `orchestrator.env` совпадает с webhook-секретом в Gitea; оркестратор отбрасывает
  запросы без валидной HMAC-подписи.
- **`opencode <роль>: ...` в логах** — не настроен провайдер/агенты (шаг 5).
- **После паузы задачи LLM всё ещё нагружен** — проверьте, что в `orchestrator.env`
  задан `OPENCODE_DB` и оркестратор перезапущен; подробнее — раздел «База сессий opencode».
- **indexer падает на подключении к БД** — пароль Postgres должен быть
  `factory_secret_password` (см. ниже).

## Замечания

- **Сгенерированные секреты** лежат в `.env` (пароль Grafana `GF_SECURITY_ADMIN_PASSWORD`,
  токен runner) и `orchestrator.env` (`GITEA_WEBHOOK_SECRET`, `GITEA_TOKEN`). Файлы
  создаются с правами `600` и в git не попадают.
- **Пароль PostgreSQL фиксирован** (`factory_secret_password`): дефолты `indexer` и
  `mcp-search` зашиты в коде, оркестратор не передаёт `--database-url`. Смена пароля
  требует правки дефолтов в `orchestrator/cmd/indexer/main.go` и
  `orchestrator/internal/codesearch/codesearch.go`.
- **Хост-специфичные значения** (IP хоста, имя runner, пути) живут только в
  gitignored `.env` и `orchestrator.env`: `docker-compose.yml`/`prometheus.yml`
  читают их через `${VAR:-default}` и `host.docker.internal`, трекаемые файлы
  при деплое не меняются. `./deploy.sh` идемпотентно upsert'ит в `.env`
  `GITEA_ROOT_URL`, `GITEA_INSTANCE_URL`, `GITEA_ALLOWED_HOST_LIST`
  (`172.17.0.0/16,192.168.0.0/16,<HOST_IP>/32` — без конкретного IP хоста
  Gitea 1.28+ блокирует webhook на LAN-адреса вида `10.x`) и пути в
  `orchestrator.env`. Если IP машины изменится — перезапустите `./deploy.sh`.
  Мониторинг удалённого оркестратора (multi-node) через `host.docker.internal`
  не работает — для него targets в `prometheus.yml` правятся вручную.
- Данные контейнеров лежат в `pgdata/`, `gitea-data/`, `grafana-data/`, `prom-data/`,
  `runner-data/` (в git не попадают). Для полного сброса: `sudo docker compose down -v`
  и удалить эти каталоги.

  тестовая строка для мусорного коммита