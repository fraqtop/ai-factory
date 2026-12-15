Задача: Реализовать в оркестраторе AI-фабрики (`/home/fraq/projects/ai-factory/orchestrator/main.go`) механизм ручной паузы текущей задачи по метке `ai-paused` и возобновления работы с подливанием свежего `origin/main` при возврате метки `ai-ready`.

Выполни шаги строго последовательно в директории `/home/fraq/projects/ai-factory/orchestrator`:

### Шаг 1. Добавить константы новой метки `ai-paused`
В блоке констант меток рядом с `labelAINoChanges` добавь:
- `labelAIPaused = "ai-paused"`
- `colorAIPaused = "#d4c5f9"`
- `descAIPaused  = "Task paused by human; workspace and branch are preserved."`

### Шаг 2. Добавить механизм отмены активных задач в `struct orchestrator`
1. В структуру `orchestrator` добавь поля:
   ```go
   cancelsMu sync.Mutex
   cancels   map[string]context.CancelFunc
   ```
2. Добавь три потокобезопасных метода у `*orchestrator`:
   - `setCancel(key string, fn context.CancelFunc)` — сохраняет `fn` в `o.cancels[key]` (с ленивой инициализацией мапы).
   - `delCancel(key string)` — удаляет `key` из `o.cancels`.
   - `abortTask(key string) bool` — достаёт `fn` по `key`, вызывает `fn()`, если найдена, и возвращает `true`/`false`.

### Шаг 3. Обработать `ai-paused` и автоматическое снятие `ai-paused` в `handleWebhook`
В `handleWebhook` после проверки `payload.Action != "label_updated"` и декодирования `payload`:
1. Заранее вычисли `owner`, `repo`, `index := int64(payload.Issue.Number)` и `key := fmt.Sprintf("%s/%s#%d", owner, repo, index)`.
2. При обходе `payload.Issue.Labels` дополнительно отслеживай `hasPaused` (`l.Name == labelAIPaused`).
3. Если `hasPaused && !hasReady`:
   - Вызови `o.abortTask(key)`. Если вернуло `true`, залогируй `slog.Info("task paused via webhook", "key", key)`.
   - Ответь `w.WriteHeader(http.StatusOK)` и сделай `return` (чтобы задача не ставилась в очередь повторно, пока на ней висит `ai-paused`).
4. Если одновременно присутствуют `hasPaused && hasReady` (пользователь нажал `ai-ready`, не снимая `ai-paused` вручную):
   - Не блокируй постановку в очередь, а в начале `processIssue` (там, где снимается `ai-ready` и ставится `ai-in-progress`) также гарантированно создай через `ensureLabel` и сними метку `labelAIPaused` с задачи (`removeIssueLabel`), если она была установлена.

### Шаг 4. Привязать отменяемый контекст в `runTask` и реализовать `pauseIssue`
1. В `runTask` вместо передачи `context.Background()` в `o.processIssue` создай:
   ```go
   taskCtx, cancel := context.WithCancel(context.Background())
   o.setCancel(key, cancel)
   defer o.delCancel(key)
   defer cancel()
   ```
   И передай `taskCtx` в `o.processIssue(...)`.
2. Если `o.processIssue` вернул ошибку и `errors.Is(err, context.Canceled)`:
   - Не вызывай `failIssue` и не засчитывай задачу как `failed`.
   - Вызови новую функцию `pauseIssue(context.Background(), client, o.cfg, t.owner, t.repo, t.index)` и заверши `runTask`.
3. Реализуй функцию `pauseIssue(ctx context.Context, client *codegitea.Client, cfg config, owner, repo string, index int64)`:
   - **Не вызывай** `removeWorkspace` (воркспейс должен сохраниться на диске).
   - Вызови `removeInProgressLabel(ctx, client, owner, repo, index)`.
   - Убедись, что метка `labelAIPaused` создана (`ensureLabel`), и добавь её на Issue (`addIssueLabel`).
   - Оставь комментарий на Issue через `commentIssue`:
     `"⏸️ Задача поставлена на паузу. Воркспейс и ветка сохранены; поставьте ai-ready для продолжения."`

### Шаг 5. Сохранение прогресса ветки и подливание `origin/main` в `prepareWorkspace`
Обнови `prepareWorkspace` так, чтобы при повторном запуске задачи (после паузы или доработки CI в `main`) накопленные в ветке `ai/issue-<N>` коммиты не затирались:
1. Если директория `ws` отсутствует — сделай `git clone cloneURL ws`.
2. Если директория `ws` уже существует — сделай только `git fetch --prune origin` (без `git reset --hard origin/main`).
3. Проверь, существует ли уже ветка задачи:
   - Сначала проверь локальную ветку (`git rev-parse --verify branch`) или удалённую (`git rev-parse --verify origin/branch`).
   - Если ветка `origin/branch` существует: переключись на неё `git checkout -B branch origin/branch`. Если есть только локальная `branch` — сделай `git checkout branch`.
   - Затем выполни слияние свежего `main`: `git merge --no-edit origin/main`.
   - Если `git merge` вернул ошибку (конфликт слияния): выполни `git merge --abort` и пересоздай ветку чисто от `origin/main` (`git checkout -B branch origin/main`), залогировав предупреждение через `slog.Warn`.
   - Если ни локальной, ни удалённой ветки `branch` ещё нет — создай её от `origin/main`: `git checkout -B branch origin/main`.

### Шаг 6. Проверка и сборка
1. Отформатируй код: `gofmt -w main.go`.
2. Прогони проверки и тесты: `go vet ./... && go test -race ./...`.
3. Собери бинарник оркестратора: `go build -o ../bin/orchestrator .`.
4. Не выполняй `git commit` и не перезапускай `systemd`-сервис сам — только выведи отчёт об изменениях.
