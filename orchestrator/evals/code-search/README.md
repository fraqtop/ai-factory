# Evaluation harness: code-search

Офлайн-harness для оценки качества семантического поиска `code-search` по
золотому набору задач (golden set). Для каждого запроса в датасете известны
файлы, которые поиск должен вернуть; harness считает метрики ранжирования и
показывает, какие файлы не попали в результат.

Harness использует тот же Go-пакет `internal/codesearch`, что и MCP-сервер
`search_codebase`: запрос эмбеддится моделью `bge-m3`, затем ищутся ближайшие
чанки в PostgreSQL/pgvector (`code_chunks`). То есть проверяется реальный путь
поиска, а не отдельная копия логики.

> Это метрика **качества поиска**, а не доказательство пользы для агента. Она не
> измеряет, открыл ли агент найденный файл, сколько шагов/токенов потратил и чем
> закончилась задача. Для оценки реальной пользы нужны трассировка
> `opencode.db` и A/B-прогоны пайплайна с MCP и без него.

## Оглавление

1. [Быстрый старт](#быстрый-старт)
2. [Требования](#требования)
3. [Флаги и коды возврата](#флаги-и-коды-возврата)
4. [Датасеты](#датасеты)
5. [Как работает поиск под капотом](#как-работает-поиск-под-капотом)
6. [Как читать текстовый отчёт](#как-читать-текстовый-отчёт)
7. [Метрики: определения и формулы](#метрики-определения-и-формулы)
8. [Интерпретация результатов](#интерпретация-результатов)
9. [JSON-вывод](#json-вывод)
10. [Текущий baseline](#текущий-baseline)
11. [Как пополнять golden set](#как-пополнять-golden-set)
12. [Ограничения](#ограничения)
13. [Траблшутинг](#траблшутинг)
14. [Разработка и тесты](#разработка-и-тесты)

## Быстрый старт

Запускать из директории `orchestrator`:

```sh
cd /home/fraq/projects/ai-factory/orchestrator

# Основной датасет с англоязычными запросами по описаниям issues
go run ./cmd/eval-search -dataset evals/code-search/store-issues.json

# Датасет с сырыми русскими заголовками issues
go run ./cmd/eval-search -dataset evals/code-search/store-titles.json

# Подробный вывод: запрос и top-k результаты по каждой задаче
go run ./cmd/eval-search -dataset evals/code-search/store-issues.json -verbose

# Машиночитаемый отчёт
go run ./cmd/eval-search -dataset evals/code-search/store-issues.json -format json > /tmp/search-eval.json
```

Собрать отдельный бинарник:

```sh
cd /home/fraq/projects/ai-factory/orchestrator
go build -o ../bin/eval-search ./cmd/eval-search

# пример запуска собранного бинарника из orchestrator/
../bin/eval-search -dataset evals/code-search/store-issues.json
```

Проверить один произвольный запрос можно, создав датасет из одной задачи (см.
[формат датасета](#формат-датасета)).

## Требования

Нужен работающий стек `ai-factory`:

- PostgreSQL с таблицей `code_chunks` и pgvector;
- Ollama с моделью `bge-m3`;
- проиндексированный репозиторий, имя которого указано в поле `repo` датасета.

Адреса и модель по умолчанию совпадают с `mcp-search`:

| Компонент | Значение по умолчанию |
|---|---|
| Ollama embeddings | `http://127.0.0.1:11434/v1/embeddings` |
| PostgreSQL | `postgres://factory:factory_secret_password@localhost:5432/factory_db` |
| Модель эмбеддингов | `bge-m3` (размерность 1024) |
| Имя репозитория | берётся из `repo` в датасете |

Harness выполняет только чтение из `code_chunks` и не изменяет индекс.
Эмбеддинги запросов отправляются в Ollama последовательно, по одному запросу на
задачу. HTTP-клиент имеет таймаут 5 минут на запрос; общий контекст отменяется
по `Ctrl-C`/`SIGTERM`.

## Флаги и коды возврата

```text
Usage of eval-search:
  -database-url string
        PostgreSQL connection URL
        (default "postgres://factory:factory_secret_password@localhost:5432/factory_db")
  -dataset string
        path to evaluation dataset JSON (required)
  -depth int
        number of chunks fetched for ceiling recall (limit-50) (default 50)
  -format string
        output format: text or json (default "text")
  -limit int
        evaluated result window in chunks (1-50) (default 8)
  -ollama-url string
        Ollama embeddings endpoint
        (default "http://127.0.0.1:11434/v1/embeddings")
  -verbose
        include per-task queries and top results in text output
```

| Флаг | По умолчанию | Описание |
|---|---|---|
| `-dataset` | — | Путь к JSON-файлу датасета. Обязателен. |
| `-limit` | `8` | Размер окна результатов, которое оценивается как ответ MCP. Допустимо `1..50`. По умолчанию совпадает с `limit` инструмента `search_codebase`. |
| `-depth` | `50` | Сколько чанков запросить у поиска для оценки потолка `recall@depth`. Должно быть `limit <= depth <= 50`. |
| `-format` | `text` | `text` — человекочитаемый отчёт; `json` — машиночитаемый отчёт. |
| `-verbose` | `false` | Добавляет в текстовый отчёт запрос и top-`limit` результаты по каждой задаче. На JSON не влияет. |
| `-ollama-url` | см. таблицу выше | Endpoint эмбеддингов, совместимый с OpenAI `/v1/embeddings`. |
| `-database-url` | см. таблицу выше | Строка подключения PostgreSQL. |

Поиск всегда запрашивается на глубину `depth`; метрики `@limit` считаются по
первым `limit` чанкам, а `recall@depth` — по всем полученным чанкам. Это
позволяет за один прогон увидеть и качество реального окна MCP, и потолок, если
увеличить лимит или улучшить ранжирование.

Коды возврата:

| Код | Когда |
|---:|---|
| `0` | Прогон завершён, отчёт выведен. Низкие метрики не являются ошибкой процесса. |
| `1` | Ошибка выполнения: не удалось прочитать/провалидировать датасет, подключиться к PostgreSQL, получить эмбеддинг, выполнить поиск или в задаче не осталось ни одного проиндексированного ожидаемого файла. |
| `2` | Ошибка аргументов командной строки/usage: отсутствует `-dataset`, неверный диапазон `limit`/`depth`, неизвестный формат и т. п. |

## Датасеты

### Текущие датасеты

В `evals/code-search/` лежат два датасета для репозитория `store`:

- **`store-issues.json`** — 10 запросов на английском, сформулированных по
  описаниям issues #1–#7, #19, #22, #26. Это имитация осмысленного запроса
  агента, который понимает задачу. Ожидаемые файлы — затронутые исправлением
  исходники (и связанные с ними файлы в multi-service задачах).
- **`store-titles.json`** — 10 сырых заголовков тех же issues на русском, без
  переформулировки и без контекста тела issue. Показывает, как поиск справляется
  с короткими «как есть» формулировками.

Особенности golden set:

- В `store-issues.json` для issue #26 включены только проиндексированные файлы
  `*/internal/kafka/group.go`; изменения в `.gitea/workflows/ci.yml`,
  `infra/docker-compose.ci.yml` и `Dockerfile` индекс не содержит.
- В датасетах перечислены только файлы, реально присутствующие в индексе на
  момент замера. Если добавить в `expected_files` файл, которого нет в индексе,
  harness покажет `warn` и исключит его из знаменателя recall (см. ниже).
- Ground truth для задач брался из фактически изменённых файлов (merge-diff
  исправления) и описаний issues «Затронутые файлы».

### Формат датасета

```json
{
  "name": "store-issues",
  "repo": "store",
  "tasks": [
    {
      "id": "issue-7-parse-cursor-id-validation",
      "query": "parseCursor does not validate the id part of the cursor",
      "expected_files": [
        "notification-service/internal/repository/notification_repository.go",
        "order-service/internal/repository/order_repository.go",
        "payment-service/internal/repository/payment_repository.go"
      ]
    }
  ]
}
```

Поля:

| Поле | Тип | Описание |
|---|---|---|
| `name` | string | Непустое имя датасета, выводится в заголовке и JSON. |
| `repo` | string | Имя репозитория в `code_chunks.repo_name`, по которому фильтруется поиск и проверяются ожидаемые файлы. |
| `tasks` | array | Непустой список задач. |
| `tasks[].id` | string | Уникальный непустой идентификатор задачи. |
| `tasks[].query` | string | Непустой поисковый запрос. Может быть на русском или английском. |
| `tasks[].expected_files` | string[] | Непустой список путей относительно корня репозитория. Пути должны быть в точности такими же, как `code_chunks.file_path` (с разделителем `/`), без `./`, абсолютных путей и дублей. |

Правила валидации:

- обязательны `name`, `repo`, минимум одна задача;
- `id` задач не должны повторяться;
- `query` не может быть пустым после `TrimSpace`;
- `expected_files` не может быть пустым, содержать пустые строки, пробелы по
  краям, абсолютные пути, неочищенные пути (`./a.go`, `a//b.go`) или дубликаты;
- ошибка валидации завершает запуск до обращения к базе и Ollama.

### Ожидаемые файлы и индекс

Индексер кладёт в `code_chunks` файлы расширений `.go`, `.proto`, `.sql`, `.md`.
Файлы вроде `.yml`, `Dockerfile`, `.json` в индекс не попадают.

Для каждого ожидаемого файла harness проверяет наличие в индексе
репозитория `repo`:

- если файл есть в индексе, он входит в `indexed_expected` и участвует в
  `recall`/`precision`/`hit`;
- если файла нет, он попадает в `unindexed_expected`, выводится как `warn`, и
  **не входит в знаменатель recall** (иначе метрика штрафовала бы поиск за то,
  чего физически нет в индексе);
- если после фильтрации в задаче не осталось ни одного ожидаемого файла в
  индексе, выполнение завершается ошибкой с идентификатором задачи.

Это важно при сравнении прогонов: если индекс устарел, часть ожидаемых файлов
может неожиданно оказаться в `unindexed_expected`. Перед сравнением убедитесь,
что репозиторий переиндексирован на нужном коммите.

## Как работает поиск под капотом

1. Датасет загружается и валидируется.
2. Harness подключается к PostgreSQL, проверяет `Ping` и читает список
   уникальных `file_path` репозитория из `code_chunks`.
3. Для каждой задачи:
   1. текст `query` отправляется в Ollama эмбеддингов (`bge-m3`, 1024 измерения);
   2. в PostgreSQL выполняется nearest-neighbour запрос по косинусному расстоянию
      с фильтром `WHERE repo_name = $2 ORDER BY embedding <=> $1 LIMIT depth`;
   3. возвращаются `repo_name`, `file_path`, `symbol_name`, `content` и
      similarity (`1 - cosine_distance`);
   4. первые `limit` чанков считаются окном ответа MCP, все `depth` чанков —
      глубиной для потолка.
4. Метрики агрегируются в сводку; отчёт выводится в `text` или `json`.

Harness не запускает MCP-сервер по stdio и не парсит его текстовый формат: он
импортирует тот же Go-пакет `internal/codesearch`, что и `mcp-search`. Поэтому
изменения в SQL/эмбеддингах/нормализации лимита автоматически влияют и на
harness, и на MCP.

## Как читать текстовый отчёт

### Заголовок

```text
Code-search evaluation: store-issues
repository: store | model: bge-m3 | limit: 8 | depth: 50
```

- `Code-search evaluation` — поле `name` датасета;
- `repository` — имя репозитория в индексе;
- `model` — модель эмбеддингов (`bge-m3`);
- `limit` — оцениваемое окно чанков (как `limit` в MCP);
- `depth` — глубина выборки для потолка `recall@depth`.

### Строка задачи

```text
  issue-1-offset-tracker
    hit@8=true recall@8=1.00 precision@8=0.43 first_rank=5 distinct=7 recall@50=1.00
```

| Поле | Что означает |
|---|---|
| `hit@8=true` | В первых 8 чанках есть хотя бы один чанк из ожидаемого файла. |
| `recall@8=1.00` | Все ожидаемые файлы (100%) нашлись среди разных файлов первых 8 чанков. |
| `precision@8=0.43` | Из 7 разных файлов в top-8 три ожидаемых: `3/7 = 0.43`. |
| `first_rank=5` | Первый ожидаемый чанк стоит на 5-м месте в списке чанков (1-based). `-` означает, что попадания в top-`limit` нет. |
| `distinct=7` | В top-8 встретилось 7 разных файлов; один слот занят повторным чанком того же файла. |
| `recall@50=1.00` | Если смотреть все 50 полученных чанков, находятся все ожидаемые файлы. |

Дополнительные строки под задачей:

```text
    missing@8: notification-service/internal/db/db.go
```

— ожидаемые проиндексированные файлы, которые не попали в первые `limit`
чанков. Полезно, чтобы сразу понять, чего именно не хватило в окне MCP.

```text
    warn: not in index (excluded from recall): .gitea/workflows/ci.yml
```

— файлы из `expected_files`, которых нет в `code_chunks` для этого репозитория.
Они исключены из расчёта recall; это сигнал проверить свежесть индекса или
список ожидаемых файлов.

### Verbose-вывод

С `-verbose` под задачей печатаются запрос и top-`limit` чанков:

```text
    query: OffsetTracker commits offset past an unhandled record when processing and DLQ publish fail; ...
    1. PROBLEMS.md :: chunk_1 (0.7013)
    2. order-service/internal/consumer/consumer_test.go :: TestTrackerSeenAnchorsBaseForFailedFirstRecord (0.6672)
    3. payment-service/internal/consumer/consumer_test.go :: TestTrackerSeenAnchorsBaseForFailedFirstRecord (0.6648)
    4. notification-service/internal/consumer/consumer_test.go :: TestTrackerSeenAnchorsBaseForFailedFirstRecord (0.6648)
    5. order-service/internal/consumer/consumer.go :: OffsetTracker.handled (0.6571)  <-- HIT
    6. notification-service/internal/consumer/consumer.go :: OffsetTracker.handled (0.6571)  <-- HIT
    7. payment-service/internal/consumer/consumer.go :: OffsetTracker.handled (0.6571)  <-- HIT
    8. payment-service/internal/consumer/consumer_test.go :: TestDeadLetterPublishFailureKeepsOffsetUncommitted (0.6568)
```

- формат строки: `ранг. file_path :: symbol_name (similarity)`;
- `<-- HIT` помечает чанки из ожидаемых файлов;
- similarity — косинусное сходство (`1 - distance`), только для ориентира;
  метрики считаются по рангу, не по порогу similarity;
- видно, почему `first_rank=5`, хотя нужные файлы попали в top-8, и что
  документация/тесты занимают верхние позиции.

### Сводка (Summary)

```text
Summary:
  tasks: 10
  hit@8: 8/10 (80.0%)
  recall@8: 0.733
  precision@8: 0.222
  MRR: 0.423
  avg distinct files in top-8: 6.7
  recall@50: 1.000
  top-8 chunk mix: source 47 (58.8%), tests 22 (27.5%), docs 11 (13.8%)
```

| Поле | Как считается |
|---|---|
| `tasks` | Число задач в датасете. |
| `hit@limit` | Доля задач, где в top-`limit` есть хотя бы один ожидаемый файл; в скобках процент. |
| `recall@limit` | Среднее по задачам от `|ожидаемые ∩ найденные разные файлы в top-limit| / |проиндексированные ожидаемые|`. |
| `precision@limit` | Среднее по задачам от `найденные ожидаемые разные файлы / все разные файлы в top-limit`. |
| `MRR` | Среднее reciprocal rank по задачам: `1 / first_chunk_rank`, или `0` при промахе. |
| `avg distinct files in top-limit` | Сколько в среднем разных файлов в окне из `limit` чанков. Если заметно меньше `limit`, слоты занимают дубли. |
| `recall@depth` | Среднее по задачам recall на всей глубине `depth` (потолок текущего запроса/индекса). |
| `tasks with unindexed expected files` | Появляется только если такие задачи есть; счётчик задач с `warn`. |
| `top-limit chunk mix` | Доли всех чанков из top-`limit` по всем задачам: исходники, тесты, документация. |

Средние `recall`, `precision`, `MRR` — макро-усреднение по задачам (каждая
задача имеет одинаковый вес), а не агрегация всех чанков в один пул. `chunk mix`
агрегируется по всем чанкам всех задач.

## Метрики: определения и формулы

Обозначения для одной задачи:

- `E_total` — все файлы из `expected_files`;
- `E_indexed = E_total ∩ файлы репозитория в индексе`;
- `R_limit` — первые `limit` чанков, возвращённых поиском;
- `D_limit` — множество разных файлов в `R_limit` (в порядке первого появления);
- `D_depth` — множество разных файлов среди всех `depth` чанков;
- `F_limit = E_indexed ∩ D_limit`, `F_depth = E_indexed ∩ D_depth`.

| Метрика | Формула / смысл |
|---|---|
| `hit@limit` | `1`, если `|F_limit| > 0`, иначе `0`. В тексте — `true`/`false`. |
| `recall@limit` | `|F_limit| / |E_indexed|`. Доля ожидаемых файлов, найденных в top-`limit`. |
| `precision@limit` | `|F_limit| / |D_limit|`, если `D_limit` не пусто, иначе `0`. Доля ожидаемых среди разных файлов в top-`limit`. |
| `first_chunk_rank` | 1-based позиция первого чанка, чей файл ∈ `E_indexed`; `0`/`-` при промахе. |
| `first_file_rank` | 1-based позиция первого ожидаемого файла в `D_limit` (после дедупликации). В тексте не печатается, есть в JSON. |
| `reciprocal_rank` | `1 / first_chunk_rank`, или `0` при промахе. `MRR` — среднее по задачам. |
| `distinct_files` | `|D_limit|` — сколько разных файлов в top-`limit`. |
| `recall@depth` | `|F_depth| / |E_indexed|`. Показывает, находятся ли файлы при большей глубине. |
| `unindexed_expected` | `E_total \ E_indexed`; в recall не входит. |
| `chunk_mix` | Классификация файлов в `R_limit` по расширению (см. ниже). |

Классификация файлов для `chunk_mix`:

- `docs` — путь оканчивается на `.md`;
- `tests` — путь оканчивается на `_test.go`;
- `source` — всё остальное (`.go`, `.proto`, `.sql` и т. п.).

Важно:

- `recall` и `precision` считаются по **разным файлам**, а не по числу чанков.
  Несколько чанков одного файла в top-`limit` не увеличивают `recall`, но
  занимают слоты и уменьшают `distinct_files`.
- `first_chunk_rank` может быть больше `first_file_rank`: если перед первым
  ожидаемым файлом несколько чанков из одного другого файла, в списке чанков
  позиция больше, а после дедупликации файлов — меньше.
- При промахе `first_chunk_rank` и `first_file_rank` в JSON равны `0`;
  `reciprocal_rank` равен `0`.

## Интерпретация результатов

Смотрите не только на одну цифру `hit@limit`, но и на связку метрик:

| Наблюдение | Вероятная причина | Что делать |
|---|---|---|
| `hit@limit=false`, но `recall@depth=1.0` | Нужные файлы есть в индексе, но ранжирование/окно top-`limit` их не пропускает; верх занят документацией, тестами или другими файлами. | Смотреть `-verbose`; уточнить запрос, уменьшить шум документации/тестов или увеличить `limit` (до 50). |
| `recall@limit<1` в multi-file задаче, `recall@depth=1.0` | В окно попала только часть затронутых файлов; остальные глубже. | Проверить `distinct`: возможно, дубли съели слоты; попробовать `-limit 12/16` или диверсификацию по файлам. |
| `recall@depth<1` | Даже на глубине 50 часть ожидаемых файлов не найдена: запрос слишком общий/неоднозначный, нет семантического совпадения или индекс не содержит файл. | Проверить `missing_at_depth` в JSON и `-verbose`; уточнить запрос; проверить свежесть индекса. |
| `hit@limit=true`, но `first_rank` большой | Файл найден, но поздно; MCP может не успеть/не захоть его открыть, а MRR низкий. | Смотреть, что стоит выше; улучшать ранжирование или формулировку запроса. |
| `precision@limit` низкий | Обычная ситуация для задачи с одним ожидаемым файлом: в top-8 всегда 5–8 файлов, а ожидаемых 1. | Судить по `hit`, `recall` и `missing`, а не только по precision. |
| `distinct_files < limit` | В top-`limit` есть повторные чанки одного файла. | Смотреть `distinct` и `top_results`; при необходимости ограничивать число чанков на файл/диверсифицировать выдачу. |
| Большая доля `docs` в `chunk_mix` | В индекс входят `PROBLEMS.md`, `STATE.md`, `README.md` и т. п.; они семантически близки к описанию проблемы и занимают верх. | Понять, нужна ли документация в поиске кода; для запросов по коду делать формулировки конкретнее или фильтровать/понижать `.md`. |
| Большая доля `tests` в `chunk_mix` | Названия тестов и утверждений часто повторяют формулировку проблемы и имя символа. | Это не обязательно плохо: тесты могут быть полезны, но они могут вытеснять исходники из top-`limit`. |
| `warn: not in index` | Ожидаемый файл не проиндексирован: устаревший индекс, неверный `repo`/путь или расширение не поддерживается индексером. | Переиндексировать репозиторий или убрать неиндексируемые файлы из `expected_files` (и зафиксировать это в описании датасета). |
| `store-titles` хуже `store-issues` | Короткий заголовок без контекста хуже описывает задачу; документы и общие слова перетягивают выдачу. | Формулировать запрос агенту описательно: сущности, симптомы, имена символов, сервисы. |

Практические ориентиры:

- **Recall@depth ≈ 1.0** означает, что индекс содержит нужные файлы и
  эмбеддинг в принципе находит их на глубине 50. Проблема — в ранжировании или
  размере окна.
- **Recall@depth < 1.0** — проблема либо в запросе, либо в индексе (файл не
  проиндексирован/устарел), либо в semantic gap.
- Для multi-service задач (`все 3 сервиса`) ожидаемо три и более целевых
  файлов; `recall@limit` здесь информативнее `hit@limit`, потому что `hit`
  станет `true` даже при одном найденном сервисе из трёх.
- `hit@limit` и `recall@limit` зависят от `limit`; при сравнении прогонов
  фиксируйте одинаковые `limit`/`depth` и одну и ту же ревизию индекса.

## JSON-вывод

`-format json` печатает один JSON-объект (с отступами 2 пробела) и завершает
его переводом строки. В JSON нет timestamp, поэтому вывод детерминирован при
одинаковом индексе/модели и его удобно сохранять и диффить между прогонами
(дату/коммит индекса добавляйте в имя файла или обёртку).

Структура:

```json
{
  "dataset": "store-issues",
  "repo": "store",
  "model": "bge-m3",
  "limit": 8,
  "depth": 50,
  "summary": {
    "tasks": 10,
    "hits": 8,
    "hit_rate": 0.8,
    "mean_recall": 0.7333333333333333,
    "mean_precision": 0.2222222222222222,
    "mrr": 0.42333333333333334,
    "mean_distinct_files": 6.7,
    "mean_recall_at_depth": 1,
    "tasks_with_unindexed_expected": 0,
    "total_top_chunks": 80,
    "top_chunk_mix": {
      "source": 47,
      "tests": 22,
      "docs": 11
    }
  },
  "tasks": [
    {
      "id": "issue-4-list-limit-clamp",
      "query": "gRPC List handlers do not cap the maximum page limit; ...",
      "expected_files": [
        "notification-service/internal/transport/grpc/grpc.go",
        "order-service/internal/transport/grpc/grpc.go",
        "payment-service/internal/transport/grpc/grpc.go"
      ],
      "indexed_expected": 3,
      "unindexed_expected": [],
      "hit": true,
      "first_chunk_rank": 6,
      "first_file_rank": 6,
      "recall": 0.3333333333333333,
      "precision": 0.125,
      "reciprocal_rank": 0.16666666666666666,
      "distinct_files": 8,
      "found_files": [
        "payment-service/internal/transport/grpc/grpc.go"
      ],
      "missing_files": [
        "notification-service/internal/transport/grpc/grpc.go",
        "order-service/internal/transport/grpc/grpc.go"
      ],
      "recall_at_depth": 1,
      "missing_at_depth": [],
      "chunk_mix": {
        "source": 3,
        "tests": 3,
        "docs": 2
      },
      "top_results": [
        {
          "rank": 1,
          "file": "payment-service/internal/transport/grpc/grpc_test.go",
          "symbol": "TestServerListClampsLimit",
          "similarity": 0.5773,
          "expected": false
        },
        {
          "rank": 6,
          "file": "payment-service/internal/transport/grpc/grpc.go",
          "symbol": "Server.List",
          "similarity": 0.5462,
          "expected": true
        }
      ]
    }
  ]
}
```

> Пример иллюстративный: числовые значения округлены, а `top_results` сокращён
> до двух строк для наглядности. В реальном JSON `top_results` содержит все
> `limit` результатов, а метрики — полные значения.

Поля задачи:

| Поле | Описание |
|---|---|
| `id`, `query`, `expected_files` | Исходные данные задачи из датасета. |
| `indexed_expected` | Сколько ожидаемых файлов реально есть в индексе (знаменатель recall). |
| `unindexed_expected` | Ожидаемые файлы, отсутствующие в индексе. |
| `hit` | Булев `hit@limit`. |
| `first_chunk_rank` | Позиция первого ожидаемого чанка в top-`limit`; `0` при промахе. |
| `first_file_rank` | Позиция первого ожидаемого файла среди разных файлов top-`limit`; `0` при промахе. |
| `recall`, `precision` | Метрики на окне `limit`. |
| `reciprocal_rank` | `1 / first_chunk_rank` или `0`. |
| `distinct_files` | Число разных файлов в top-`limit`. |
| `found_files` | Ожидаемые файлы, найденные в top-`limit`. |
| `missing_files` | Ожидаемые файлы, не найденные в top-`limit`. |
| `recall_at_depth` | Recall на глубине `depth`. |
| `missing_at_depth` | Ожидаемые файлы, не найденные на глубине `depth` (полезно при `recall_at_depth < 1`). |
| `chunk_mix` | Счётчики `source`/`tests`/`docs` среди чанков top-`limit`. |
| `top_results` | Список чанков top-`limit`: `rank`, `file`, `symbol`, `similarity`, `expected` (булев флаг попадания). |

Поля `summary`:

| Поле | Описание |
|---|---|
| `tasks`, `hits`, `hit_rate` | Число задач, число задач с `hit`, доля `hits/tasks`. |
| `mean_recall`, `mean_precision`, `mrr` | Макро-средние по задачам. |
| `mean_distinct_files` | Среднее `distinct_files` по задачам. |
| `mean_recall_at_depth` | Среднее `recall_at_depth`. |
| `tasks_with_unindexed_expected` | Число задач, где есть `unindexed_expected`. |
| `total_top_chunks`, `top_chunk_mix` | Суммарные счётчики чанков top-`limit` по всем задачам и разбивка по видам. |

Пример сохранения истории:

```sh
ts=$(date +%Y%m%d-%H%M%S)
go run ./cmd/eval-search -dataset evals/code-search/store-issues.json \
  -format json > "/tmp/search-eval-${ts}.json"
jq '.summary' "/tmp/search-eval-${ts}.json"
```

## Текущий baseline

Снимок индекса `store`: 2026-12-17 02:12 MSK, 982 чанка, 112 файлов,
модель `bge-m3`, `limit=8`, `depth=50`.

| Датасет | hit@8 | recall@8 | precision@8 | MRR | avg distinct | recall@50 | source / tests / docs в top-8 |
|---|---:|---:|---:|---:|---:|---:|---|
| `store-issues.json` | 8/10 (80.0%) | 0.733 | 0.222 | 0.423 | 6.7 | 1.000 | 58.8% / 27.5% / 13.8% |
| `store-titles.json` | 6/10 (60.0%) | 0.600 | 0.228 | 0.275 | 5.1 | 0.900 | 51.2% / 11.2% / 37.5% |

Наблюдения по этому снимку:

- В `store-issues.json` промахи в top-8 — задачи #3 (миграции с таймаутом) и
  #5 (rebalance-колбэки); на глубине 50 все ожидаемые файлы находятся
  (`recall@50=1.0`), то есть проблема в ранжировании/окне top-8, а не в
  отсутствии файлов в индексе.
- В `store-titles.json` дополнительно промахиваются #22 и #26; для #22 даже на
  глубине 50 ожидаемый файл не найден (`recall@50=0.0`) — слишком общий
  заголовок «Падение ci на этапе e2e».
- В `store-titles.json` документация занимает 37.5% top-8 против 13.8% в
  осмысленных запросах: `PROBLEMS.md`/`STATE.md` семантически близки к русским
  заголовкам issues.
- Реальный запрос scout по issue #7
  (`parseCursor cursor validation timestamp id`) вернул все три целевых
  `*_repository.go` файла на позициях 1–3.

Цифры зависят от снимка индекса, состава golden set и модели. Это ориентир для
регрессий, а не абсолютная оценка качества поиска.

## Как пополнять golden set

1. Возьмите задачу/issue и определите ожидаемые файлы:
   - для завершённого исправления — файлы из merge-diff
     (`git diff --name-only <merge>^1 <merge>`), при необходимости только
     production-исходники;
   - для открытой задачи — файлы, явно затронутые в описании/обсуждении, или
     подтверждённые чтением кода.
2. Проверьте, что пути есть в индексе (`SELECT DISTINCT file_path FROM
   code_chunks WHERE repo_name = 'store'`); неиндексируемые файлы можно
   оставить, но harness выведет для них `warn` и не будет учитывать их в recall.
   Для чистых метрик обычно лучше перечислить только проиндексированные файлы и
   указать это в описании задачи/датасета.
3. Добавьте задачу в подходящий JSON-датасет (или создайте новый файл в
   `evals/code-search/`).
4. Если создали новый файл датасета, добавьте его имя в `TestGoldenDatasets` в
   `orchestrator/cmd/eval-search/dataset_test.go`, чтобы CI проверял его
   валидность.
5. Запустите harness и зафиксируйте baseline в этом README/истории, указав
   дату/коммит снимка индекса.

Советы по формулировке запросов:

- для проверки «как агент формулирует задачу» используйте английский или русский
  запрос с симптомом, именами функций/классов/сервисов и контекстом, без списка
  файлов;
- для проверки устойчивости к кратким запросам добавляйте сырые заголовки issues
  (как в `store-titles.json`);
- не подгоняйте запрос под конкретный файл: цель — измерить, находит ли поиск
  нужный код по постановке задачи.

## Ограничения

- **Это retrieval-бенчмарк**, а не end-to-end оценка агента: harness не
  проверяет, воспользовался ли агент результатами, не считает tool-calls,
  токены, время, ревью и CI-исход. Для этого нужны отдельные метрики по
  трассировкам и A/B-прогоны.
- **Маленький golden set**: 10 задач на репозиторий. Метрики чувствительны к
  составу датасета; перед выводами об улучшении/ухудшении поиска расширяйте
  набор и сравнивайте одинаковые срезы.
- **Зависимость от снимка индекса**: переиндексация, смена коммита, удаление
  файлов или изменение состава документации меняют ранжирование. Всегда
  фиксируйте ревизию и время индексации.
- **Смешение кода, тестов и документации**: индексер включает `.md`, `_test.go`,
  `.go`, `.proto`, `.sql`; harness измеряет выдачу как есть. Высокая доля
  документации/тестов — диагностический сигнал, а не автоматическая ошибка.
- **Только один запрос на задачу**: harness не проверяет переформулировку
  запроса агентом и не моделирует multi-turn поиск.
- **Нет порога «успеха»**: любой `hit@limit`/`recall` — информационная метрика;
  команда завершается с кодом `0`, даже если все задачи промахнулись.
- **Требуется живой стек**: PostgreSQL и Ollama должны быть доступны; это не
  unit-тест и не работает на пустой базе.

## Траблшутинг

| Ошибка/симптом | Причина и действие |
|---|---|
| `read dataset: open ...: no such file or directory` | Неверный путь к датасету или запуск не из `orchestrator/`. Проверьте путь и `pwd`. |
| `decode dataset ...` | Некорректный JSON (запятая, кавычки) или неверный тип поля. Проверьте JSON-валидатором. |
| `validation: task "...": ...` | Нарушены правила датасета: пустой `id`/`query`, дубликат, абсолютный/неочищенный путь, пустой `expected_files`. Исправьте по тексту ошибки. |
| `connect database` / `ping database` | PostgreSQL недоступен или неверный `-database-url`. Проверьте контейнер/порт и строку подключения. |
| `repository "store" has no indexed files` | В `code_chunks` нет строк для этого `repo_name`: индекс не собран, другое имя репозитория или неверная БД. Переиндексируйте (`bin/indexer -repo store -dir ...`) или исправьте `repo` в датасете. |
| `task "...": none of the expected files are present in the repository index` | Ни один `expected_files` не найден в индексе: устаревший индекс, неверные пути или файлы не поддерживаются индексером. Сверьте `SELECT DISTINCT file_path ...` и обновите индекс/датасет. |
| `embed query: ... ollama returned 404/500` или `dial tcp` | Ollama недоступен, неверный `-ollama-url` или модель `bge-m3` не установлена. Проверьте `curl http://127.0.0.1:11434/api/tags` и наличие `bge-m3:latest`. |
| `unexpected embedding dimension: got ..., want 1024` | Endpoint вернул эмбеддинг другой модели/размерности; проверьте модель `bge-m3` и endpoint. |
| `limit must be between 1 and 50` / `depth must be between limit ... and 50` | Некорректные флаги. Используйте `1 <= limit <= depth <= 50`. |
| `unsupported format` | `-format` должен быть `text` или `json`. |
| Прогон долго идёт | Каждая задача делает один HTTP-запрос к Ollama; при холодной загрузке модели или медленном CPU это может занимать десятки секунд. Дождитесь окончания или прервите `Ctrl-C`; проверьте нагрузку/доступность Ollama. |
| `warn: not in index` в отчёте | Не ошибка запуска: файл исключён из recall. Проверьте, должен ли он быть в индексе (расширение/путь/свежесть). |

## Разработка и тесты

Структура:

```text
orchestrator/
├── cmd/
│   ├── eval-search/
│   │   ├── main.go          # CLI, подключение к БД, запуск оценки, JSON/text вывод
│   │   ├── dataset.go       # загрузка и валидация датасета
│   │   ├── metrics.go       # расчёт метрик и агрегация
│   │   ├── report.go        # форматирование текстового отчёта
│   │   └── *_test.go        # unit-тесты
│   └── mcp-search/
│       └── main.go          # MCP-сервер, использует internal/codesearch
├── internal/
│   └── codesearch/
│       ├── codesearch.go    # Embedder, Search, ClampLimit, FormatResults
│       └── codesearch_test.go
└── evals/
    └── code-search/
        ├── README.md        # этот файл
        ├── store-issues.json
        └── store-titles.json
```

Тесты:

```sh
cd /home/fraq/projects/ai-factory/orchestrator
go test ./internal/codesearch ./cmd/eval-search
go test -timeout 60s ./...
go vet ./...
```

Что покрыто unit-тестами:

- `internal/codesearch`: HTTP-эмбеддинги (успех, ошибка HTTP, пустой ответ,
  неверная размерность), `ClampLimit`, форматирование результатов MCP, проверки
  аргументов `Search`.
- `cmd/eval-search`: загрузка/валидация JSON, golden-датасеты, расчёт метрик
  (включая дубликаты, unindexed-файлы, depth-recall, chunk mix), агрегация
  summary, текстовый отчёт, JSON round-trip.

При изменении формата отчёта/метрик обновляйте одновременно код, тесты и этот
README. При изменении SQL/эмбеддингов в `internal/codesearch` проверяйте оба
потребителя: `cmd/mcp-search` и `cmd/eval-search`.
