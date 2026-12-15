Внеси две небольшие правки в `/home/fraq/projects/ai-factory/orchestrator/main.go`:

1. **Учёт `ai-simple` при возобновлении задачи после паузы (`handleWebhook`):**
   Замени условие перехвата паузы:
   `if hasPaused && !hasReady`
   на:
   `if hasPaused && !hasReady && !hasSimple`
   (чтобы добавление `ai-simple` без `ai-ready` на приостановленной задаче также снимало `ai-paused` и возобновляло пайплайн).

2. **Очистка висячего `.git/index.lock` при возобновлении воркспейса (`prepareWorkspace`):**
   В функции `prepareWorkspace` в ветке `else` (когда директория `ws` уже существует) перед вызовом `runGit(..., "fetch", "--prune", "origin")` добавь:
   `_ = os.Remove(filepath.Join(ws, ".git", "index.lock"))`
   (на случай, если предыдущий запуск был прерван сигналом во время выполнения `git` и оставил лок-файл).

После правок выполни `gofmt -w main.go`, `go test -race ./...` и `go build -o ../bin/orchestrator .`. Не делай `git commit` и не перезапускай `systemd`.

