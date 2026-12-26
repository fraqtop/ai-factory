# ai-factory convenience commands (sourced from ~/.bashrc).
#
#   aihelp      — list all factory commands with descriptions, grouped by category
#   ailogs      — follow the orchestrator journal live; agent output arrives as
#                 [agent:<role>:out] / [agent:<role>:err] lines (extra args pass
#                 through to journalctl, e.g. `ailogs -n 200`)
#   aires-build <app> — rebuild bin/<app> from source (orchestrator|indexer|mcp-search|eval-search)
#   aires-orc   — rebuild orchestrator, restart ai-orchestrator.service (waits for in-flight tasks)
#   aires-mcp   — rebuild mcp-search, kill it; opencode respawns it on the next MCP tool call
#   aires-ind   — rebuild indexer, kill any in-flight indexer run (indexer is one-shot per task)
#   aires-all   — aires-orc + aires-mcp + aires-ind
#   aisync-roles — sync opencode roles (agents/*.md, AGENTS.md, skills/) from
#                 deploy/opencode/ into ~/.config/opencode (= deploy.sh step 15,
#                 without the full deploy); headless symlinks are ensured too
#   ailgw-deploy — redeploy llm-gateway: build binary, install config (from
#                 gitignored config.local.json) + env keys (from gitignored .env;
#                 absent .env leaves live env untouched) + unit, restart service,
#                 healthz check with auto-restore of the config backup on failure
#   ailgw-models [window] — per-target summary from the llm-gateway journal
#                 (journalctl --since window, default "24 hours ago"): status
#                 counts + last success per (target, model); targets with
#                 404/410/402 are marked as removal candidates for the configs
#   ailgw-trace [window] — per-stage trace from the llm-gateway journal: groups
#                 (role, target, model) in chronological order of the first
#                 event (task stages scout → architect → coder → reviewer),
#                 OK/SKIP/DEAD+FAIL counts and avg ms (default "1 hour ago")
#   ai-notify-on / ai-notify-off / ai-notify-status — toggle and inspect the
#                 task-event Telegram notifications (e.g. auto-decomposition)
#                 via the orchestrator
#   aistop      — stop the queue: drain every queued task, put ai-paused on it,
#                 take ai-in-progress off; tasks are remembered for airesume
#   airesume    — re-enqueue the stopped tasks (ai-paused off, trigger label back)
#   aistatus    — print the factory status: running task(s) with stage/node,
#                 queue depth, draining state and in-flight llm-gateway models

AI_FACTORY_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

aihelp() {
	cat <<'EOF'
Команды фабрики (доступны после source ai-factory.sh в ~/.bashrc):

  aihelp               эта справка

Статус и логи
  aistatus             статус фабрики: выполняемые задачи (этап/нода/модель), глубина очереди, draining
  ailogs [-n N]        живой журнал оркестратора; вывод агентов как [agent:<роль>:out]/[agent:<роль>:err]

Сборка и перезапуск
  aires-build <app>    собрать bin/<app> из исходников (orchestrator|indexer|mcp-search|eval-search)
  aires-orc            пересобрать оркестратор и перезапустить ai-orchestrator.service (ждёт in-flight задачи)
  aires-mcp            пересобрать mcp-search и убить его; opencode поднимет заново при следующем MCP-вызове
  aires-ind            пересобрать indexer и убить запущенный (indexer одноразовый, на задачу)
  aires-all            aires-orc + aires-mcp + aires-ind

Роли
  aisync-roles         синхронизировать роли из deploy/opencode/ в ~/.config/opencode (шаг 15 deploy.sh)

LLM-гейтвей
  ailgw-deploy         перевыкат llm-gateway: сборка, конфиг/env/юнит, рестарт, healthz с откатом бэкапа
  ailgw-models [окно]  сводка по целям из журнала (окно journalctl --since, дефолт "24 hours ago"):
                       счётчики 200/429/402/404+410/5xx и последний успех на пару (target, model);
                       цели с 404/410/402 помечены как кандидаты на удаление
  ailgw-trace [окно]   хронология этапов по ролям и моделям из журнала (окно journalctl --since,
                       дефолт "1 hour ago"): группы (role, target, model) в порядке первого
                       события (scout → architect → coder → reviewer), счётчики OK/SKIP/DEAD+FAIL
                       и средний ms

Telegram-уведомления о событиях задач
  ai-notify-on         включить Telegram-уведомления о событиях задач (например, авто-декомпозиция)
  ai-notify-off        выключить их (состояние переживает рестарт демона)
  ai-notify-status     текущее состояние: on / off

Очередь
  aistop               остановить очередь: забрать все задачи из очереди, навесить ai-paused, снять ai-in-progress
  airesume             вернуть остановленные задачи в очередь (снять ai-paused, вернуть trigger-метку)
EOF
}

aires-build() {
	local app="$1"
	( cd "$AI_FACTORY_ROOT/orchestrator" && go build -o "$AI_FACTORY_ROOT/bin/$app" "./cmd/$app" ) \
		|| { echo "aires-build: build failed for $app" >&2; return 1; }
}

ailogs() {
	journalctl --user -u ai-orchestrator.service -f "$@"
}

aires-orc() {
	aires-build orchestrator \
		&& systemctl --user restart ai-orchestrator.service \
		&& systemctl --user is-active ai-orchestrator.service
}

aires-mcp() {
	aires-build mcp-search || return 1
	if pkill -f "$AI_FACTORY_ROOT/bin/mcp-search"; then
		echo "mcp-search killed; opencode will respawn it on the next tool call"
	else
		echo "no mcp-search process running"
	fi
}

aires-ind() {
	aires-build indexer || return 1
	if pkill -f "$AI_FACTORY_ROOT/bin/indexer"; then
		echo "indexer killed (the orchestrator task that spawned it will report the failure)"
	else
		echo "no indexer process running"
	fi
}

aires-all() {
	aires-orc
	aires-mcp
	aires-ind
}

# Sync opencode roles from the repo into ~/.config/opencode (deploy.sh step 15
# only): agents/*.md and AGENTS.md are copied when they differ, skills/ is
# copied wholesale; extra files in the config dir are left alone. Headless
# symlinks (agents -> ../agents, opencode.json -> ../opencode.json) are ensured.
aisync-roles() {
	local src="$AI_FACTORY_ROOT/deploy/opencode" dst="$HOME/.config/opencode" f rel
	[ -d "$src/agents" ] || { echo "aisync-roles: $src/agents not found — update the repo" >&2; return 1; }
	mkdir -p "$dst/agents" "$dst/skills" "$dst/headless"
	for f in "$src"/agents/*.md "$src/AGENTS.md"; do
		[ -f "$f" ] || continue
		rel="${f#"$src"/}"
		if [ -f "$dst/$rel" ] && cmp -s "$f" "$dst/$rel"; then
			echo "$rel: up to date"
		else
			cp "$f" "$dst/$rel"
			echo "$rel: deployed from repo"
		fi
	done
	if [ -d "$src/skills" ]; then
		cp -a "$src/skills/." "$dst/skills/" && echo "skills/: deployed from repo"
	fi
	ln -sfn ../agents "$dst/headless/agents"
	ln -sfn ../opencode.json "$dst/headless/opencode.json"
	echo "headless: symlinks ensured (agents, opencode.json)"
}
# Redeploy llm-gateway from the repo: build, install config/env/unit into
# /etc/llm-gateway + systemd, restart, healthz check. Config source of
# truth is deploy/llm-gateway/config.local.json (gitignored); env keys are
# merged additively from env.example. See deploy/llm-gateway/deploy.sh header.
ailgw-deploy() {
	bash "$AI_FACTORY_ROOT/deploy/llm-gateway/deploy.sh" "$@"
}

# ailgw-models [window] — сводка по целям из журнала llm-gateway: счётчики
# 200/429/402/404+410/5xx+0 и время последнего успеха на пару (target, model);
# цели с 404/410/402 помечаются как кандидаты на удаление из конфигов.
ailgw-models() {
	local since="${1:-24 hours ago}"
	local out
	if ! out=$(journalctl -u llm-gateway --no-pager --since "$since" 2>/dev/null); then
		out=$(sudo journalctl -u llm-gateway --no-pager --since "$since") || return 1
	fi
	printf '%s\n' "$out" | python3 -c '
import re, shlex, sys
from collections import defaultdict
from datetime import datetime

stats = defaultdict(lambda: {"ok": 0, "429": 0, "402": 0, "dead": 0, "err": 0, "last_ok": None})
pat = re.compile(r"\b(route|skip|dead|fail)\s+(.*)")
for line in sys.stdin:
    m = pat.search(line)
    if not m:
        continue
    try:
        kv = dict(tok.split("=", 1) for tok in shlex.split(m.group(2)))
    except ValueError:
        continue
    s = stats[(kv.get("target", "?"), kv.get("model", "?"))]
    st = kv.get("status", "")
    if m.group(1) == "route" and st == "200":
        s["ok"] += 1
        try:
            ts = datetime.strptime(" ".join(line.split(" ", 3)[:3]), "%b %d %H:%M:%S")
            if s["last_ok"] is None or ts > s["last_ok"]:
                s["last_ok"] = ts
        except ValueError:
            pass
    elif st == "429":
        s["429"] += 1
    elif st == "402":
        s["402"] += 1
    elif st in ("404", "410"):
        s["dead"] += 1
    elif st.isdigit() and (int(st) >= 500 or int(st) == 0):
        s["err"] += 1

print("{:<22} {:<38} {:>4} {:>4} {:>4} {:>8} {:>6}  {:<15} {}".format(
    "TARGET", "MODEL", "OK", "429", "402", "404/410", "5xx/0", "LAST_OK", "REMOVE?"))
for (target, model), s in sorted(stats.items()):
    last = s["last_ok"].strftime("%m-%d %H:%M:%S") if s["last_ok"] else "-"
    cand = "yes" if s["dead"] or s["402"] else ""
    print("{:<22} {:<38} {:>4} {:>4} {:>4} {:>8} {:>6}  {:<15} {}".format(
        target, model, s["ok"], s["429"], s["402"], s["dead"], s["err"], last, cand))
'
}

# ailgw-trace [window] — наглядная сводка этапов по ролям и моделям из журнала
# llm-gateway: группы (role, target, model) в хронологическом порядке первого
# события (этапы задачи идут scout → architect → coder → reviewer), счётчики
# OK/SKIP/DEAD+FAIL и средний ms. Окно journalctl --since, дефолт "1 hour ago".
ailgw-trace() {
	local since="${1:-1 hour ago}"
	local out
	if ! out=$(journalctl -u llm-gateway --no-pager --since "$since" 2>/dev/null); then
		out=$(sudo journalctl -u llm-gateway --no-pager --since "$since") || return 1
	fi
	printf '%s\n' "$out" | python3 -c '
import re, shlex, sys, warnings
from datetime import datetime

# journalctl-строки несут дату без года — strptime предупреждает (в 3.15 может
# стать исключением); для сортировки внутри окна год не важен.
warnings.filterwarnings("ignore", message=".*day of month without a year.*")

groups = {}
pat = re.compile(r"\b(route|skip|dead|fail)\s+(.*)")
for line in sys.stdin:
    m = pat.search(line)
    if not m:
        continue
    try:
        kv = dict(tok.split("=", 1) for tok in shlex.split(m.group(2)))
    except ValueError:
        continue
    key = (kv.get("role", "?"), kv.get("target", "?"), kv.get("model", "?"))
    g = groups.setdefault(key, {"first": None, "last": None, "ok": 0, "skip": 0, "df": 0, "ms_sum": 0, "ms_n": 0})
    try:
        ts = datetime.strptime(" ".join(line.split(" ", 3)[:3]), "%b %d %H:%M:%S")
        if g["first"] is None or ts < g["first"]:
            g["first"] = ts
        if g["last"] is None or ts > g["last"]:
            g["last"] = ts
    except Exception:
        pass
    kind = m.group(1)
    if kind == "route":
        g["ok"] += 1
    elif kind == "skip":
        g["skip"] += 1
    else:
        g["df"] += 1
    try:
        g["ms_sum"] += int(kv.get("ms", ""))
        g["ms_n"] += 1
    except ValueError:
        pass

if not groups:
    print("no llm-gateway events in window")
    sys.exit(0)

print("{:<19} {:<10} {:<22} {:<38} {:>4} {:>5} {:>9} {:>7}".format(
    "WINDOW", "ROLE", "TARGET", "MODEL", "OK", "SKIP", "DEAD/FAIL", "AVG_MS"))
for (role, target, model), g in sorted(groups.items(), key=lambda kv: kv[1]["first"] or datetime.max):
    window = "-"
    if g["first"] and g["last"]:
        window = "%s-%s" % (g["first"].strftime("%H:%M:%S"), g["last"].strftime("%H:%M:%S"))
    avg = g["ms_sum"] // g["ms_n"] if g["ms_n"] else 0
    print("{:<19} {:<10} {:<22} {:<38} {:>4} {:>5} {:>9} {:>7}".format(
        window, role, target, model, g["ok"], g["skip"], g["df"], avg))
'
}

ai-notify-on() {
	curl -fsS -X POST http://127.0.0.1:8090/notify/nodes/on
	echo
}

ai-notify-off() {
	curl -fsS -X POST http://127.0.0.1:8090/notify/nodes/off
	echo
}

ai-notify-status() {
	curl -fsS http://127.0.0.1:8090/notify/nodes
	echo
}

aistop() {
	if ! out=$(curl -fsS -X POST http://127.0.0.1:8090/queue/stop 2>&1); then
		echo "aistop: orchestrator not reachable at 127.0.0.1:8090" >&2
		return 1
	fi
	echo "$out"
}

airesume() {
	if ! out=$(curl -fsS -X POST http://127.0.0.1:8090/queue/resume 2>&1); then
		echo "airesume: orchestrator not reachable at 127.0.0.1:8090" >&2
		return 1
	fi
	echo "$out"
}

aistatus() {
	local json active
	if ! json=$(curl -fsS http://127.0.0.1:8090/status 2>/dev/null); then
		echo "aistatus: orchestrator not reachable at 127.0.0.1:8090" >&2
		return 1
	fi
	# Best-effort: активные вызовы llm-gateway; при недоступности шлюза — [].
	# Ненулевой код curl подавлен явно, чтобы set -e / pipefail не рвали функцию.
	active="$(curl -fsS -m 1 "http://127.0.0.1:8318/active" 2>/dev/null || printf '[]')"
	printf '%s' "$json" | python3 -c '
import json, sys
from datetime import datetime

d = json.load(sys.stdin)
try:
    calls = json.loads(sys.argv[1])
    if not isinstance(calls, list):
        calls = []
except Exception:
    calls = []
running = d.get("running", [])
queued = d.get("queued", 0)

def model_lines():
    for c in calls:
        if not isinstance(c, dict):
            continue
        try:
            raw = c.get("elapsed_ms", 0)
            elapsed_s = 0.0 if isinstance(raw, bool) else float(raw) / 1000.0
        except Exception:
            elapsed_s = 0.0
        print("    model: %s (target: %s, role: %s, %.1fs)" % (
            c.get("model", "?"), c.get("target", "?"), c.get("role", "?"), elapsed_s))

if d.get("draining"):
    print("Factory is draining (shutting down; in-flight tasks are awaited).")
if not running:
    print("Factory is idle." if not queued else "Factory is idle; %d task(s) queued." % queued)
    model_lines()
else:
    print("Factory is busy: %d task(s) running, %d queued." % (len(running), queued))
    for t in running:
        started = "?"
        try:
            started = datetime.fromisoformat(t["started"].replace("Z", "+00:00")).astimezone().strftime("%H:%M:%S")
        except Exception:
            pass
        node = t.get("node") or "local"
        print("  %s/%s#%d  %s" % (t["owner"], t["repo"], t["index"], t["title"]))
        print("    stage: %s | node: %s | started: %s" % (t["stage"], node, started))
    model_lines()
' "$active"
}