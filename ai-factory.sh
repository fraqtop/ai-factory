# ai-factory convenience commands (sourced from ~/.bashrc).
#
#   ailogs      — follow the orchestrator journal live; agent output arrives as
#                 [agent:<role>:out] / [agent:<role>:err] lines (extra args pass
#                 through to journalctl, e.g. `ailogs -n 200`)
#   aires-build <app> — rebuild bin/<app> from source (orchestrator|indexer|mcp-search|eval-search)
#   aires-orc   — rebuild orchestrator, restart ai-orchestrator.service (waits for in-flight tasks)
#   aires-mcp   — rebuild mcp-search, kill it; opencode respawns it on the next MCP tool call
#   aires-ind   — rebuild indexer, kill any in-flight indexer run (indexer is one-shot per task)
#   aires-all   — aires-orc + aires-mcp + aires-ind
#   ai-notify-on / ai-notify-off / ai-notify-status — toggle and inspect the
#                 Mac/RTX node-switch Telegram notifications via the orchestrator
#   aistatus    — print the factory status: running task(s) with stage/node,
#                 queue depth, draining state (idle when nothing is running)

AI_FACTORY_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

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

aistatus() {
	local json
	if ! json=$(curl -fsS http://127.0.0.1:8090/status 2>/dev/null); then
		echo "aistatus: orchestrator not reachable at 127.0.0.1:8090" >&2
		return 1
	fi
	printf '%s' "$json" | python3 -c '
import json, sys
from datetime import datetime

d = json.load(sys.stdin)
running = d.get("running", [])
queued = d.get("queued", 0)

if d.get("draining"):
    print("Factory is draining (shutting down; in-flight tasks are awaited).")
if not running:
    print("Factory is idle." if not queued else "Factory is idle; %d task(s) queued." % queued)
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
'
}