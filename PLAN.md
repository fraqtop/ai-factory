Задача: Добавить в оркестратор (`/home/fraq/projects/ai-factory/orchestrator/main.go`) два улучшения цикла разработки:
1. 3-ступенчатую лестницу эскалации кодеров без привязки к конкретным именам моделей (`coder` -> `coder-mid` -> `coder-heavy`).
2. Read-only Fast Gate (`gofmt -l` + `go vet ./...` по всем Go-модулям репозитория) перед `git push`, чтобы не запускать тяжёлый Docker CI на коде с ошибками компиляции, статического анализа или форматирования.

Выполни шаги последовательно в `/home/fraq/projects/ai-factory/orchestrator`:

### Шаг 1. Добавить функцию выбора агента кодера `selectCoderAgent(iteration int) string`
1. Реализуй функцию:
   - `iteration <= 1` -> `"coder"`
   - `iteration == 2` -> `"coder-mid"`
   - `iteration >= 3` -> `"coder-heavy"`
2. В `processIssue` внутри цикла `for iteration := 1; iteration <= o.cfg.MaxReviewLoops; iteration++`:
   - Выбирай `coderAgent := selectCoderAgent(iteration)` и передавай его в `runOpencode(ctx, o.cfg.OpenCodeBin, ws, coderAgent, coderBrief)`.
   - Укажи имя агента в комментарии к задаче при запуске итерации (например: `💻 Запускаю кодера (итерация %d, уровень: %s).`).

### Шаг 2. Добавить read-only Fast Gate `runFastGate(ctx context.Context, ws string) (string, bool)`
Оркестратор НЕ должен сам менять файлы (`gofmt -w` запрещён) — только проверять их до `git push`:
1. Пройди по директории `ws` (`filepath.WalkDir`, пропуская `.git` и `vendor`) и найди все директории, содержащие файл `go.mod` (это поддержит как одномодульные репозитории, так и многомодульные вроде `store`).
2. Если `go.mod` не найдены — верни `"", true`.
3. Для каждой директории с `go.mod`:
   - Запусти `gofmt -l .` (read-only проверка форматирования). Если вывод не пустой — добавь в отчёт список неотформатированных файлов с указанием директории модуля и подсказкой запустить `gofmt -w`.
   - Запусти `go vet ./...` (с таймаутом 30 секунд). Если команда вернула ошибку — добавь её вывод в отчёт об ошибках.
4. Если были ошибки хотя бы в одном модуле — верни сформированный текст ошибок и `false`. Если всё чисто — верни `"", true`.

### Шаг 3. Встроить Fast Gate перед `git push` в `processIssue`
В `processIssue` после `resolveCoderResult` (когда `changed == true`), но **строго до** `runGit(..., "push", ...)`:
1. Вызови `gateFeedback, passed := runFastGate(ctx, ws)`.
2. Если `!passed`:
   - Залогируй `slog.Warn("fast gate failed, skipping push and CI", "iteration", iteration)`.
   - Если `iteration >= o.cfg.MaxReviewLoops`: заверши задачу через `markFailed(ctx, client, o.cfg, owner, repo, index, "исчерпаны попытки: код не прошёл локальную проверку gofmt/go vet")`.
   - Иначе: отправь комментарий через `commentIssue`: `⚡ Локальная проверка (gofmt / go vet) не пройдена — пропускаю CI и возвращаю кодеру (итерация %d).`, добавь `"\n[fast-gate]\n" + gateFeedback + "\n"` в `feedback` и сделай `continue` (переход к следующей итерации без лишнего `git push`).

### Шаг 4. Проверка и сборка
1. Отформатируй код: `gofmt -w main.go`.
2. Добавь юнит-тесты в `main_test.go` на `selectCoderAgent` и `runFastGate` (проверка на временной директории с валидным и неотформатированным Go-модулем, с проверкой, что файл на диске не модифицируется).
3. Выполни `go vet ./... && go test -race ./...` и собери `go build -o ../bin/orchestrator .`.
4. Не выполняй `git commit` и не перезапускай `systemd`.



