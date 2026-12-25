package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"
)

// selectCoderAgent maps a coder iteration onto the escalation ladder: the first
// two attempts use the base coder (the second one gives the coder an extra
// chance to fix its own mistakes after the first review), a third iteration
// escalates to coder-mid and further retries to coder-heavy. The names are
// OpenCode agent roles, not concrete models, so the ladder stays valid when
// models change.
func selectCoderAgent(iteration int) string {
	switch {
	case iteration <= 2:
		return defaultCoderAgent
	case iteration == 3:
		return coderAgentMid
	default:
		return coderAgentHeavy
	}
}

// Starting-level constants for selectCoderAgentFrom: the ladder always runs
// from a chosen starting rung upwards, so base is coder -> coder -> coder-mid
// -> coder-heavy, mid is coder-mid -> coder-mid -> coder-heavy -> coder-heavy,
// and heavy stays on coder-heavy for every remaining iteration.
const (
	coderStartBase  = ""
	coderStartMid   = "mid"
	coderStartHeavy = "heavy"
)

// selectCoderAgentFrom maps a coder iteration onto the escalation ladder
// starting at startLevel: the first two attempts stay on the starting level
// (the second one is an extra chance to fix the first review's findings, now
// with a warm KV cache), then the ladder steps up one rung. heavy never steps
// up; mid escalates to heavy from iteration 3. An unrecognized startLevel
// delegates to the base ladder (selectCoderAgent).
func selectCoderAgentFrom(iteration int, startLevel string) string {
	switch startLevel {
	case coderStartHeavy:
		return coderAgentHeavy
	case coderStartMid:
		if iteration <= 2 {
			return coderAgentMid
		}
		return coderAgentHeavy
	default:
		return selectCoderAgent(iteration)
	}
}

// resolveCoderStartLevel picks the starting coder level: an explicit issue/PR
// label (mid or heavy) wins over the architect hint, so an explicit ai-coder-mid
// label downgrades an architect "heavy" hint; unknown or empty values fall
// back to coderStartBase.
func resolveCoderStartLevel(explicit, hint string) string {
	if explicit == coderStartMid || explicit == coderStartHeavy {
		return explicit
	}
	if hint == coderStartMid || hint == coderStartHeavy {
		return hint
	}
	return coderStartBase
}

// parseArchitectCoderLevel scans the architect plan for an optional
// "Coder level: base|mid|heavy" line, case-insensitively: the first word after
// the marker is compared once markdown punctuation (backticks, asterisks,
// colons) and trailing prose are trimmed. The last line with a recognized
// value wins — the architect's final answer overrides earlier drafts; lines
// with unrecognized values are skipped. Absent, empty or unrecognized values
// return coderStartBase.
func parseArchitectCoderLevel(plan string) string {
	level := coderStartBase
	for _, line := range strings.Split(plan, "\n") {
		i := strings.Index(strings.ToLower(line), "coder level:")
		if i < 0 {
			continue
		}
		rest := strings.TrimLeft(strings.TrimSpace(line[i+len("coder level:"):]), "`*:")
		fields := strings.Fields(rest)
		if len(fields) == 0 {
			continue
		}
		v := strings.ToLower(strings.Trim(fields[0], "`*:"))
		switch v {
		case "base":
			level = coderStartBase
		case coderStartMid:
			level = coderStartMid
		case coderStartHeavy:
			level = coderStartHeavy
		}
	}
	return level
}

// coderStartFromLabels resolves the explicit starting level from the
// ai-coder-mid / ai-coder-heavy labels: heavy wins when both are present;
// neither yields coderStartBase.
func coderStartFromLabels(hasMid, hasHeavy bool) string {
	switch {
	case hasHeavy:
		return coderStartHeavy
	case hasMid:
		return coderStartMid
	default:
		return coderStartBase
	}
}

// runAgent runs a pipeline role with a single stage deadline
// (AGENT_TIMEOUT_MINUTES) shared by the primary attempt and the optional
// fallback attempt. A non-timeout primary failure may be retried once with the
// fallback role during the remaining budget; a primary timeout is never
// retried because the stage budget is exhausted, so the caller fails the stage
// promptly and the human can decompose the task. A canceled or expired parent
// context is never retried either. If both attempts fail, the primary output is
// returned together with both errors wrapped in errAgentsFailed: callers must
// treat that output as unusable and fail the stage explicitly.
// When the run moves to an agent on a different node (e.g. architect on Mac
// falling back to RTX), onNodeSwitch — when non-nil — is called with the primary
// and fallback agent names at the moment of the switch, so the caller can push a
// notification.
func (o *orchestrator) runAgent(ctx context.Context, dir, primary, fallback, brief string, onNodeSwitch func(primary, fallbackAgent string)) (string, error) {
	deadline := time.Now().Add(o.cfg.AgentTimeout)
	// The fallback attempt inherits the stage role from the primary agent so
	// its sampling parameters match the work being done (e.g. an architect
	// falling back to the generic fallback still samples at architect
	// parameters, not the fallback's own "coder" mapping).
	role := roleForAgent(primary)
	return runAgentWithFallback(ctx, primary, fallback, func(agent string) (string, error) {
		if agent != primary && onNodeSwitch != nil && nodeForRole(primary) != nodeForRole(agent) {
			onNodeSwitch(primary, agent)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return "", fmt.Errorf("opencode %s: %w: stage deadline exceeded", agent, errAgentTimeout)
		}
		return runOpencode(ctx, o.cfg.OpenCodeBin, dir, agent, role, brief, remaining, o.cfg.Sampling)
	})
}

// Sentinel errors describing how an agent stage failed. They let callers tell a
// timeout apart from any other failure and detect that every configured attempt
// (primary and fallback) was exhausted.
var (
	// errAgentTimeout marks an agent attempt killed by the shared stage time
	// budget (AGENT_TIMEOUT_MINUTES), as opposed to cancellation or another
	// failure.
	errAgentTimeout = errors.New("agent timeout")
	// errAgentsFailed marks that every configured attempt for a stage failed, so
	// the returned output is partial and must not be used as a stage result.
	errAgentsFailed = errors.New("all agent attempts failed")
)

func runAgentWithFallback(ctx context.Context, primary, fallback string, run func(agent string) (string, error)) (string, error) {
	out, err := run(primary)
	if err == nil || fallback == "" || fallback == primary || ctx.Err() != nil {
		return out, err
	}
	// A timed-out primary has exhausted the stage budget: fail the stage
	// instead of starting a fallback attempt.
	if errors.Is(err, errAgentTimeout) {
		slog.Warn("primary agent timed out, skipping fallback", "agent", primary, "fallback", fallback, "error", err)
		return out, err
	}
	slog.Warn("agent failed, trying fallback", "agent", primary, "fallback", fallback, "error", err)
	fallbackOut, fallbackErr := run(fallback)
	if fallbackErr != nil {
		joined := errors.Join(errAgentsFailed,
			fmt.Errorf("agent %s: %w", primary, err),
			fmt.Errorf("fallback agent %s: %w", fallback, fallbackErr),
		)
		return out, joined
	}
	slog.Info("fallback agent succeeded", "agent", primary, "fallback", fallback)
	return fallbackOut, nil
}

// agentStageFailure builds the issue-comment reason for a failed agent stage.
// Timeouts get an explicit message naming the budget and the knob that controls
// it; any other failure says the stage produced no usable result. The raw error
// (which embeds the agent's stderr) stays in the orchestrator log only.
func (o *orchestrator) agentStageFailure(stage string, err error) string {
	timeoutMin := int(o.cfg.AgentTimeout.Minutes())
	switch {
	case errors.Is(err, errAgentTimeout):
		return fmt.Sprintf("этап «%s»: агент упёрся в таймаут (%d мин, AGENT_TIMEOUT_MINUTES). Результат не получен, частичный вывод отброшен. Увеличьте AGENT_TIMEOUT_MINUTES или разбейте задачу на части.", stage, timeoutMin)
	default:
		return fmt.Sprintf("этап «%s»: запуск агента завершился с ошибкой. Результат не получен, частичный вывод отброшен. Подробности — в логах оркестратора.", stage)
	}
}

// linePrefixWriter mirrors a child process's output to an io.Writer line by
// line, tagging every complete line with prefix. It buffers only the current
// partial line, so memory stays bounded no matter how much the child prints.
// Writes to dst are best-effort: failures are logged and swallowed so they
// never abort the child's output stream — io.MultiWriter would otherwise stop
// copying on the first error and the sibling buffer would lose data.
type linePrefixWriter struct {
	mu     sync.Mutex
	dst    io.Writer
	prefix string
	color  int // ANSI SGR color wrapping each emitted line; 0 = plain
	buf    bytes.Buffer
}

func newLinePrefixWriter(dst io.Writer, prefix string, color int) *linePrefixWriter {
	return &linePrefixWriter{dst: dst, prefix: prefix, color: color}
}

// Write accumulates p and emits every complete line (including its "\n") to dst
// with the prefix prepended. It always returns len(p), nil.
func (w *linePrefixWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.buf.Write(p)
	for {
		idx := bytes.IndexByte(w.buf.Bytes(), '\n')
		if idx < 0 {
			break
		}
		w.writeLine(w.buf.Next(idx + 1))
	}
	return len(p), nil
}

// Flush emits the remaining partial line (the tail without a trailing "\n") as
// prefix + remainder + "\n". It is a no-op when nothing is buffered.
func (w *linePrefixWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.buf.Len() == 0 {
		return nil
	}
	line := make([]byte, 0, w.buf.Len()+1)
	line = append(line, w.buf.Bytes()...)
	line = append(line, '\n')
	w.buf.Reset()
	return w.writeLine(line)
}

// writeLine writes prefix+line to dst, wrapped in the ANSI SGR color when set,
// logging (not propagating) write errors. The caller must hold w.mu.
func (w *linePrefixWriter) writeLine(line []byte) error {
	out := make([]byte, 0, len(w.prefix)+len(line)+12)
	if w.color != 0 {
		out = append(out, fmt.Sprintf("\x1b[%dm", w.color)...)
	}
	out = append(out, w.prefix...)
	out = append(out, line...)
	if w.color != 0 {
		out = append(out, "\x1b[0m"...)
	}
	if _, err := w.dst.Write(out); err != nil {
		slog.Warn("linePrefixWriter: destination write failed", "error", err)
		return err
	}
	return nil
}

// agentANSIColor maps a pipeline role to an ANSI SGR color so journalctl shows
// each agent's stream in its own color. The coder escalation ladder shares one
// color (same stage); unknown roles get white.
func agentANSIColor(role string) int {
	switch role {
	case defaultScoutAgent:
		return 96 // bright cyan
	case defaultArchitectAgent, defaultArchitectFallbackAgent:
		return 93 // bright yellow
	case defaultCoderAgent, coderAgentMid, coderAgentHeavy:
		return 92 // bright green
	case defaultReviewerAgent, defaultReviewerFallbackAgent:
		return 95 // bright magenta
	case defaultFallbackAgent:
		return 94 // bright blue
	default:
		return 37 // white
	}
}

// runOpencode runs one agent headlessly. role names the pipeline role whose
// sampling parameters apply; when empty it is derived from the agent name via
// roleForAgent. Passing the stage role explicitly keeps a fallback agent's run
// on the primary role's parameters.
func runOpencode(ctx context.Context, bin, dir, agent, role, brief string, timeout time.Duration, ss samplingSettings) (string, error) {
	parentDeadline, hasParentDeadline := ctx.Deadline()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	agentDeadline, _ := ctx.Deadline()
	// Resolve the per-role sampling and the model from the agent frontmatter so
	// the same model in different roles gets role-specific parameters. The file
	// override is re-read on every run (hot reload without a service restart).
	if role == "" {
		role = roleForAgent(agent)
	}
	s, source, ok := ss.resolve(role)
	model := agentModel(activeConfigDir(), agent)
	content := headlessPoliciesContent
	if ok {
		content = headlessConfigContent(agent, &s)
	}
	slog.Info("agent sampling", "role", role, "agent", agent, "model", model,
		"temperature", s.Temperature, "top_p", s.TopP, "top_k", s.TopK, "source", source)
	// --standalone gives this run a private server, so the environment flag
	// below is honored even when the shared background server is already
	// running. Project config discovery is disabled so interactive ai-factory
	// workflow instructions do not leak into pipeline role sessions; each role
	// follows only its self-contained brief.
	cmd := exec.CommandContext(ctx, bin, opencodeArgs(agent, model, brief)...)
	cmd.Dir = dir
	cmd.Env = opencodeEnv(content)
	// Run in a private process group and kill the whole group on cancellation
	// or timeout: --standalone spawns a private server, and agents spawn test
	// runners / MCP children that would otherwise outlive the parent PID.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	cmd.WaitDelay = 3 * time.Second
	var out, errOut bytes.Buffer
	// Mirror the agent's output to stderr line by line so journalctl shows live
	// progress; the buffers keep the clean text for verdict/report parsing.
	outPrefix := newLinePrefixWriter(os.Stderr, fmt.Sprintf("[agent:%s:out] ", agent), agentANSIColor(agent))
	errPrefix := newLinePrefixWriter(os.Stderr, fmt.Sprintf("[agent:%s:err] ", agent), agentANSIColor(agent))
	cmd.Stdout = io.MultiWriter(&out, outPrefix)
	cmd.Stderr = io.MultiWriter(&errOut, errPrefix)
	err := cmd.Run()
	// Flush any trailing partial line so the last output without a newline still
	// reaches the log.
	_ = outPrefix.Flush()
	_ = errPrefix.Flush()
	if err != nil {
		// Surface context.Canceled when the kill came from cancellation (a human
		// paused the task via ai-paused) instead of exec's "signal: killed". A
		// deadline that fired on our own budget is labeled errAgentTimeout so
		// callers can report a timeout distinctly; an inherited parent deadline
		// that expired no later than ours is left as-is.
		if cerr := ctx.Err(); errors.Is(cerr, context.Canceled) {
			err = cerr
		} else if errors.Is(cerr, context.DeadlineExceeded) && (!hasParentDeadline || agentDeadline.Before(parentDeadline)) {
			err = fmt.Errorf("%w: %s", errAgentTimeout, err)
		}
		return strings.TrimSpace(out.String()), fmt.Errorf("opencode %s: %w: %s", agent, err, strings.TrimSpace(errOut.String()))
	}
	return strings.TrimSpace(out.String()), nil
}

// opencodeArgs builds the headless invocation for a pipeline role. --model is
// passed explicitly (from the agent frontmatter) so the run pins the role's
// model even when local configs drift; an empty model omits the flag and lets
// opencode pick its own default.
func opencodeArgs(agent, model, brief string) []string {
	args := []string{"run", "--standalone", "--auto", "--print-logs", "--log-level", "info", "--agent", agent}
	if strings.TrimSpace(model) != "" {
		args = append(args, "--model", model)
	}
	return append(args, brief)
}

// headlessPoliciesContent denies the plugins that inject context-mode/compaction
// tools and instructions into every request. Pipeline roles run on 64k-context
// models, so the extra system prompt and tool schemas are pure overhead.
const headlessPoliciesContent = `{"policies":[{"action":"plugin.use","resource":"context-mode","effect":"deny"},{"action":"plugin.use","resource":"arkive-compact","effect":"deny"},{"action":"plugin.use","resource":"@opencode-cockpit/subagents","effect":"deny"}]}`

// headlessFallbackWarnOnce keeps the missing-headless-dir warning to one line
// per process instead of one per agent stage.
var headlessFallbackWarnOnce sync.Once

// headlessConfigDir returns the opencode config directory for pipeline runs.
// deploy.sh provisions ~/.config/opencode/headless with symlinks to agents/ and
// opencode.json; because it has no AGENTS.md, the interactive global
// instructions are not loaded into pipeline role sessions. The path can be
// overridden with OPENCODE_HEADLESS_CONFIG_DIR.
func headlessConfigDir() string {
	if dir := strings.TrimSpace(os.Getenv("OPENCODE_HEADLESS_CONFIG_DIR")); dir != "" {
		return dir
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "opencode", "headless")
}

// headlessConfigUsable reports whether dir provides the agents directory and
// opencode.json expected by a headless pipeline run.
func headlessConfigUsable(dir string) bool {
	if dir == "" {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, "agents")); err != nil {
		return false
	}
	if _, err := os.Stat(filepath.Join(dir, "opencode.json")); err != nil {
		return false
	}
	return true
}

// filterEnv returns env without entries whose key is one of keys.
func filterEnv(env []string, keys ...string) []string {
	out := make([]string, 0, len(env))
	for _, kv := range env {
		key, _, _ := strings.Cut(kv, "=")
		skip := false
		for _, k := range keys {
			if key == k {
				skip = true
				break
			}
		}
		if !skip {
			out = append(out, kv)
		}
	}
	return out
}

// activeConfigDir returns the config directory whose agents/ definitions the
// pipeline runs use: the headless dir when deploy.sh has provisioned it,
// otherwise the global opencode config dir (opencode's own default), with a
// one-time warning.
func activeConfigDir() string {
	if dir := headlessConfigDir(); headlessConfigUsable(dir) {
		return dir
	}
	headlessFallbackWarnOnce.Do(func() {
		slog.Warn("headless opencode config dir missing; falling back to global config (run deploy.sh to provision it)", "dir", headlessConfigDir())
	})
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "opencode")
}

// opencodeEnv returns the environment for headless role runs with the given
// OPENCODE_CONFIG_CONTENT (policies plus the per-role sampling override).
// Project config discovery is disabled so project-level instructions (such as
// the interactive ai-factory workflow) never reach pipeline sessions. The run
// points opencode at the dedicated headless config dir (no global AGENTS.md);
// when it is missing (deploy.sh has not provisioned it yet), opencode falls
// back to the global config dir with a one-time warning while project config
// and the plugins stay disabled.
func opencodeEnv(configContent string) []string {
	env := filterEnv(os.Environ(),
		"OPENCODE_DISABLE_PROJECT_CONFIG",
		"OPENCODE_CONFIG_DIR",
		"OPENCODE_CONFIG_CONTENT",
	)
	env = append(env,
		"OPENCODE_DISABLE_PROJECT_CONFIG=1",
		"OPENCODE_CONFIG_CONTENT="+configContent,
	)
	if dir := headlessConfigDir(); headlessConfigUsable(dir) {
		env = append(env, "OPENCODE_CONFIG_DIR="+dir)
	}
	return env
}

// ---- verdict parsing ----
type verdict int

const (
	vRequestChanges verdict = iota
	vApprovedNits
	vApproved
)

func (v verdict) approved() bool { return v == vApprovedNits || v == vApproved }

func (v verdict) String() string {
	switch v {
	case vApprovedNits:
		return "APPROVE WITH NITS"
	case vApproved:
		return "APPROVE"
	default:
		return "REQUEST CHANGES"
	}
}

func parseVerdict(out string) verdict {
	upper := strings.ToUpper(out)
	switch {
	case strings.Contains(upper, "REQUEST CHANGES"):
		return vRequestChanges
	case strings.Contains(upper, "APPROVE WITH NITS"):
		return vApprovedNits
	case strings.Contains(upper, "APPROVE"):
		return vApproved
	default:
		slog.Warn("reviewer verdict not recognised, treating as REQUEST CHANGES", "output", out)
		return vRequestChanges
	}
}

// ---- briefs / bodies ----

// Output/handoff caps. Briefs are replayed on every model step of a 64k-context
// role, so large static blocks or spilled stage outputs are capped to keep the
// context predictable. The full review diff is always preserved in a file
// inside the workspace.
const (
	// maxRepoConventionsRunes caps the repository conventions block injected into
	// every agent brief (~750 tokens) so a large CONVENTIONS.md cannot blow up the
	// 64k context of the local models.
	maxRepoConventionsRunes = 3000
	// maxScoutContextRunes caps the scout handoff passed to the architect.
	// Sized for the scout brief's exact signatures, call sites and short
	// verbatim fragments so they survive the handoff uncapped.
	maxScoutContextRunes = 9000
	// maxArchitectPlanRunes caps the architect handoff passed to the coder and
	// reviewer (the brief asks for 300-600 words; 8000 runes is a runaway guard).
	maxArchitectPlanRunes = 8000
	// maxFeedbackRunes caps feedback / previous findings embedded in a brief.
	maxFeedbackRunes = 6000
	// maxDiffBriefRunes caps the inline diff in the reviewer brief. The complete
	// patch is written to reviewDiffPath so nothing is lost.
	maxDiffBriefRunes = 12000
)

const (
	scoutContextTruncatedNote = "... (scout context truncated)"
	planTruncatedNote         = "... (design plan truncated)"
	feedbackTruncatedNote     = "... (feedback truncated)"
	findingsTruncatedNote     = "... (previous findings truncated)"
	diffTruncatedNote         = "... (diff truncated at a hunk boundary; read the full diff file)"
)

// capRunes truncates s to at most maxRunes runes and appends a short note when
// it cuts, so callers can tell a capped handoff from an intentionally short one.
func capRunes(s string, maxRunes int, note string) string {
	r := []rune(s)
	if len(r) <= maxRunes {
		return s
	}
	return strings.TrimRight(string(r[:maxRunes]), "\n") + "\n" + note
}

// loadRepoConventions reads the target repository's convention files from the
// workspace root, in priority order: CONVENTIONS.md, ARCHITECTURE.md, then
// AGENTS.md (case-sensitive standard names; the repo-agent instructions file
// comes last so the curated documents take precedence when truncated). When
// several exist they are merged under per-file headers; when none exists it
// returns "". The combined text is capped at maxRepoConventionsRunes runes with
// a truncation note.
func loadRepoConventions(ws string) string {
	var parts []string
	for _, name := range []string{"CONVENTIONS.md", "ARCHITECTURE.md", "AGENTS.md"} {
		data, err := os.ReadFile(filepath.Join(ws, name))
		if err != nil {
			continue
		}
		text := strings.TrimSpace(string(data))
		if text == "" {
			continue
		}
		parts = append(parts, "## "+name+"\n\n"+text)
	}
	if len(parts) == 0 {
		return ""
	}
	combined := strings.Join(parts, "\n\n")
	if r := []rune(combined); len(r) > maxRepoConventionsRunes {
		combined = string(r[:maxRepoConventionsRunes]) + "\n... (conventions truncated)"
	}
	return combined
}

// repoContextBlock renders the repository-context section shared by all briefs:
// the repository name plus, when present, the conventions block. It is stable
// across tasks of one repository and across iterations, so it stays inside the
// KV-cacheable prompt prefix.
func repoContextBlock(repo, conventions string) string {
	var b strings.Builder
	if repo != "" {
		b.WriteString("\n\nRepository: " + repo)
	}
	if conventions != "" {
		b.WriteString("\n\nRepository conventions & architecture:\n" + conventions)
	}
	return b.String()
}

// buildScoutBrief assembles the scout prompt. Layout is optimized for prefix
// KV-cache reuse (omlx / llama.cpp): a strictly static instruction block, then
// the repository context (repo name + conventions), and only at the very end
// the per-task data (issue title/body). Everything before "Task to investigate:"
// is byte-identical for all tasks of one repository. The detailed discipline
// lives in the scout role definition (deploy/opencode/agents/scout.md) so it
// survives context compaction; this brief keeps a compact reminder for the
// generic fallback role.
func buildScoutBrief(index int64, title, body, repo, conventions string) string {
	b := `You are the context scout. Do not modify any files. Do NOT run git commit or git push; the orchestrator performs all git operations.
Use code-search MCP search_codebase from Code Mode (execute): await tools["code-search"].search_codebase({ query, repo, limit }); there is no bare search tool — only tools declared in request.tools may be called; inside execute, namespace discovery via the built-in search function is allowed (the ban applies only to top-level tool calls); then verify matched files with read/grep.
Return a compact context brief in English with file:line references, call chains, existing patterns, tests and open questions. At most 20 tool calls; never repeat a search and never empirically probe external tools. Follow your role instructions.`
	b += repoContextBlock(repo, conventions)
	b += fmt.Sprintf("\n\nTask to investigate:\nIssue #%d: %s\n\n%s", index, title, body)
	return b
}

// buildArchitectBrief assembles the architect prompt with the same prefix-cache
// layout: static instructions first, repository context second, and the task
// data plus the scout context at the very end. The detailed exploration and
// compaction discipline lives in the architect role definition; the compact
// copy here keeps fallback runs functional.
func buildArchitectBrief(index int64, title, body, repo, scoutContext, conventions string) string {
	context := scoutContext
	if strings.TrimSpace(context) == "" {
		context = "No scout context is available — explore the codebase yourself."
	}
	context = capRunes(context, maxScoutContextRunes, scoutContextTruncatedNote)
	b := `You are the software architect. Use code-search MCP search_codebase from Code Mode (execute): await tools["code-search"].search_codebase({ query, repo, limit }); there is no bare search tool — only tools declared in request.tools may be called; inside execute, namespace discovery via the built-in search function is allowed (the ban applies only to top-level tool calls); verify every claim against actual code.
Write your response in English — all agents communicate with each other only in English.
Response budget: target 300-600 words; hard maximum 1000 words; simple task (1-2 files, no new interfaces or migrations): 300-400 words; do not restate the issue or existing code; do not paste whole files, full diffs, or long code blocks (code fragments of 5-10 lines only when necessary).
Exploration budget: at most 10 tool calls; prefer the scout brief and code-search over broad shell exploration; treat signatures, file:line references and excerpts from the scout brief as verified — do not re-read the same files without a specific contradiction or gap; never repeat an identical search; never empirically verify behavior of external tools (the opencode CLI itself, LLM providers): no fake servers, request capture, or experiments against them. If such behavior is unknown or ambiguous, state an explicit assumption and risk in the design and write the design with a stated assumption rather than continuing to explore. Follow your role instructions for the full rules.
⚠️ IMPORTANT: the plan must NOT contain git commit / git push steps. The orchestrator performs all git operations (commit, push) — do not add them to the plan and do not run them.`
	b += repoContextBlock(repo, conventions)
	b += fmt.Sprintf("\n\nTask:\nIssue #%d: %s\n\n%s\n\nContext brief from the scout:\n%s", index, title, body, context)
	return b
}

// decomposedSubtask is one subtask produced by the architect when a coder times
// out on an issue that has not been decomposed before. DependsOn holds 0-based
// indexes of earlier subtasks in the same array (strictly dep < i), which
// guarantees a DAG without cycles.
type decomposedSubtask struct {
	Title     string `json:"title"`
	Body      string `json:"body"`
	DependsOn []int  `json:"depends_on"`
}

// buildDecomposeBrief assembles the architect prompt for auto-decomposition of
// a timed-out issue, with the same prefix-cache layout as the other briefs:
// static instructions first, repository context second, and the task data plus
// any available handoff context at the very end. Decomposition is a
// no-tools task: the timed-out coder may have left the workspace partially
// edited or non-compiling, so the architect must reason from the supplied
// handoff context instead of exploring the broken tree. The architect must
// return a strict JSON array of 2-5 atomic subtasks; parseDecomposedSubtasks
// tolerates markdown fences and prose around it.
func buildDecomposeBrief(index int64, title, body, repo, scoutContext, designPlan, coderPartial, conventions string) string {
	b := `You are the software architect performing automatic task decomposition. This is a decomposition-only request: do NOT call any tools, do NOT run shell commands, and do NOT inspect, build, or test the workspace. The timed-out coder may have left the workspace partially edited or non-compiling; ignore its state and base the decomposition solely on the task and handoff context below.
Write your response in English — all agents communicate with each other only in English.
The implementation coder hit its stage timeout trying to complete this task in one pass. Decompose it into 2-5 small, atomic subtasks that are independent or strictly sequential; each must touch one module/service or a narrow layer and fit comfortably into a single 10-15 minute coder run.
For every subtask write a self-contained technical body: which files/functions to change, which tests to add, and the exact verification commands.
depends_on is an array of 0-based indexes of earlier subtasks that must finish first (strictly dep < current index; no cycles).
Your entire response must be ONLY a strictly valid JSON array of 2-5 objects [{"title": "...", "body": "...", "depends_on": [...]}], starting with [ and ending with ]. Do not call tools; no markdown fences, no prose, and no commentary outside the JSON.`
	b += repoContextBlock(repo, conventions)
	b += fmt.Sprintf("\n\nTask that timed out:\nIssue #%d: %s\n\n%s", index, title, capRunes(body, maxFeedbackRunes, feedbackTruncatedNote))
	if strings.TrimSpace(scoutContext) != "" {
		b += "\n\nContext brief from the scout:\n" + capRunes(scoutContext, maxScoutContextRunes, scoutContextTruncatedNote)
	}
	if strings.TrimSpace(designPlan) != "" {
		b += "\n\nArchitect design plan:\n" + capRunes(designPlan, maxArchitectPlanRunes, planTruncatedNote)
	}
	if strings.TrimSpace(coderPartial) != "" {
		b += "\n\nPartial coder output before the timeout:\n" + capRunes(coderPartial, maxFeedbackRunes, feedbackTruncatedNote)
	}
	return b
}

// parseDecomposedSubtasks extracts the architect's subtask JSON array from raw
// model output. It scans every balanced [...] candidate in order and returns
// the first one that decodes to a valid subtask array, so markdown fences,
// stray prose, bracketed citations, textual pseudo-tool calls such as
// "[assistant tool call: shell]", and a wrapping object like {"subtasks":[...]}
// do not hide the real array. It validates: 2-5 items (the same range
// buildDecomposeBrief promises), non-empty trimmed Title and Body, and every
// depends_on index satisfies 0 <= dep < i (forward/self references would
// create cycles).
func parseDecomposedSubtasks(raw string) ([]decomposedSubtask, error) {
	candidates := balancedJSONArrays(raw)
	if len(candidates) == 0 {
		return nil, fmt.Errorf("no JSON array found in decomposition output")
	}
	var firstDecodeErr, firstValidationErr error
	for _, cand := range candidates {
		var subs []decomposedSubtask
		if err := json.UnmarshalRead(strings.NewReader(cand), &subs); err != nil {
			if firstDecodeErr == nil {
				firstDecodeErr = err
			}
			continue
		}
		if err := validateDecomposedSubtasks(subs); err != nil {
			if firstValidationErr == nil {
				firstValidationErr = err
			}
			continue
		}
		return subs, nil
	}
	if firstValidationErr != nil {
		return nil, firstValidationErr
	}
	if firstDecodeErr != nil {
		return nil, fmt.Errorf("decode subtasks: %w", firstDecodeErr)
	}
	return nil, fmt.Errorf("no valid JSON subtask array found in decomposition output")
}

// balancedJSONArrays returns every balanced [...] substring in s in order of
// its opening bracket, ignoring brackets inside JSON strings. Trying each
// candidate lets the parser skip pseudo-tool text and prose brackets while
// still finding an array nested inside an object (for example {"subtasks":[...]}).
func balancedJSONArrays(s string) []string {
	var candidates []string
	for start := 0; start < len(s); start++ {
		if s[start] != '[' {
			continue
		}
		depth := 0
		inString := false
		escaped := false
	scan:
		for i := start; i < len(s); i++ {
			c := s[i]
			if inString {
				switch {
				case escaped:
					escaped = false
				case c == '\\':
					escaped = true
				case c == '"':
					inString = false
				}
				continue
			}
			switch c {
			case '"':
				inString = true
			case '[':
				depth++
			case ']':
				depth--
				if depth == 0 {
					candidates = append(candidates, s[start:i+1])
					break scan
				}
			}
		}
	}
	return candidates
}

// validateDecomposedSubtasks enforces the decomposition contract: 2-5 items
// with non-empty title/body and only backward dependencies.
func validateDecomposedSubtasks(subs []decomposedSubtask) error {
	if len(subs) < 2 || len(subs) > 5 {
		return fmt.Errorf("decomposition produced %d subtasks, want 2-5", len(subs))
	}
	for idx, st := range subs {
		if strings.TrimSpace(st.Title) == "" || strings.TrimSpace(st.Body) == "" {
			return fmt.Errorf("subtask %d has an empty title or body", idx)
		}
		for _, dep := range st.DependsOn {
			if dep < 0 || dep >= idx {
				return fmt.Errorf("subtask %d depends on invalid index %d (must satisfy 0 <= dep < %d)", idx, dep, idx)
			}
		}
	}
	return nil
}

// buildDecomposeRetryBrief appends a corrective instruction after an architect
// response that could not be parsed as the required JSON array. It keeps the
// full original brief intact and reinforces the no-tools/JSON-only contract.
func buildDecomposeRetryBrief(baseBrief string, parseErr error) string {
	return baseBrief + fmt.Sprintf("\n\nIMPORTANT: your previous response was rejected because it was not a valid 2-5 item JSON array of subtasks (%v). Do NOT call any tools and do NOT inspect the workspace. Return ONLY a strictly valid JSON array of objects [{\"title\": \"...\", \"body\": \"...\", \"depends_on\": [...]}] — start with [ and end with ], with no markdown fences or prose.", parseErr)
}

// buildCoderBrief assembles the coder prompt. The prefix up to the "Current
// feedback" section is identical across iterations 1..N of one task (task data
// and plan do not change between iterations), so only the feedback tail
// invalidates the KV cache on review-loop iterations. The caller passes only the
// latest unresolved feedback (not a growing transcript); the coder-mid
// escalation level gets an extra reasoning-discipline note appended at the very
// end — after the feedback tail — so the cacheable prefix stays byte-identical
// to the base-coder brief.
func buildCoderBrief(index int64, title, body, designPlan, feedback, conventions, agent string) string {
	plan := designPlan
	if strings.TrimSpace(plan) == "" {
		plan = "No architect plan is required — implement the task directly from the issue description."
	}
	plan = capRunes(plan, maxArchitectPlanRunes, planTruncatedNote)
	b := `You are the implementation coder. If the task is already implemented and verification confirms it, make no edits and start your report with the line NO_CHANGES_REQUIRED. Otherwise implement the changes in the workspace. Before finishing, after your last edit, run in every touched Go module: go build ./..., go test -timeout 30s ./..., and go vet ./...; fix every failure and never finish with a non-compiling tree or failing tests. Write your report in English — all agents communicate with each other only in English.
Do not leave build artifacts in the working tree (the repository binary, *.test files, bin/): the orchestrator ignores them, but they must not be committed.
Use code-search MCP search_codebase from Code Mode (execute): await tools["code-search"].search_codebase({ query, repo, limit }); there is no bare search tool — only tools declared in request.tools may be called; inside execute, namespace discovery via the built-in search function is allowed (the ban applies only to top-level tool calls); then read matched files to verify before editing. At most 20 tool calls; never repeat an identical tool call; never empirically probe external tools; never launch background/daemon processes or port-scanning experiments — state assumptions in your report instead.

⚠️ IMPORTANT: do NOT run git commit or git push. Leave all changes in the working tree — the orchestrator will commit and push them.`
	if conventions != "" {
		b += "\n\nRepository conventions & architecture:\n" + conventions
	}
	b += fmt.Sprintf("\n\nTask:\nIssue #%d: %s\n\n%s\n\nImplementation plan (architect):\n%s", index, title, body, plan)
	if feedback != "" {
		b += "\n\nFeedback and errors from previous iterations:\n" + capRunes(feedback, maxFeedbackRunes, feedbackTruncatedNote)
	}
	if agent == coderAgentMid {
		b += "\n\nReasoning discipline: keep your internal thinking focused and linear. Once you verify a file and decide on an edit, apply it immediately — never re-verify or re-derive the same logic multiple times inside your reasoning block."
	}
	return b
}

// composeCoderFeedback combines the persistent human revision requests (present
// only for ai-revise tasks) with the latest transient stage feedback. Transient
// feedback (reviewer findings, CI or fast-gate errors) is replaced on every
// round rather than accumulated, so the coder sees only current unresolved
// items. buildCoderBrief caps the combined result at maxFeedbackRunes.
func composeCoderFeedback(humanFeedback, feedback string) string {
	feedback = strings.TrimSpace(feedback)
	if humanFeedback == "" {
		return feedback
	}
	humanPart := "[human-review]\n" + capRunes(humanFeedback, maxFeedbackRunes/2, feedbackTruncatedNote) + "\n"
	if feedback == "" {
		return humanPart
	}
	return humanPart + "\n" + feedback
}

// reviewDiffPath is where the complete patch for the current review is written.
// It lives inside .git so the coder's `git add -A` can never stage it.
func reviewDiffPath(ws string) string {
	return filepath.Join(ws, ".git", "ai-review.diff")
}

// collectReviewDiff gathers the full branch diff (stat + compact patch) against
// origin/main so the reviewer receives ready-made context in its brief instead
// of exploring the repository with git itself. It falls back to main...HEAD when
// origin/main is not available (e.g. isolated test workspaces) and returns ""
// when neither ref resolves. The complete patch is also written to
// reviewDiffPath(ws); the inline copy is capped at maxDiffBriefRunes and cut at
// a hunk/file boundary rather than mid-hunk.
func collectReviewDiff(ctx context.Context, token, ws string) string {
	ref := "origin/main...HEAD"
	stat, err := runGit(ctx, token, ws, "diff", "--stat", ref)
	if err != nil {
		ref = "main...HEAD"
		stat, err = runGit(ctx, token, ws, "diff", "--stat", ref)
		if err != nil {
			return ""
		}
	}
	diff, err := runGit(ctx, token, ws, "diff", ref)
	if err != nil {
		return ""
	}
	return formatReviewDiff(ws, stat, diff)
}

// collectReviewDeltaDiff gathers the changes introduced since the previously
// reviewed commit (iteration > 1). It falls back to the full branch diff when
// the previous commit is unknown or no longer resolvable.
func collectReviewDeltaDiff(ctx context.Context, token, ws, fromSHA string) string {
	if strings.TrimSpace(fromSHA) == "" {
		return collectReviewDiff(ctx, token, ws)
	}
	ref := fromSHA + "..HEAD"
	stat, err := runGit(ctx, token, ws, "diff", "--stat", ref)
	if err != nil {
		return collectReviewDiff(ctx, token, ws)
	}
	diff, err := runGit(ctx, token, ws, "diff", ref)
	if err != nil {
		return collectReviewDiff(ctx, token, ws)
	}
	return formatReviewDiff(ws, stat, diff)
}

// formatReviewDiff renders the reviewer-facing diff block, saves the complete
// patch to reviewDiffPath(ws), and caps the inline diff at maxDiffBriefRunes
// without splitting a hunk or a file.
func formatReviewDiff(ws, stat, diff string) string {
	fullPath := reviewDiffPath(ws)
	if err := os.WriteFile(fullPath, []byte(diff), 0o644); err != nil {
		slog.Warn("write full review diff", "path", fullPath, "error", err)
		fullPath = ""
	}
	prefix := "Diff stat:\n" + stat + "\n\nFull diff:\n"
	budget := maxDiffBriefRunes - len([]rune(prefix))
	if budget < 2000 {
		budget = 2000
	}
	compact, truncated := truncateDiffAtHunk(diff, budget)
	var b strings.Builder
	b.WriteString(prefix)
	b.WriteString(compact)
	if truncated {
		if compact != "" {
			b.WriteString("\n")
		}
		if fullPath != "" {
			b.WriteString(diffTruncatedNote)
		} else {
			b.WriteString("... (diff truncated)")
		}
	}
	if fullPath != "" {
		b.WriteString("\nFull diff saved to: " + fullPath)
	}
	return b.String()
}

// truncateDiffAtHunk caps a unified diff at maxRunes, keeping only complete
// files/hunks that fit within the limit. When even the first hunk does not fit
// it returns "" (the caller still has the full diff file path) instead of
// cutting a hunk in half.
func truncateDiffAtHunk(diff string, maxRunes int) (string, bool) {
	r := []rune(diff)
	if len(r) <= maxRunes {
		return diff, false
	}
	head := string(r[:maxRunes])
	best := ""
	for _, marker := range []string{"\ndiff --git ", "\n@@ "} {
		if before, _, ok := strings.CutLast(head, marker); ok && len(before) > len(best) {
			best = before
		}
	}
	if best == "" {
		return "", true
	}
	best = strings.TrimRight(best, "\n")
	if !strings.Contains(best, "\n@@ ") {
		return "", true
	}
	return best, true
}

// buildReviewerBrief assembles the reviewer prompt. The issue title/body, the
// design intent and the previous iteration's findings are embedded so the
// reviewer can judge the change against the requirements and verify that
// earlier findings were resolved; the diff is rendered by collectReviewDiff /
// collectReviewDeltaDiff. The full checklist and output rules live in the
// reviewer role definition; the compact reminder here keeps fallback runs
// functional. Layout follows the prefix-cache scheme: static instructions, then
// repository conventions, then the task, then design intent and previous
// findings, and only at the end the diff and the re-iteration note.
func buildReviewerBrief(index int64, title, body, designPlan, diffContext, conventions, previousFindings string, iteration int) string {
	diffBlock := strings.TrimSpace(diffContext)
	if diffBlock == "" {
		diffBlock = "No pre-collected diff is available — run git diff main...HEAD yourself."
	}
	b := `You are a code inspector, not a test runner: a CI runner already runs the tests. Do NOT run tests, builds, benchmarks, stress tests or linters. Use code-search MCP search_codebase from Code Mode (execute): await tools["code-search"].search_codebase({ query, repo, limit }); there is no bare search tool — only tools declared in request.tools may be called; inside execute, namespace discovery via the built-in search function is allowed (the ban applies only to top-level tool calls); verify every finding by reading the matched files.
Review Bugs & correctness (logic errors, edge cases, nil handling, error propagation, races, leaks, security, missing tests) and Code cleanliness & architecture (SRP, DRY, low coupling, layered architecture). At most 20 tool calls; never repeat identical calls or probe external tools. Follow your role instructions for the full rules.
Write concisely — aim for 300-500 words — with file:line references and a concrete suggested fix per finding; separate blocking defects from nits; do not restate the diff.
Write the entire review in English — all agents communicate with each other only in English, so never switch to another language even if the task text is in another language.
End strictly with one verdict: APPROVE, APPROVE WITH NITS, or REQUEST CHANGES.`
	if conventions != "" {
		b += "\n\nRepository conventions & architecture:\n" + conventions
	}
	b += fmt.Sprintf("\n\nTask:\nIssue #%d: %s\n\n%s", index, title, body)
	if plan := strings.TrimSpace(designPlan); plan != "" {
		b += "\n\nDesign intent (architect plan — judge the implementation against it):\n" + capRunes(plan, maxArchitectPlanRunes, planTruncatedNote)
	} else {
		b += "\n\nDesign intent: no architect plan was produced (simple task) — judge against the issue requirements."
	}
	if findings := strings.TrimSpace(previousFindings); findings != "" && iteration > 1 {
		b += "\n\nFindings from the previous review iteration (verify each is resolved; do not repeat resolved items):\n" + capRunes(findings, maxFeedbackRunes, findingsTruncatedNote)
	}
	b += "\n\nChanges to review (git diff):\n" + diffBlock
	if iteration > 1 {
		b += fmt.Sprintf("\n\nIteration %d: the diff covers changes since the previous reviewed commit (or the full branch diff if a delta was unavailable). Verify that every item from the previous iteration's findings is fixed without new bugs or architectural workarounds; do not open an endless loop of minor nits when the code is clean and meets the criteria.\n", iteration)
	}
	return b
}

// buildPRBody assembles the pull request description. The leading "Closes #N"
// makes Gitea close the issue when the PR is merged; that fires the issues
// "closed" webhook which drives unblockDependents.
func buildPRBody(index int64, title, body, designPlan, coderReport, reviewerOutput string) string {
	return fmt.Sprintf("Closes #%d\n\n"+`## 🎯 Проблема

%s

%s

## 🏗️ Дизайн и план (архитектор)

%s

## 💻 Реализация (кодер)

%s

## 🔍 Ревьюер

%s`, index, title, body, codeBlock(designPlan), codeBlock(coderReport), codeBlock(reviewerOutput))
}

func codeBlock(s string) string {
	if strings.TrimSpace(s) == "" {
		return "_не получено_"
	}
	return "```\n" + s + "\n```"
}
