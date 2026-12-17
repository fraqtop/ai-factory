Задача: Реализовать в `/home/fraq/projects/ai-factory/cmd/orchestrator/main.go` защиту от работы над заблокированными задачами (зависимости Issue в Gitea) с автоматической разблокировкой после закрытия блокирующих задач.

Выполни изменения последовательно в `/home/fraq/projects/ai-factory`:

### Шаг 1. Добавить константы метки `ai-blocked`
В блоке констант меток (рядом с `labelAIPaused`) добавь:
```go
labelAIBlocked = "ai-blocked"
colorAIBlocked = "#e99695"
descAIBlocked  = "Task is blocked by open dependency issues; will auto-start when resolved."
```
В начале `processIssue`:
- Добавь `labelAIBlocked` в список `ensureLabel`.
- При старте задачи (там, где снимаются `ai-ready`, `ai-simple` и `ai-paused`) также best-effort сними `labelAIBlocked` (`removeIssueLabel`), если она стояла.

### Шаг 2. Автозакрытие Issue при мерже PR (`buildPRBody`)
В функции `buildPRBody` добавь параметр `index int64` (и передай его в вызове внутри `finalize`) и вставь в самое начало тела PR строку:
`Closes #%d`
(чтобы при нажатии Merge в Gitea автоматически закрывалась связанная Issue и отправлялся вебхук `issues` с `action == "closed"`).

### Шаг 3. Проверка открытых зависимостей (`getOpenDependencies`)
Реализуй функцию `getOpenDependencies(ctx context.Context, cfg config, owner, repo string, index int64) ([]int64, error)`:
1. Сделай HTTP `GET` запрос с таймаутом 10 секунд и заголовком `Authorization: token <cfg.GiteaToken>` на:
   `<GiteaURL>/api/v1/repos/<owner>/<repo>/issues/<index>/dependencies`
2. Если статус ответа не `200 OK` (например, `404`), верни ошибку (вызывающий код залогирует предупреждение и не будет блокировать задачу при сбое API).
3. Распарси JSON-массив объектов с полями `number int64` и `state string`.
4. Верни отсортированный по возрастанию срез `number` всех задач, у которых `state == "open"`.

### Шаг 4. Блокировка задачи на входе в `processIssue`
В `processIssue` сразу после переключения меток (снятия `ai-ready` и установки `ai-in-progress`) и **до** `prepareWorkspace`:
1. Вызови `openDeps, err := getOpenDependencies(ctx, o.cfg, owner, repo, index)`.
2. Если `err != nil` — залогируй `slog.Warn("check dependencies failed, continuing", "issue", index, "error", err)`.
3. Если `len(openDeps) > 0`:
   - Сними `ai-in-progress` (`removeInProgressLabel`).
   - Повесь `ai-blocked` (`addIssueLabel` с `labelIDs[labelAIBlocked]`).
   - Оставь комментарий через `commentIssue`:
     `fmt.Sprintf("⏳ Задача заблокирована открытыми зависимостями (%s). Запустится автоматически после их закрытия.", formatIssueRefs(openDeps))`
     (где `formatIssueRefs` форматирует номера как `#12, #15`).
   - Установи `outcomeRecorded = true` (чтобы `defer` не засчитал блокировку в метрику `failed`) и верни `nil`.

### Шаг 5. Авторазблокировка при закрытии Issue (`handleWebhook` + `unblockDependents`)
1. В `handleWebhook` в блоке `event == "issues"`:
   - После декодирования `payload`, если `payload.Action == "closed"`:
     - Проверь `owner` и `repo` (если пустые — `400 Bad Request`).
     - Если `o.draining.Load()` — ответь `503 Service Unavailable`.
     - Ответь `w.WriteHeader(http.StatusAccepted)` и запусти в фоне через `o.reindexWg.Go(...)` (с `recover()`) вызов `o.unblockDependents(o.reindexCtx, owner, repo)`.
2. Реализуй `unblockDependents(ctx context.Context, owner, repo string)`:
   - Запроси открытые задачи с меткой `ai-blocked`:
     `GET <GiteaURL>/api/v1/repos/<owner>/<repo>/issues?state=open&labels=ai-blocked`
   - Для каждой найденной Issue проверь `openDeps, err := getOpenDependencies(ctx, o.cfg, owner, repo, issue.Number)`.
   - Если `err == nil && len(openDeps) == 0`:
     - Сними метку `ai-blocked` (`removeIssueLabel`).
     - Повесь метку `ai-ready` (`addIssueLabel` — это само отправит вебхук `label_updated` и поставит задачу в очередь).
     - Оставь комментарий: `"🔓 Все блокирующие задачи закрыты — ставлю задачу в очередь AI-фабрики."`

### Шаг 6. Проверка и сборка
1. Отформатируй код: `gofmt -w cmd/orchestrator/main.go`.
2. Добавь юнит-тесты в `cmd/orchestrator/main_test.go` (с `httptest.NewServer`) на `getOpenDependencies`, блокировку задачи при открытых зависимостях и `unblockDependents`.
3. Выполни `go vet ./... && go test -race ./...` и собери бинарник `go build -o bin/orchestrator ./cmd/orchestrator`.
4. Не выполняй `git commit` и не перезапускай `systemd`.



