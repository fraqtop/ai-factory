Задача: Оптимизировать индексатор (`/home/fraq/projects/ai-factory/cmd/indexer/main.go`) и его запуск в оркестраторе (`/home/fraq/projects/ai-factory/cmd/orchestrator/main.go`), чтобы фоновая ре-индексация после мержа в `main` работала быстро, не вызывала фризов ОС и не перегружала диск при обновлении HNSW-индекса `pgvector`.

Выполни шаги строго последовательно в `/home/fraq/projects/ai-factory`:

### Шаг 1. Оптимизировать батчинг, чтение файлов и лимиты в `cmd/indexer/main.go`
1. Уменьши дефолтный размер батча эмбеддингов `batchEmbedSize` с `32` до `8` (чтобы в 4 раза снизить пик потребления RAM в Ollama/`bge-m3`).
2. Уменьши `hashWorkers` с `4` до `2`, чтобы снизить конкуренцию за дисковый I/O и память при чтении файлов.
3. Добавь CLI-флаги для тонкой настройки без пересборки:
   - `--batch-size` (int, по умолчанию `8`)
   - `--batch-delay` (duration, по умолчанию `150ms`)
   - `--max-file-bytes` (int64, по умолчанию `262144` — 256 KiB)
4. В `buildPendingChunks` перед чтением файла проверяй `os.Stat` (или `d.Info()`): если размер файла превышает `maxFileBytes`, пропускай его (логируя `slog.Debug("skipping oversized file", ...)` и увеличивая счётчик `skipped`).
5. В цикле отправки батчей в `run` добавь паузу `batchDelay` между последовательными вызовами `e.embedBatch` (учитывая отмену `ctx.Done()` через `select`), чтобы планировщик ОС и Docker-контейнеры получали кванты CPU/GPU без фризов.

### Шаг 2. Ускорить обновление HNSW-индекса в транзакции PostgreSQL (`cmd/indexer/main.go`)
1. В `run` сразу после `tx, err := pool.Begin(ctx)` выполни в рамках транзакции две настройки PostgreSQL (через `tx.Exec` или в начале `pgx.Batch`):
   ```sql
   SET LOCAL maintenance_work_mem = '256MB';
   SET LOCAL synchronous_commit = off;
   ```
   Это ускорит вставку в граф HNSW в памяти и уберёт лишние ожидания `fsync` WAL на диске.
2. Замени грубое удаление всех чанков изменённого файла перед вставкой на точечный `UPSERT` + удаление только исчезнувших символов (`symbol_name`):
   - Убери `DELETE FROM code_chunks WHERE repo_name = $1 AND file_path = $2` перед циклом `upsertSQL`.
   - Выполняй `upsertSQL` (`INSERT ... ON CONFLICT (repo_name, file_path, symbol_name) DO UPDATE ...`) для всех текущих чанков файла.
   - После цикла `upsertSQL` для файла собери срез актуальных `symbolNames := make([]string, len(fw.fi.chunks))` и поставь в `batch.Queue` запрос, удаляющий только удалённые или переименованные символы этого файла:
     ```sql
     DELETE FROM code_chunks
     WHERE repo_name = \$1 AND file_path = \$2 AND symbol_name <> ALL(\$3::text[])
     ```
     *(Если `len(fw.fi.chunks) == 0`, оставляй полный `DELETE FROM code_chunks WHERE repo_name = $1 AND file_path = $2`, чтобы очистить пустой файл).*

### Шаг 3. Понизить приоритет CPU и I/O при запуске `indexer` из `cmd/orchestrator/main.go`
В функции `runIndexer` в `cmd/orchestrator/main.go` запускай `bin` через `nice -n 15 ionice -c 3`:
```go
cmd := exec.CommandContext(ctx, "nice", "-n", "15", "ionice", "-c", "3", bin, "--repo", repo, "--dir", dir)
```

### Шаг 4. Проверка и сборка
1. Отформатируй код: `gofmt -w cmd/indexer/main.go cmd/orchestrator/main.go`.
2. Обнови и добавь юнит-тесты в `cmd/indexer/main_test.go`:
   - проверка пропуска файлов больше `maxFileBytes`;
   - проверка работы `--batch-size`;
   - проверка формирования батча запросов в БД (наличие `SET LOCAL`, `upsertSQL` и точечного `DELETE ... symbol_name <> ALL`).
3. Выполни `go vet ./... && go test -race ./...`.
4. Собери оба бинарника:
   - `go build -o bin/indexer ./cmd/indexer`
   - `go build -o bin/orchestrator ./cmd/orchestrator`
5. Не выполняй `git commit` и не перезапускай `systemd`.


