# ai-factory convenience commands (sourced from ~/.bashrc).
#
#   ailogs      — follow the orchestrator journal live; agent output arrives as
#                 [agent:<role>:out] / [agent:<role>:err] lines (extra args pass
#                 through to journalctl, e.g. `ailogs -n 200`)
#   aires-orc   — restart ai-orchestrator.service (waits for in-flight tasks)
#   aires-mcp   — kill mcp-search; opencode respawns it on the next MCP tool call
#   aires-ind   — kill any in-flight indexer run (indexer is one-shot per task)
#   aires-all   — aires-orc + aires-mcp + aires-ind

AI_FACTORY_ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

ailogs() {
	journalctl --user -u ai-orchestrator.service -f "$@"
}

aires-orc() {
	systemctl --user restart ai-orchestrator.service \
		&& systemctl --user is-active ai-orchestrator.service
}

aires-mcp() {
	if pkill -f "$AI_FACTORY_ROOT/bin/mcp-search"; then
		echo "mcp-search killed; opencode will respawn it on the next tool call"
	else
		echo "no mcp-search process running"
	fi
}

aires-ind() {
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