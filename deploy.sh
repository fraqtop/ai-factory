#!/usr/bin/env bash
#
# deploy.sh — полная развёртка ai-factory на чистой Ubuntu (22.04+).
#
# Автоматически ставит и настраивает:
#   * Docker (+ compose plugin)
#   * Ollama + модель bge-m3 (эмбеддинги для indexer/mcp-search, 1024 измерения)
#   * Go-тулчейн (>= версия из orchestrator/go.mod) и сборку бинарников в bin/
#   * opencode (~/.opencode/bin/opencode)
#   * docker-compose стек: PostgreSQL(pgvector), Gitea, act_runner, Prometheus, Grafana
#   * конфиги .env и orchestrator.env (секреты генерируются, OPENCODE_DB — отдельная БД сессий)
#   * systemd user-юнит ai-orchestrator.service (+ linger, автозапуск)
#   * минимальный ~/.config/opencode/opencode.json с MCP-сервером code-search
#   * роли opencode из deploy/opencode/: agents/*.md, AGENTS.md, skills/
#     (идемпотентная копия в ~/.config/opencode/, лишние файлы рядом не трогает)
#   * ~/.config/opencode/headless: отдельный config dir для headless-ролей
#     оркестратора (симлинки на agents/ и opencode.json, без глобального AGENTS.md)
#
# Ручные шаги (мастер Gitea, токены runner/API, webhook, LLM-провайдер)
# невозможно автоматизировать — они описаны в README.md.
#
# Запуск (от обычного пользователя с sudo, НЕ от root):
#   ./deploy.sh
#
# Переопределение настроек:
#   HOST_IP=10.0.0.5 GO_VERSION=1.27.3 OLLAMA_MODEL=bge-m3 HUMAN_REVIEWER=alice ./deploy.sh

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# --- Настройки (переопределяются через переменные окружения) -----------------
GO_VERSION="${GO_VERSION:-1.27.3}"            # версия Go из orchestrator/go.mod
OLLAMA_MODEL="${OLLAMA_MODEL:-bge-m3}"        # модель эмбеддингов (1024 измерения)
HOST_IP="${HOST_IP:-}"                        # IP хоста для Gitea/runner/prometheus; авто-детект
HUMAN_REVIEWER="${HUMAN_REVIEWER:-$USER}"     # логин человека-ревьюера в Gitea
GF_SECURITY_ADMIN_PASSWORD="${GF_SECURITY_ADMIN_PASSWORD:-}"   # иначе генерируется
GITEA_WEBHOOK_SECRET="${GITEA_WEBHOOK_SECRET:-}"               # иначе генерируется
# Отдельная SQLite-база сессий opencode для оркестратора: не делится с интерактивным
# ~/.local/share/opencode/opencode.db (см. README, раздел «База сессий opencode»).
OPENCODE_DB_PATH="${OPENCODE_DB_PATH:-$HOME/.local/share/ai-factory/opencode.db}"

# Фиксированный пароль БД: дефолты indexer/mcp-search зашиты в коде
# (postgres://factory:factory_secret_password@localhost:5432/factory_db),
# оркестратор не передаёт --database-url. Смена требует правки кода — см. README.
POSTGRES_PASSWORD="factory_secret_password"

log()  { printf '\n=== %s ===\n' "$*"; }
warn() { printf 'ПРЕДУПРЕЖДЕНИЕ: %s\n' "$*" >&2; }
die()  { printf 'ОШИБКА: %s\n' "$*" >&2; exit 1; }

# sed_escape <text>: экранирует \, & и | для подстановки в sed-выражения
# с "|" как разделителем (сначала обратные слэши).
sed_escape() { printf '%s' "$1" | sed -e 's/\\/\\\\/g' -e 's/[&|]/\\&/g'; }

# upsert_env <file> <key> <value> — обновляет значение ключа в env-файле
# (sed с "|" как разделителем, значение экранируется), дописывает ключ, если
# его нет. Остальные строки файла (секреты, комментарии) не трогаются —
# идемпотентно.
upsert_env() {
  local file="$1" key="$2" value="$3"
  local esc_value; esc_value="$(sed_escape "$value")"
  if grep -q "^${key}=" "$file" 2>/dev/null; then
    sed -i "s|^${key}=.*|${key}=${esc_value}|" "$file"
  else
    printf '%s=%s\n' "$key" "$value" >> "$file"
  fi
}

# --- 0. Проверки окружения ----------------------------------------------------
log "Проверка окружения"
[ "$(id -u)" -ne 0 ] || die "Запускайте от обычного пользователя с sudo, не от root (нужен systemd user-юнит)."
command -v sudo >/dev/null 2>&1 || die "Требуется sudo."
sudo -v || die "sudo недоступен."
[ -f "$ROOT/orchestrator/go.mod" ] || die "Запускайте скрипт из корня репозитория ai-factory."
if ! grep -qi ubuntu /etc/os-release 2>/dev/null; then
  warn "Это не Ubuntu — скрипт тестировался только на Ubuntu 22.04+."
fi

# IP хоста: нужен для GITEA_URL (оркестратор), act_runner и Prometheus.
if [ -z "$HOST_IP" ]; then
  HOST_IP="$(ip -4 route get 1.1.1.1 2>/dev/null | awk '{for(i=1;i<=NF;i++) if($i=="src"){print $(i+1); exit}}')"
fi
[ -n "$HOST_IP" ] || die "Не удалось определить IP хоста. Задайте HOST_IP=<ip> ./deploy.sh"
log "IP хоста: $HOST_IP"

rand_hex() { openssl rand -hex 16; }

# --- 1. Базовые пакеты ---------------------------------------------------------
log "Базовые пакеты (git, curl, ca-certificates, gnupg, openssl)"
sudo apt-get update -qq
sudo DEBIAN_FRONTEND=noninteractive apt-get install -y -qq \
  git curl ca-certificates gnupg openssl iproute2

# --- 2. Docker ------------------------------------------------------------------
log "Docker"
if command -v docker >/dev/null 2>&1 && sudo docker compose version >/dev/null 2>&1; then
  echo "Docker + compose plugin уже установлены: $(sudo docker --version)"
else
  if command -v docker >/dev/null 2>&1; then
    echo "Docker есть, но compose plugin отсутствует — доустанавливаю из официального репозитория."
  fi
  curl -fsSL https://get.docker.com | sudo sh
fi
sudo systemctl enable --now docker 2>/dev/null || true
for _ in $(seq 1 15); do
  sudo docker info >/dev/null 2>&1 && break
  sleep 1
done
sudo docker info >/dev/null 2>&1 || die "Docker не запускается. Проверьте: systemctl status docker (snap-версия не поддерживается — нужен docker-ce)."
sudo docker compose version >/dev/null 2>&1 || die "docker compose plugin недоступен после установки."
sudo usermod -aG docker "$USER" || true
echo "Готово. (В текущей сессии группа docker ещё не активна — скрипт использует sudo docker.)"

# --- 3. Ollama + модель эмбеддингов ---------------------------------------------
log "Ollama"
if command -v ollama >/dev/null 2>&1; then
  echo "Ollama уже установлена: $(ollama --version 2>/dev/null | head -1)"
else
  curl -fsSL https://ollama.com/install.sh | sh
fi
# Поднимаем сервис и на случай, если ollama была установлена, но остановлена.
sudo systemctl enable --now ollama 2>/dev/null || true
# Дождёмся API.
for _ in $(seq 1 30); do
  curl -fsS http://127.0.0.1:11434/api/version >/dev/null 2>&1 && break
  sleep 1
done
curl -fsS http://127.0.0.1:11434/api/version >/dev/null 2>&1 || die "Ollama API не отвечает на 127.0.0.1:11434."
# ollama list показывает модели с тегом (bge-m3:latest) — сравниваем по префиксу.
if ollama list 2>/dev/null | awk 'NR>1 {print $1}' | grep -q "^${OLLAMA_MODEL}"; then
  echo "Модель $OLLAMA_MODEL уже скачана."
else
  echo "Скачиваю модель $OLLAMA_MODEL (~1.2 ГБ)..."
  ollama pull "$OLLAMA_MODEL"
fi

# --- 4. Go -----------------------------------------------------------------------
log "Go >= $GO_VERSION"
# Если Go уже ставился этим скриптом, он лежит в /usr/local/go и не попадает в
# PATH новых нелогиновых оболочек — добавляем до проверки, чтобы не качать заново.
export PATH="$PATH:/usr/local/go/bin"
go_ok() {
  command -v go >/dev/null 2>&1 || return 1
  local cur; cur="$(go env GOVERSION 2>/dev/null)"; cur="${cur#go}"
  [ -n "$cur" ] || return 1
  [ "$(printf '%s\n%s\n' "$GO_VERSION" "$cur" | sort -V | head -n1)" = "$GO_VERSION" ]
}
if go_ok; then
  echo "Go уже подходит: $(go env GOVERSION)"
else
  case "$(uname -m)" in
    x86_64)  goarch=amd64 ;;
    aarch64) goarch=arm64 ;;
    *) die "Неизвестная архитектура: $(uname -m)" ;;
  esac
  echo "Устанавливаю Go $GO_VERSION ($goarch)..."
  curl -fsSL -o /tmp/go.tgz "https://go.dev/dl/go${GO_VERSION}.linux-${goarch}.tar.gz"
  sudo rm -rf /usr/local/go
  sudo tar -C /usr/local -xzf /tmp/go.tgz
  rm -f /tmp/go.tgz
  echo 'export PATH=$PATH:/usr/local/go/bin' | sudo tee /etc/profile.d/go.sh >/dev/null
fi
export PATH="$PATH:/usr/local/go/bin"
command -v go >/dev/null 2>&1 || die "Go не установлен после шага 4."

# --- 5. opencode ------------------------------------------------------------------
log "opencode"
OPENCODE_BIN="$HOME/.opencode/bin/opencode"
if [ -x "$OPENCODE_BIN" ]; then
  echo "opencode уже установлен: $("$OPENCODE_BIN" --version 2>/dev/null | head -1)"
else
  curl -fsSL https://opencode.ai/install | bash
fi
[ -x "$OPENCODE_BIN" ] || die "opencode не найден по пути $OPENCODE_BIN."

# --- 6. Сборка бинарников -----------------------------------------------------------
log "Сборка бинарников -> bin/"
mkdir -p "$ROOT/bin"
(
  cd "$ROOT/orchestrator"
  for app in orchestrator indexer mcp-search eval-search; do
    echo "go build ./cmd/$app"
    go build -o "$ROOT/bin/$app" "./cmd/$app"
  done
)

# --- 7. .env (секреты docker-compose) -------------------------------------------------
log ".env"
if [ -f "$ROOT/.env" ]; then
  echo ".env уже существует — не трогаю."
else
  GF_PW="$GF_SECURITY_ADMIN_PASSWORD"; [ -n "$GF_PW" ] || GF_PW="$(rand_hex)"
  cat > "$ROOT/.env" <<EOF
# Секреты для docker-compose. Не коммитить (см. .gitignore).

POSTGRES_PASSWORD=${POSTGRES_PASSWORD}
# Фиксирован: дефолты indexer/mcp-search зашиты в коде. Смена — только с правкой кода.

# Токен регистрации runner создаётся в UI Gitea после мастер-настройки (README, шаг 2).
# Пока он пустой, контейнер runner не поднимается.
GITEA_RUNNER_REGISTRATION_TOKEN=

GF_SECURITY_ADMIN_PASSWORD=${GF_PW}
EOF
  echo ".env создан (пароль Grafana сгенерирован)."
fi
chmod 600 "$ROOT/.env" 2>/dev/null || true

# --- 8. Хост-специфичные значения docker-compose в .env ----------------------------
# docker-compose.yml читает .env нативно (интерполяция ${VAR:-default}): машинно-
# специфичные значения живут только в gitignored .env, трекаемые файлы не правятся.
log "Хост-специфичные значения в .env (HOST_IP=$HOST_IP)"
upsert_env "$ROOT/.env" GITEA_ROOT_URL "http://${HOST_IP}:3000/"
upsert_env "$ROOT/.env" GITEA_INSTANCE_URL "http://${HOST_IP}:3000"
# Gitea 1.28+ пропускает webhook только на хосты из ALLOWED_HOST_LIST. LAN-адреса
# вида 10.x туда не входят — добавляем конкретный IP хоста.
upsert_env "$ROOT/.env" GITEA_ALLOWED_HOST_LIST "172.17.0.0/16,192.168.0.0/16,${HOST_IP}/32"
# Имя runner: не перезаписываем, если уже задано (compose-дефолт — factory-runner).
grep -q '^GITEA_RUNNER_NAME=' "$ROOT/.env" || upsert_env "$ROOT/.env" GITEA_RUNNER_NAME "factory-runner"
echo "Готово."

# --- 9. orchestrator.env ------------------------------------------------------------------
log "orchestrator.env"
mkdir -p "$(dirname "$OPENCODE_DB_PATH")"
if [ -f "$ROOT/orchestrator.env" ]; then
  echo "orchestrator.env уже существует — обновляю только машинно-зависимые пути (секреты не трогаю)."
  # Перенос репозитория/смена IP: пути и GITEA_URL должны указывать на текущее
  # расположение, иначе юнит стартует со старым путём.
  upsert_env "$ROOT/orchestrator.env" GITEA_URL "http://${HOST_IP}:3000"
  upsert_env "$ROOT/orchestrator.env" INDEXER_BIN "${ROOT}/bin/indexer"
  upsert_env "$ROOT/orchestrator.env" OPENCODE_BIN "$OPENCODE_BIN"
  upsert_env "$ROOT/orchestrator.env" OPENCODE_DB "$OPENCODE_DB_PATH"
  upsert_env "$ROOT/orchestrator.env" WORKSPACES_DIR "${ROOT}/workspaces"
  echo "Проверьте GITEA_TOKEN (README шаг 3)."
else
  WHSEC="$GITEA_WEBHOOK_SECRET"; [ -n "$WHSEC" ] || WHSEC="$(rand_hex)"
  cat > "$ROOT/orchestrator.env" <<EOF
# Конфигурация демона-оркестратора AI Software Factory.
# Загружается systemd-юнитом ai-orchestrator.service (EnvironmentFile).
LISTEN_ADDR=:8090
GITEA_URL=http://${HOST_IP}:3000
# Впишите свой Gitea API-токен (scopes: repo, issue, write:repository, write:issue) — README шаг 3.
GITEA_TOKEN=
GITEA_WEBHOOK_SECRET=${WHSEC}
HUMAN_REVIEWER=${HUMAN_REVIEWER}
INDEXER_BIN=${ROOT}/bin/indexer
OPENCODE_BIN=${OPENCODE_BIN}
# Отдельная SQLite-база сессий opencode для headless-агентов фабрики: не делится с
# интерактивным ~/.local/share/opencode/opencode.db, чтобы фоновый сервис opencode
# не подхватывал и не продолжал сессии, прерванные паузой пайплайна.
OPENCODE_DB=${OPENCODE_DB_PATH}
# Роли OpenCode для пайплайна. Fallback запускается один раз, если основной
# агент любой роли завершился с ошибкой (например, модель или сервер недоступны)
# и у этапа остался бюджет AGENT_TIMEOUT_MINUTES; таймаут основной модели
# fallback не запускает.
SCOUT_AGENT=scout
ARCHITECT_AGENT=architect
REVIEWER_AGENT=reviewer
FALLBACK_AGENT=fallback
WORKSPACES_DIR=${ROOT}/workspaces
MAX_REVIEW_LOOPS=3
MAX_CONCURRENT_TASKS=1
CI_TIMEOUT_MINUTES=25
AGENT_TIMEOUT_MINUTES=30
EOF
  echo "orchestrator.env создан (webhook-secret сгенерирован). GITEA_TOKEN заполните вручную — README шаг 3."
fi
chmod 600 "$ROOT/orchestrator.env" 2>/dev/null || true
mkdir -p "$ROOT/workspaces"

# --- 10. docker compose up ------------------------------------------------------------------
log "Запуск контейнеров"
cd "$ROOT"
RUNNER_TOKEN="$(grep -E '^GITEA_RUNNER_REGISTRATION_TOKEN=' .env | cut -d= -f2- || true)"
services="postgres gitea prometheus grafana tempo"
if [ -n "$RUNNER_TOKEN" ] && [ "$RUNNER_TOKEN" != "change-me" ]; then
  services="$services runner"
else
  echo "Токен runner пуст — контейнер runner пропускается (README шаг 2)."
fi
# shellcheck disable=SC2086
sudo docker compose up -d $services
sleep 5
sudo docker compose ps --format 'table {{.Name}}\t{{.Status}}' || true

# --- 11. Схема БД: pgvector + code_chunks -------------------------------------------------------
log "Схема PostgreSQL (pgvector, code_chunks)"
for _ in $(seq 1 60); do
  sudo docker compose exec -T postgres pg_isready -U factory -d factory_db >/dev/null 2>&1 && break
  sleep 1
done
sudo docker compose exec -T postgres pg_isready -U factory -d factory_db >/dev/null 2>&1 \
  || die "PostgreSQL не поднялся — смотрите: sudo docker compose logs postgres."
# Идемпотентный DDL: indexer/mcp-search ожидают таблицу, но в репозитории её нет.
sudo docker compose exec -T postgres psql -q -U factory -d factory_db <<'SQL'
CREATE EXTENSION IF NOT EXISTS vector;
CREATE TABLE IF NOT EXISTS code_chunks (
    id           bigserial PRIMARY KEY,
    repo_name    text NOT NULL,
    file_path    text NOT NULL,
    symbol_name  text,
    content      text NOT NULL,
    embedding    vector(1024),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    content_hash text,
    UNIQUE (repo_name, file_path, symbol_name)
);
CREATE INDEX IF NOT EXISTS code_chunks_embedding_idx
    ON code_chunks USING hnsw (embedding vector_cosine_ops);
SQL
echo "Таблица code_chunks готова."

# --- 12. systemd user-юнит оркестратора ---------------------------------------------------------
log "systemd: ai-orchestrator.service"
mkdir -p "$HOME/.config/systemd/user"
cat > "$HOME/.config/systemd/user/ai-orchestrator.service" <<EOF
[Unit]
Description=AI Software Factory orchestrator daemon (Gitea webhook -> agents pipeline)
After=network-online.target
Wants=network-online.target

[Service]
Type=simple
WorkingDirectory=${ROOT}
EnvironmentFile=${ROOT}/orchestrator.env
# The fast gate shells out to gofmt/go vet, so the Go toolchain must be on the
# service's PATH explicitly: deploy.sh only exports it for this shell and for
# login shells (/etc/profile.d/go.sh), which a systemd unit never sources, and
# the PATH inherited from the user manager at boot (linger) lacks it.
# opencode (~/.opencode/bin) and user-local tools (~/.local/bin) are absent
# from that PATH as well.
Environment="PATH=/usr/local/go/bin:/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin:/usr/games:/usr/local/games:/snap/bin:${HOME}/.opencode/bin:${HOME}/.local/bin"
ExecStart=${ROOT}/bin/orchestrator
Restart=always
RestartSec=5
# Graceful shutdown ждёт завершения текущей задачи; дефолтные 90s убили бы
# длинные пайплайны посреди выполнения.
TimeoutStopSec=7200

[Install]
WantedBy=default.target
EOF
systemctl --user daemon-reload
if systemctl --user is-active --quiet ai-orchestrator.service; then
  systemctl --user restart ai-orchestrator.service
else
  systemctl --user enable --now ai-orchestrator.service
fi
# Linger: юнит поднимется при загрузке без входа в сессию.
sudo loginctl enable-linger "$USER" || warn "Не удалось включить linger — юнит будет стартовать только после входа в сессию."

# --- 13. Shell-команды ai* (идемпотентно в ~/.bashrc) ------------------------------------------
log "shell-команды: ailogs, aires-orc, aires-mcp, aires-ind, aires-all"
touch "$HOME/.bashrc"
if grep -qE '^source .*ai-factory\.sh' "$HOME/.bashrc"; then
  # Перенос репозитория: обновляем путь (мог остаться от старой машины/копии).
  esc_root="$(sed_escape "$ROOT")"
  sed -i -E "s|^source .*ai-factory\.sh|source ${esc_root}/ai-factory.sh|" "$HOME/.bashrc"
  echo "~/.bashrc: строка source обновлена на ${ROOT}/ai-factory.sh."
else
  printf '\n# ai-factory commands (ailogs, aires-orc, aires-mcp, aires-ind, aires-all)\nsource %s/ai-factory.sh\n' "$ROOT" >> "$HOME/.bashrc"
  echo "Команды добавлены в ~/.bashrc — в новом терминале доступны сразу (или: source ~/.bashrc)."
fi

# --- 14. Минимальный opencode.json (существующий — обновляем путь к mcp-search) ---------------------
log "opencode config"
OPENCODE_DIR="$HOME/.config/opencode"
if [ -f "$OPENCODE_DIR/opencode.json" ]; then
  # Перенос репозитория: обновляем только путь, оканчивающийся на
  # /bin/mcp-search; провайдеры и остальные поля конфига не трогаем.
  esc_root="$(sed_escape "$ROOT")"
  sed -i "s|\"[^\"]*/bin/mcp-search\"|\"${esc_root}/bin/mcp-search\"|g" "$OPENCODE_DIR/opencode.json"
  echo "opencode.json: путь к bin/mcp-search обновлён на ${ROOT}/bin/mcp-search."
else
  mkdir -p "$OPENCODE_DIR"
  cat > "$OPENCODE_DIR/opencode.json" <<EOF
{
  "\$schema": "https://opencode.ai/config.json",
  "mcp": {
    "servers": {
      "code-search": {
        "type": "local",
        "command": ["${ROOT}/bin/mcp-search"],
        "enabled": true
      }
    }
  }
}
EOF
  echo "Создан минимальный opencode.json (только MCP code-search)."
  echo "LLM-провайдер — ручной шаг, README шаг 5 (роли opencode разворачивает шаг 15)."
fi

# --- 15. Роли opencode: агенты, AGENTS.md и скиллы (канон — deploy/opencode/) ------------------
log "opencode: роли и инструкции"
ROLES_SRC="$ROOT/deploy/opencode"
ROLES_DST="$HOME/.config/opencode"
[ -d "$ROLES_SRC/agents" ] || die "В репозитории нет deploy/opencode/agents/ — обновите репозиторий."
mkdir -p "$ROLES_DST/agents" "$ROLES_DST/skills"
# sync_file <src> <dst>: копирует только если содержимое отличается; лишние файлы в dst не трогает.
sync_file() {
  local src="$1" dst="$2"
  if [ -f "$dst" ] && cmp -s "$src" "$dst"; then
    echo "  ${dst##*/} — уже актуален."
  else
    cp "$src" "$dst"
    echo "  ${dst##*/} — развёрнут из репозитория."
  fi
}
for f in "$ROLES_SRC"/agents/*.md; do
  sync_file "$f" "$ROLES_DST/agents/${f##*/}"
done
sync_file "$ROLES_SRC/AGENTS.md" "$ROLES_DST/AGENTS.md"
cp -a "$ROLES_SRC/skills/." "$ROLES_DST/skills/"
echo "  skills/ — развёрнуты из репозитория."
# Headless-конфиг для оркестратора: отдельный config dir без глобального AGENTS.md,
# чтобы интерактивные инструкции не попадали в контекст 64k-ролей. Симлинки
# указывают на уже развёрнутые agents/ и opencode.json.
HEADLESS_DIR="$ROLES_DST/headless"
mkdir -p "$HEADLESS_DIR"
ln -sfn ../agents "$HEADLESS_DIR/agents"
ln -sfn ../opencode.json "$HEADLESS_DIR/opencode.json"
echo "  headless/ — конфиг для headless-ролей оркестратора."

# --- 16. llm-gateway (опционально) -----------------------------------------------------------
log "llm-gateway (опционально)"
GW_ANS=""
if read -r -p "Установить llm-gateway? OpenAI-совместимый failover-шлюз для LLM-ролей оркестратора (systemd-юнит + /etc/llm-gateway). [y/N] " GW_ANS; then :; else GW_ANS=""; fi
case "$GW_ANS" in
  y|Y|yes|YES|д|Д)
    # Bootstrap источников истины из шаблонов, если ещё не мигрированы.
    if [ ! -f "$ROOT/deploy/llm-gateway/config.local.json" ]; then
      cp "$ROOT/deploy/llm-gateway/config.example.json" "$ROOT/deploy/llm-gateway/config.local.json"
      chmod 600 "$ROOT/deploy/llm-gateway/config.local.json"
      warn "config.local.json создан из шаблона — подставьте реальные адреса вместо REPLACE_ME (host llama-swap/omlx) и повторите ailgw-deploy."
    fi
    if [ ! -f "$ROOT/deploy/llm-gateway/.env" ]; then
      cp "$ROOT/deploy/llm-gateway/env.example" "$ROOT/deploy/llm-gateway/.env"
      chmod 600 "$ROOT/deploy/llm-gateway/.env"
      warn ".env создан из env.example — подставьте реальные ключи вместо change-me."
    fi
    bash "$ROOT/deploy/llm-gateway/deploy.sh" || warn "llm-gateway: деплой завершился с ошибкой — смотрите вывод выше."
    ;;
  *)
    echo "  пропущен (позже: ailgw-deploy)."
    ;;
esac

# --- 17. Итог -------------------------------------------------------------------------------
log "Проверка оркестратора"
for _ in $(seq 1 10); do
  curl -fsS "http://127.0.0.1:8090/health" >/dev/null 2>&1 && break
  sleep 1
done
if curl -fsS "http://127.0.0.1:8090/health" >/dev/null 2>&1; then
  echo "orchestrator отвечает: http://${HOST_IP}:8090/health -> ok"
else
  warn "orchestrator не ответил на /health — смотрите journalctl --user -u ai-orchestrator."
fi

cat <<EOF

=== Готово ===
Gitea:      http://${HOST_IP}:3000   (мастер-настройка — README шаг 1)
Grafana:    http://${HOST_IP}:3001
Prometheus: http://${HOST_IP}:9090
Оркестратор: http://${HOST_IP}:8090/health

Команды в новом терминале: ailogs | aires-orc | aires-mcp | aires-ind | aires-all
llm-gateway (опция): ailgw-deploy; источники истины — deploy/llm-gateway/config.local.json + .env

Далее вручную (подробно в README.md):
  1. Мастер Gitea: http://${HOST_IP}:3000/install — создайте админа.
  2. Токен runner: Site Administration -> Actions -> Runners; впишите в .env, затем: sudo docker compose up -d runner
  3. API-токен: Settings -> Applications; впишите GITEA_TOKEN в orchestrator.env; systemctl --user restart ai-orchestrator
  4. Webhook репозитория: http://${HOST_IP}:8090/webhook/gitea (secret из orchestrator.env).
  5. LLM-провайдер opencode: секция providers в ~/.config/opencode/opencode.json (роли уже развёрнуты шагом 15).
EOF
