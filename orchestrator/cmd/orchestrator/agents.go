package main

import (
	"bytes"
	"context"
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
	return runAgentWithFallback(ctx, primary, fallback, func(agent string) (string, error) {
		if agent != primary && onNodeSwitch != nil && nodeForRole(primary) != nodeForRole(agent) {
			onNodeSwitch(primary, agent)
		}
		remaining := time.Until(deadline)
		if remaining <= 0 {
			return "", fmt.Errorf("opencode %s: %w: stage deadline exceeded", agent, errAgentTimeout)
		}
		return runOpencode(ctx, o.cfg.OpenCodeBin, dir, agent, brief, remaining)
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
	case defaultArchitectAgent:
		return 93 // bright yellow
	case defaultCoderAgent, coderAgentMid, coderAgentHeavy:
		return 92 // bright green
	case defaultReviewerAgent:
		return 95 // bright magenta
	case defaultFallbackAgent:
		return 94 // bright blue
	default:
		return 37 // white
	}
}

func runOpencode(ctx context.Context, bin, dir, agent, brief string, timeout time.Duration) (string, error) {
	parentDeadline, hasParentDeadline := ctx.Deadline()
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	agentDeadline, _ := ctx.Deadline()
	// --standalone gives this run a private server, so the environment flag
	// below is honored even when the shared background server is already
	// running. Project config discovery is disabled so interactive ai-factory
	// workflow instructions do not leak into pipeline role sessions; each role
	// follows only its self-contained brief.
	cmd := exec.CommandContext(ctx, bin, opencodeArgs(agent, brief)...)
	cmd.Dir = dir
	cmd.Env = opencodeEnv()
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

// opencodeArgs builds the headless invocation for a pipeline role.
func opencodeArgs(agent, brief string) []string {
	return []string{"run", "--standalone", "--auto", "--print-logs", "--log-level", "info", "--agent", agent, brief}
}

// opencodeEnv returns the environment for headless role runs. Project config
// discovery is disabled so project-level instructions (such as the interactive
// ai-factory workflow) never reach pipeline sessions.
func opencodeEnv() []string {
	return append(os.Environ(), "OPENCODE_DISABLE_PROJECT_CONFIG=1")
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

// maxRepoConventionsRunes caps the repository conventions block injected into
// every agent brief (~2000 tokens) so a large CONVENTIONS.md cannot blow up the
// 64k context of the local models.
const maxRepoConventionsRunes = 8000

// loadRepoConventions reads the target repository's convention files from the
// workspace root, in priority order: CONVENTIONS.md then ARCHITECTURE.md
// (case-sensitive standard names). When both exist they are merged under
// per-file headers; when neither exists it returns "". The combined text is
// capped at maxRepoConventionsRunes runes with a truncation note.
func loadRepoConventions(ws string) string {
	var parts []string
	for _, name := range []string{"AGENTS.md", "CONVENTIONS.md", "ARCHITECTURE.md"} {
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
// is byte-identical for all tasks of one repository.
func buildScoutBrief(index int64, title, body, repo, conventions string) string {
	b := `You are the context scout. Before the architect designs the solution, gather verified context for the repository.
Use the code-search MCP tool (search_codebase) to locate the relevant code, then open the files you find and verify them: modules, symbols, types, call sites, configs, tests and conventions. Call it from Code Mode (execute) as: await tools["code-search"].search_codebase({ query, repo, limit }); discover the namespace with search({ namespace: "code-search" }) if needed.

All agents communicate with each other only in English. Return a compact context brief in English (never switch to Russian or another language even if the task text is in another language):
- relevant files and symbols with file:line references;
- call chains and data flow of the affected parts;
- existing patterns and conventions the change must follow;
- existing tests and verification commands found in the repository;
- risks, constraints and open questions for the architect.

Do not modify any files. Do NOT run git commit or git push; the orchestrator performs all git operations.`
	b += repoContextBlock(repo, conventions)
	b += fmt.Sprintf("\n\nTask to investigate:\nIssue #%d: %s\n\n%s", index, title, body)
	return b
}

// buildArchitectBrief assembles the architect prompt with the same prefix-cache
// layout: static instructions first, repository context second, and the task
// data plus the scout context at the very end.
func buildArchitectBrief(index int64, title, body, repo, scoutContext, conventions string) string {
	context := scoutContext
	if strings.TrimSpace(context) == "" {
		context = "No scout context is available — explore the codebase yourself."
	}
	b := `You are the software architect. Use the code-search MCP tool (search_codebase) to verify the provided context and find anything missing in the repository. Call it from Code Mode (execute) as: await tools["code-search"].search_codebase({ query, repo, limit }); discover the namespace with search({ namespace: "code-search" }) if needed.
Produce a design and a step-by-step implementation plan for this task. Write your response in English — all agents communicate with each other only in English, so never switch to another language even if the task text is in another language.

Response budget:
- target 300-600 words; hard maximum 1000 words;
- simple task (1-2 files, no new interfaces or migrations): 300-400 words;
- do not restate the issue or existing code;
- do not paste whole files, full diffs, or long code blocks; code is allowed only as fragments of 5-10 lines and only when absolutely necessary.

Response structure: a short solution description, files and functions to change, a numbered plan, risks, and verification criteria.

Exploration budget:
- gather context with at most 20 tool calls; prefer the scout brief and code-search over broad shell exploration;
- never empirically verify behavior of external tools (the opencode CLI itself, LLM providers): no fake servers, request capture, or experiments against them. If such behavior is unknown or ambiguous (e.g. config merge-vs-replace semantics), state it as an explicit assumption and risk in the design instead;
- if a question cannot be answered from the repository within the budget, write the design with a stated assumption rather than continuing to explore.

⚠️ IMPORTANT: the plan must NOT contain git commit / git push steps. The orchestrator performs all git operations (commit, push) — do not add them to the plan and do not run them.`
	b += repoContextBlock(repo, conventions)
	b += fmt.Sprintf("\n\nTask:\nIssue #%d: %s\n\n%s\n\nContext brief from the scout:\n%s", index, title, body, context)
	return b
}

// buildCoderBrief assembles the coder prompt. The prefix up to the "Feedback"
// section is identical across iterations 1..N of one task (task data and plan
// do not change between iterations), so only the feedback tail invalidates the
// KV cache on review-loop iterations. The coder-mid escalation level gets an
// extra reasoning-discipline note appended at the very end — after the feedback
// tail — so the cacheable prefix stays byte-identical to the base-coder brief.
func buildCoderBrief(index int64, title, body, designPlan, feedback, conventions, agent string) string {
	plan := designPlan
	if strings.TrimSpace(plan) == "" {
		plan = "No architect plan is required — implement the task directly from the issue description."
	}
	b := `You are the implementation coder. First check whether the task is already implemented in the repository. If it is and verification confirms it, make no edits and start your report with the line NO_CHANGES_REQUIRED. Otherwise implement the changes in the current workspace, then run go test -timeout 30s ./... and go vet ./... and fix any failures. Write your report in English — all agents communicate with each other only in English, so never switch to another language even if the task text is in another language.
Do not leave build artifacts in the working tree (the repository binary, *.test files, bin/): the orchestrator ignores them, but they must not be committed.
When the plan does not name the exact files or you need to locate existing patterns and call sites, use the code-search MCP tool (search_codebase) from Code Mode (execute) as: await tools["code-search"].search_codebase({ query, repo, limit }); discover the namespace with search({ namespace: "code-search" }) if needed, then read the matched files to verify before editing.

⚠️ IMPORTANT: do NOT run git commit or git push. Leave all changes in the working tree — the orchestrator will commit and push them.`
	if conventions != "" {
		b += "\n\nRepository conventions & architecture:\n" + conventions
	}
	b += fmt.Sprintf("\n\nTask:\nIssue #%d: %s\n\n%s\n\nImplementation plan (architect):\n%s", index, title, body, plan)
	if feedback != "" {
		b += "\n\nFeedback and errors from previous iterations:\n" + feedback
	}
	if agent == coderAgentMid {
		b += "\n\nReasoning discipline: keep your internal thinking focused and linear. Once you verify a file and decide on an edit, apply it immediately — never re-verify or re-derive the same logic multiple times inside your reasoning block."
	}
	return b
}

// collectReviewDiff gathers the branch diff (stat + full patch) against
// origin/main so the reviewer receives ready-made context in its brief instead
// of exploring the repository with git itself. It falls back to main...HEAD when
// origin/main is not available (e.g. isolated test workspaces) and returns ""
// when neither ref resolves. The combined output is capped at 12000 runes to
// keep the brief small and the stage fast.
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
	combined := "Diff stat:\n" + stat + "\n\nFull diff:\n" + diff
	const truncNote = "\n... (diff truncated; use read/git show for remaining files)"
	if r := []rune(combined); len(r) > 12000 {
		combined = string(r[:12000]) + truncNote
	}
	return combined
}

// buildReviewerBrief assembles the reviewer prompt. The issue title/body and a
// pre-collected git diff are embedded so the reviewer can start judging right
// away instead of searching the whole repository; the checklist and the output
// budget are deliberately narrow to keep the stage fast. Layout follows the
// prefix-cache scheme: static instructions, then repository conventions, then
// the task, and only at the end the diff (and the re-iteration note).
func buildReviewerBrief(index int64, title, body, diffContext, conventions string, iteration int) string {
	diffBlock := strings.TrimSpace(diffContext)
	if diffBlock == "" {
		diffBlock = "No pre-collected diff is available — run git diff main...HEAD yourself."
	}
	b := `You are a code inspector, not a test runner. A CI runner already runs the test suite. Do NOT run tests, builds, benchmarks, stress tests or linters. Use the code-search MCP tool (search_codebase) to check the direct call sites of changed functions and layer boundaries — a few focused queries are enough; do not walk the whole repository. Call it from Code Mode (execute) as: await tools["code-search"].search_codebase({ query, repo, limit }); discover the namespace with search({ namespace: "code-search" }) if needed, and verify every finding by reading the matched files.

Review checklist — keep strict control over both defects and code quality:
- Bugs & correctness: logic errors, misunderstood requirements, edge cases and boundaries, nil handling (pointers/maps/slices/interfaces/channels), error propagation and wrapping, concurrency races, resource leaks, security, broken call sites, missing or stale tests.
- Code cleanliness & architecture: clear responsibilities (SRP), DRY (no duplicated logic), low coupling, clean public APIs, layered architecture boundaries (business logic must not leak into transport, handlers, CLI or raw SQL), idiomatic Go naming and conventions.

Write concisely and to the point — aim for 300-500 words — with exact file:line references and a concrete suggested fix for every finding; do not restate the diff. Separate blocking defects from nits.

Write the entire review in English — all agents communicate with each other only in English, so never switch to another language even if the task text is in another language. Keep code, paths, identifiers and quoted output verbatim.
End strictly with one verdict: APPROVE, APPROVE WITH NITS, or REQUEST CHANGES.`
	if conventions != "" {
		b += "\n\nRepository conventions & architecture:\n" + conventions
	}
	b += fmt.Sprintf("\n\nTask:\nIssue #%d: %s\n\n%s", index, title, body)
	b += "\n\nChanges to review (git diff):\n" + diffBlock
	if iteration > 1 {
		b += fmt.Sprintf("\n\nIteration %d: verify that the previous iteration's findings are fixed without new bugs or architectural workarounds; do not open an endless loop of minor nits when the code is clean and meets the criteria.\n", iteration)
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
