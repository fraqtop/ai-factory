# ai-factory — знания о проекте

Постоянная карта проекта для агентов: чтобы сессии не исследовали репозиторий с нуля.
Обновлять по мере изменения фактов. Номера строк плывут — проверять grep'ом по именам функций.

## Что это

Локальная «AI-фабрика»: Gitea + стек наблюдаемости (docker compose: Prometheus, Grafana, Tempo) + Go-демон-оркестратор, который превращает issues в Gitea в код через пайплайн opencode-агентов.

## Раскладка

- `orchestrator/` — Go-модуль (`orchestrator/go.mod`):
  - `cmd/orchestrator/` — демон разложен по модульным файлам одного пакета `package main` (был монолитный main.go ~4000 строк, декомпозирован 2026-12-20):
    - `main.go` — точка входа: константы/нобы, `config`/`loadConfig`, `main()` (HTTP mux, graceful shutdown), структура `orchestrator`, базовые хелперы (`handleHealth`, `resolveOwner`, `resolveBotUser`).
    - `webhook.go` — payload-структуры, дедуп `store`, `handleWebhook`/`handlePush`/`handlePullRequest`/`handlePRLabelUpdated`, очередь и воркеры (`task`, `runWorker`, `runTask`, `dropQueuedTasks`, `notifyQueued`/`notifyDropped`), отмена/пауза (`setCancel`, `abortTask`, `markPaused`/`takePaused`/`clearPaused`).
    - `pipeline.go` — `processIssue`, `finalize`, индексация workspace, fast gate (`runFastGate`, `runGateCmd`), CI (`pollCI`, `checkCIGate`, `collectStatuses`), терминальные исходы (`markNoChanges`, `markFailed`, `failIssue`, `pauseIssue`).
    - `agents.go` — запуск opencode (`runAgent`, `runAgentWithFallback`, `runOpencode`, `opencodeEnv`/headless-конфиг), стриминг логов (`linePrefixWriter`), промпты/брифы (`buildScoutBrief`…`buildReviewerBrief`, `capRunes`, `composeCoderFeedback`, `collectReviewDiff`/`collectReviewDeltaDiff`/`formatReviewDiff`/`truncateDiffAtHunk`, `buildPRBody`), вердикты (`verdict`, `parseVerdict`).
    - `gitea.go` — Gitea API: метки (`ensureLabel`, `syncAllRepoLabels`), зависимости (`getOpenDependencies`, `listBlockedIssues`, `unblockDependents`), комментарии/фидбэк (`commentIssue`, `runWithHeartbeat`, `collectHumanFeedback`), реиндексация (`reindexMain`, `runIndexer`).
    - `git.go` — воркспейсы и git (`prepareWorkspace`, `cloneRepoURL`, `runGit`, `syncBranchWithMain`), разбор результата coder'а (`resolveCoderResult`).
    - `notify.go` — Telegram: клиент (`sendTelegramMessage`), idle-монитор (`runIdleMonitor`, `buildIdleMessage`), трекер нод (`nodeTracker`, `pushTelegram`, `nodeForRole`), HTTP-тумблеры (`handleNodeNotifyOn/Off/Status`), статистика сессий (`sessionStats`).
    - `status.go` — статус-эндпоинт (`GET /status` → `handleStatus`): реестр выполняемых задач (`runningTask`, `setRunning`/`setRunningStage`/`setRunningNode`/`clearRunning`, мьютекс `statusMu` + map `running` в структуре `orchestrator`). Этапы здесь — на английском и НЕ переиспользуют русские строки `nodeTracker.moveTo` (те уходят в Telegram).
    - `sampling.go` — per-role sampling (`temperature`/`top_p`/`top_k`): дефолты `defaultRoleSampling`, маппинг ролей `roleForAgent` (лестница coder + fallback → coder, reviewer-fallback → reviewer), парсинг env `ROLE_SAMPLING` и hot-reload JSON-файла `ROLE_SAMPLING_FILE` (приоритет default < env < file), per-agent override через `OPENCODE_CONFIG_CONTENT` (`headlessConfigContent`).
  - `cmd/indexer`, `cmd/mcp-search`, `cmd/eval-search` — вспомогательные утилиты (индексация кода, MCP-сервер поиска, eval-харнесс поиска).
  - `internal/codesearch/` — библиотека кодового поиска.
  - Тесты `*_test.go` рядом с `main.go`: `webhook_test.go`, `push_test.go`, `queue_test.go`, `drop_test.go`, `verdict_test.go`, `ci_gate_test.go`, `status_test.go` и др.
- Корень: `deploy.sh` (установка systemd-юнита и стека), `docker-compose.yml` (Gitea, Prometheus, Grafana, Tempo), `observability/`, `orchestrator.env` (конфиг, gitignored), `workspaces/` (ворктрии задач), `PLAN.md` (текущее ТЗ), `README.md`, `ai-factory.sh`.
- `deploy/opencode/` — канонические роли opencode для развёртки: `agents/*.md` (scout/architect/coder/reviewer/fallback/explore/browser-tester/layout-verifier + *-fallback), `AGENTS.md` (глобальные инструкции интерактивных сессий), `skills/use-modern-go`. Шаг 15 `deploy.sh` идемпотентно копирует их в `~/.config/opencode/` (лишние файлы рядом не трогает) и создаёт `~/.config/opencode/headless` — отдельный config dir для headless-ролей со симлинками `agents -> ../agents` и `opencode.json -> ../opencode.json` (без глобального `AGENTS.md`).
- `AGENTS.md.bak` — старые правила workflow для интерактивных сессий (architect→coder→reviewer, брифы coder'у только на английском). Не активны, пока не перенесены сюда.

## Демон-оркестратор (`orchestrator/cmd/orchestrator/`, пакет main)

- Однопроцессный демон на одном хосте. systemd user-юнит `ai-orchestrator.service`: `EnvironmentFile=${ROOT}/orchestrator.env`, `Restart=always`, `TimeoutStopSec=7200` (deploy.sh:271–297).
- `main()` (main.go): HTTP mux — `POST /webhook/gitea`, `/metrics`, `GET /status` (статус фабрики для `aistatus`: running-задачи с этапом/нодой, очередь, draining); очередь задач + N воркеров (`MAX_CONCURRENT_TASKS=1`, последовательная обработка — «avoid overloading the 8 GB / GPU box»); лог `"orchestrator listening"` при старте.
- Пайплайн на задачу: scout → architect → coder → reviewer через `opencode run --agent <role>`; роли из env `SCOUT_AGENT/ARCHITECT_AGENT/REVIEWER_AGENT/FALLBACK_AGENT`; лестница эскалации coder'а `coder/coder/coder-mid/coder-heavy` — итерации 1–2 базовый coder (второй — доп. шанс исправить замечания первого ревью), 3 — coder-mid, 4+ — coder-heavy; число итераций = `MAX_REVIEW_LOOPS` (по умолчанию 4).
- Конфиг: `loadConfig()` (main.go).
- `runWithHeartbeat` (gitea.go) — постит прогресс агента комментарием в issue Gitea. Это НЕ heartbeat машины.
- Shutdown: `draining=true` → отмена re-index → ожидание in-flight задачи при открытом HTTP-листенере (вебхук `ai-paused` должен оставаться доступным; новые задачи получают 503) → закрытие HTTP → ожидание re-index → `dropQueuedTasks` (комментарий на каждую отброшенную задачу) → `"orchestrator stopped"`.
- Пауза `ai-paused`: вебхук `label_updated` без триггер-метки отменяет running-задачу через `abortTask`; для задачи в очереди ставится маркер `pausedKeys` (`markPaused`), который потребляют `runWorker`/`runTask`; resume (триггер рядом с `ai-paused`) очищает маркер через `clearPaused`.

## Уведомления

- Telegram — через Layero-релей, НЕ напрямую api.telegram.org. Env в `orchestrator.env`: `TELEGRAM_BOT_TOKEN`, `TELEGRAM_CHAT_ID`, `TELEGRAM_API_BASE=https://tg-relay-orlw.layero.app`, `TELEGRAM_RELAY_SECRET`, `IDLE_NOTIFY_MINUTES=5`.
- Клиент включается только если token+chatID+idle-timeout > 0 (в `main()`). `sendTelegramMessage` (notify.go) шлёт заголовок `X-Relay-Secret` и маскирует секреты.
- Вызовы `sendTelegramMessage`: idle-монитор (`runIdleMonitor`/`checkIdleAndNotify`/`buildIdleMessage`) и пуши о смене нод (`pushTelegram`, см. раздел ниже).
- В Gitea: `notifyQueued`, `notifyDropped` (webhook.go) — комментарии в issue, не Telegram.

## Уведомления о смене нод (Mac/RTX)

Пайплайн задачи физически распределён: Mac ведёт architect/reviewer, RTX — scout, лестницу coder и fallback. При каждом реальном переходе этапа оркестратор пушит в Telegram (асинхронно, не блокируя пайплайн).

- Маппинг ролей: `nodeForRole` (notify.go) — architect/reviewer → `nodeMac`; scout/coder-лестница/fallback → `nodeRTX`.
- `nodeTracker` (notify.go): `moveTo(node, stage, freeNode)` пушит только при смене `currentNode` (дедуп: повторный coder на RTX после fast-gate молчит), `fallbackSwitch(primary, fallback)` пушит `⚠️ [RTX Fallback] …` и переводит current на RTX, `finish()` (defer в `processIssue`) пушит `⚪ … Обе ноды свободны.` — НО только когда фабрика реально простаивает: при непустой очереди (`len(o.taskQueue) > 0`) или другом активном воркере (`activeWorkers > 1`, свой слот ещё удерживается) пуш подавляется, иначе он мгновенно теряет актуальность при старте следующей задачи. Кроме того, `finish()` не пушит немедленно, а ждёт `nodeFinishDelay` (3s, фоновая горутина на `reindexWg` с `recover()`, select по `reindexCtx.Done()`) и перепроверяет `activeWorkers == 0 && очередь пуста && !draining` — это закрывает окно «авто-мерж → асинхронный webhook closed → unblockDependents», когда зависимая задача успевает встать в очередь после первого пуша.
- Точки вызова в `processIssue` (pipeline.go): `nt.moveTo` перед scout/architect/coder/reviewer; все четыре `runAgent` получают `nt.fallbackSwitch` как колбэк `onNodeSwitch` — срабатывает в момент реального переключения на fallback-агента на другой ноде (внутри run-замыкания, не после завершения).
- `pushTelegram` (notify.go): гейт `telegramClient == nil || !nodeNotifyEnabled.Load()`, асинхронный через `o.reindexWg.Go` + `recover()`.
- Форматы (PLAN.md): `🔀 [%s] %s/%s #%d (%s) → этап: %s. Нода %s свободна.`; без freeNode — `⚪ %s/%s #%d (%s) — %s. Обе ноды свободны.`; fallback — `⚠️ [RTX Fallback] %s/%s #%d: Mac недоступен, этап %s переключён на RTX.`
- Горячий тумблер: HTTP `GET /notify/nodes` → `on`/`off`; `/notify/nodes/on` и `/notify/nodes/off` (GET+POST) — переключают `nodeNotifyEnabled` (atomic.Bool) и пишут/удаляют файл-флаг. Env: `NODE_NOTIFY_DEFAULT` (по умолчанию true), `NODE_NOTIFY_FLAG_FILE` (по умолчанию `<WORKSPACES_DIR>/.node-notify-disabled`); состояние выключенного переживает рестарт.
- Shell: `ai-notify-on/off/status` в `ai-factory.sh` (curl на 127.0.0.1:8090); задокументированы в README.md (раздел «Shell-команды»). Там же `aistatus` — печатает статус фабрики (running-задачи, этап, нода, очередь, draining; вывод на английском, форматтер — python3).

## Машины и «переключение» RTX ↔ Mac

- Демон по-прежнему single-box: нет failover/lease/`os.Hostname()`, юнит запускается на одной машине. НО в коде появилась карта нод для уведомлений: `nodeMac`/`nodeRTX` + `nodeForRole` (architect/reviewer → Mac; scout/coder/fallback → RTX) — это только маркировка пушей, реальной координации между машинами нет.
- «Работа переезжает с RTX-ноутбука на Mac» = ручная остановка/запуск юнита на другой машине. Состояние локальное (`WORKSPACES_DIR`, in-memory дедуп/статистика сессий); in-flight задача гибнет вместе со старой машиной, queued-задачи отбрасываются при shutdown.
- Если юнит запущен на обеих машинах одновременно — два демона конкурируют за одни и те же вебхуки Gitea; ничего не мешает (для честного dual-machine нужен lock/lease).
- Точки хука для пуша «смена машины»: старт и shutdown — в `main()` (main.go).

## Конвенции и грабли

- Канон промптов ролей opencode — `deploy/opencode/` (`agents/*.md`, `AGENTS.md`, `skills/`): править там, а не в живых `~/.config/opencode/agents/` — шаг 15 `deploy.sh` перезаписывает живые файлы из репозитория (идемпотентно, лишние файлы рядом не трогает). Для точечной синхронизации ролей без полного деплоя — `aisync-roles` в `ai-factory.sh` (тот же sync agents/*.md + AGENTS.md + skills/ и гарантия headless-симлинков).
- Контекст headless-ролей (64k-модели): `opencodeEnv()` (agents.go) выставляет `OPENCODE_DISABLE_PROJECT_CONFIG=1`, `OPENCODE_CONFIG_DIR=~/.config/opencode/headless` (override `OPENCODE_HEADLESS_CONFIG_DIR`; если каталог не создан — одноразовый warn и fallback на глобальный config) и `OPENCODE_CONFIG_CONTENT` с `policies` deny для плагинов `context-mode`, `arkive-compact`, `@opencode-cockpit/subagents` (иначе они раздувают system prompt и tool schemas). В `agents/*.md` жёсткие правила и бюджеты вынесены в системный промпт роли (переживают компакцию); у architect/architect-fallback `steps: 20`, у reviewer/reviewer-fallback `steps: 15`, `webfetch`/`websearch`/`subagent` запрещены.
- Sampling по ролям: `ROLE_SAMPLING` (env, парсится один раз при старте — правки требуют рестарта через `aires-orc`) и `ROLE_SAMPLING_FILE` (JSON, дефолт `~/.local/share/ai-factory/role-sampling.json`, перечитывается перед каждым запуском opencode — hot). Приоритет default < env < file; диапазоны temperature [0,2], top_p (0,1], top_k ≥ 0. Задокументировано в README.md (раздел «5. LLM-провайдер opencode»).
- Брифы (agents.go) ограничены `capRunes`: scout-context, architect plan, feedback и previous findings не раздувают промпт; reviewer получает design intent и прошлые findings, а с итерации 2 — дельта-diff (`collectReviewDeltaDiff`, fallback на полный diff); полный diff сохраняется в `.git/ai-review.diff` воркспейса (не попадает в `git add -A`, инлайн-часть режется только по границам файлов/хунков `truncateDiffAtHunk`). Coder получает только последний блок feedback (ревью/CI/fast-gate заменяются, не накапливаются) плюс отдельный постоянный `[human-review]` для ai-revise (`composeCoderFeedback`).
- `orchestrator.env` gitignored (`*.env` в .gitignore). На стороне Mac нужна своя копия env и исходящий доступ к Layero-релею (прямой api.telegram.org здесь намеренно избегают — вероятно, сетевые ограничения).
- Тесты: `telegramAPIBase` и `nodeFinishDelay` — vars (в main.go, рядом с другими testable-нобами), чтобы тесты указывали на mock-сервер / укорачивали задержку `finish()`; образец — `webhook_test.go`, `push_test.go`, хелпер `setNodeFinishDelay` в `main_test.go`.
- Тестовые хелперы (`main_test.go`): `telegramMock` — `count()`, `last()`, `text(i)`, `path(i)`, `secret(i)`; `newIdleTestOrchestrator(t)` возвращает оркестратор с подключённым mock-Telegram (token `TESTTOKEN`, chat `42`); `newTestOrchestrator(t)` (webhook_test.go:34) — минимальный, GiteaURL недоступен, реиндекс no-op.
- Асинхронные пуши (`reindexWg.Go`): в тестах `newTestOrchestrator`/`newIdleTestOrchestrator` не запускают других горутин на `reindexWg`, поэтому `o.reindexWg.Wait()` даёт детерминированную точку проверки. Порядок прибытия сообщений НЕ является контрактом — сравнивать через `slices.Sort` + `slices.Equal` (множество), не по индексам.
- HTTP-хендлеры тестируются напрямую (`o.handleNodeNotifyOff(rec, httptest.NewRequest(...))`) — mux-обвязка не нужна; образец — webhook_test.go:70.
- Фейковый opencode для тестов `runAgent`: скрипт `#!/bin/sh` с `case "$a" in architect|scout) exit 1 ;; esac`, 0o755, через `o.cfg.OpenCodeBin` (образец — `TestRunOpencodeTimeout` в agent_test.go).
- Наблюдаемость: Нода 3 = `192.168.137.2` (Tempo/Prometheus/Grafana, см. PLAN.md); `GITEA_RUNNER_NAME=node3-ubuntu-runner` (docker-compose.yml:48). Это инфраструктурные ноды CI/мониторинга, НЕ воркеры оркестратора.
- Grafana: дашборды провижинятся из `observability/grafana/provisioning/dashboards/` (`provider.yaml` + `json/ai-factory.json`, Prometheus uid `eg75n6qxv4q2oe`); бакеты `stageDuration` расширены до 3600с (metrics.go). Grafana слушает порт 3001 (3000 — Gitea), admin-пароль в `.env` может расходиться с паролем работающего контейнера.
- Демон запускает opencode (`runOpencode`, agents.go) и индексатор (`runIndexer`, gitea.go) в собственной группе процессов (`Setpgid`); при отмене/таймауте `cmd.Cancel` убивает всю группу SIGKILL (`syscall.Kill(-pid)`), `WaitDelay=3s` — дочерние `--standalone` серверы, `go test`/vitest/MCP-дети не переживают паузу задачи и не осираются.
- Изоляция сессий opencode: оркестратор наследует `OPENCODE_DB` из `orchestrator.env` (дефолт в `deploy.sh` — `~/.local/share/ai-factory/opencode.db`), поэтому headless-агенты не пишут в общую `~/.local/share/opencode/opencode.db` интерактивного opencode. Без этого фоновый `opencode serve --service` после рестарта подхватывает busy-сессии, убитые паузой через SIGKILL, и продолжает дёргать LLM и править воркспейс (инцидент 2026-12-21, issue #60). `deploy.sh` создаёт каталог и дописывает `OPENCODE_DB` в существующий `orchestrator.env`, если её там нет.
- Код демона разложен по 8 файлам пакета main (см. «Раскладка»); перед правками искать по именам функций grep'ом, номера строк не указывать — они плывут.
