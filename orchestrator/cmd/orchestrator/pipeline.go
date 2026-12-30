package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	codegitea "code.gitea.io/sdk/gitea"
)

// processIssue runs the full pipeline for a single task. Terminal, expected
// outcomes (no coder changes, loops exhausted) are handled in-band with comments
// and labels and return nil; only unexpected errors are returned. Revision tasks
// (isRevision, from the ai-revise label) reuse the existing ai/issue-N branch and
// open PR: human review feedback seeds the coder loop and finalize updates the
// existing PR instead of creating a new one.
func (o *orchestrator) processIssue(ctx context.Context, t task) (outcome taskOutcome, err error) {
	owner, repo, index := t.owner, t.repo, t.index
	title, body := t.title, t.body
	skipArchitect, autoMerge := t.skipArchitect, t.autoMerge
	isRevision, prIndex := t.isRevision, t.prIndex

	// Status tracking for GET /status (aistatus): register the task while the
	// pipeline runs and clear it on any exit path (success, failure, pause).
	preinitializeRepoMetrics(repo)
	o.setRunning(t, "preparing workspace", "")
	defer o.clearRunning(t.key)

	outcomeRecorded := false
	defer func() {
		// A cancelled context means a human paused the task via ai-paused: it is
		// not a failure and must not be counted as one.
		if !outcomeRecorded && ctx.Err() == nil {
			tasksTotal.WithLabelValues(repo, "failed").Inc()
		}
	}()

	// Bounded HTTP client: a Gitea call (CreateIssue, labels, comments) must not
	// hang the pipeline forever when the API is unreachable — every request gets
	// the same cap as the dependency check.
	client, err := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken(o.cfg.GiteaToken),
		codegitea.SetHTTPClient(&http.Client{Timeout: dependencyCheckTimeout}))
	if err != nil {
		return outcomeNone, fmt.Errorf("create gitea client: %w", err)
	}

	// Revision tasks triggered from a pull_request webhook carry no issue
	// title/body: fetch the source issue so the coder brief keeps its context.
	if title == "" {
		issue, _, gerr := client.GetIssue(owner, repo, index)
		if gerr != nil {
			return outcomeNone, fmt.Errorf("fetch source issue %d for revision: %w", index, gerr)
		}
		title, body = issue.Title, issue.Body
	}

	// 1. Ensure labels exist and transition the issue state.
	labelIDs := o.ensureRepoLabels(ctx, client, owner, repo)

	// Add ai-in-progress first so that every orchestrator-originated label
	// transition during processing is covered by the handleWebhook in-progress
	// guard. This shrinks the window where a failed best-effort trigger-label
	// removal below could otherwise re-queue the task.
	if inProgressID := labelIDs[labelAIInProgress]; inProgressID > 0 {
		if err := addIssueLabel(ctx, client, owner, repo, index, inProgressID); err != nil {
			slog.Warn("add ai-in-progress label", "error", err)
		}
	}
	// Remove ALL trigger labels (ai-ready, ai-simple, ai-auto, ai-simple-auto,
	// ai-revise): they are triggers, so like ai-ready they must be cleared at
	// pipeline start. Otherwise finalize() removing ai-in-progress at completion
	// would leave a trigger label on the issue (with no ai-in-progress) and
	// re-trigger the pipeline forever.
	for _, name := range []string{labelAIReady, labelAISimple, labelAIAuto, labelAISimpleAuto, labelAIRevise} {
		if id := labelIDs[name]; id > 0 {
			if err := removeIssueLabel(ctx, client, owner, repo, index, id); err != nil {
				slog.Warn("remove trigger label", "label", name, "error", err)
			}
		}
	}
	// ready-for-human is stale once work starts again (a revision sends the PR
	// back through CI/reviewer): take it off the issue and, when known, the PR.
	if readyID := labelIDs[labelReadyHuman]; readyID > 0 {
		if err := removeIssueLabel(ctx, client, owner, repo, index, readyID); err != nil {
			slog.Warn("remove ready-for-human label from issue", "error", err)
		}
		if prIndex > 0 {
			if err := removeIssueLabel(ctx, client, owner, repo, prIndex, readyID); err != nil {
				slog.Warn("remove ready-for-human label from PR", "pr", prIndex, "error", err)
			}
		}
	}
	// Remove ai-paused too: resuming means the user put ai-ready back (possibly
	// without taking ai-paused off by hand), so the pipeline must not stay paused.
	if pausedID := labelIDs[labelAIPaused]; pausedID > 0 {
		if err := removeIssueLabel(ctx, client, owner, repo, index, pausedID); err != nil {
			slog.Warn("remove ai-paused label", "error", err)
		}
	}
	// Remove ai-blocked too: the task is being processed now, so a stale blocked
	// marker from an earlier run must not survive into the pipeline.
	if blockedID := labelIDs[labelAIBlocked]; blockedID > 0 {
		if err := removeIssueLabel(ctx, client, owner, repo, index, blockedID); err != nil {
			slog.Warn("remove ai-blocked label", "error", err)
		}
	}

	// Dependency gate: an issue with open blockers must not be worked on. Mark it
	// ai-blocked, put its original trigger label back and return; the issues
	// "closed" webhook re-queues it once its blockers are gone (see
	// unblockDependents). A failed dependency check never blocks the task: log
	// and continue.
	openDeps, derr := getOpenDependencies(ctx, o.cfg, owner, repo, index)
	if derr != nil {
		slog.Warn("check dependencies failed, continuing", "issue", index, "error", derr)
	} else if len(openDeps) > 0 {
		removeInProgressLabel(ctx, client, owner, repo, index)
		if blockedID := labelIDs[labelAIBlocked]; blockedID > 0 {
			if err := addIssueLabel(ctx, client, owner, repo, index, blockedID); err != nil {
				slog.Warn("add ai-blocked label", "error", err)
			}
		}
		// Preserve the original trigger label so the issue keeps its routing
		// (ai-simple/ai-simple-auto skip scout/architect; ai-auto/ai-simple-auto
		// auto-merge) through the block/unblock cycle: unblockDependents only
		// removes ai-blocked, and the resulting webhook re-queues the task with
		// the preserved label. ai-blocked is added first, so the webhook for this
		// re-add hits the ai-blocked guard in handleWebhook instead of re-queueing
		// the task (no block loop).
		triggerID := labelIDs[labelAIReady]
		switch {
		case skipArchitect && autoMerge:
			triggerID = labelIDs[labelAISimpleAuto]
		case skipArchitect:
			triggerID = labelIDs[labelAISimple]
		case autoMerge:
			triggerID = labelIDs[labelAIAuto]
		}
		if triggerID > 0 {
			if err := addIssueLabel(ctx, client, owner, repo, index, triggerID); err != nil {
				slog.Warn("re-add trigger label", "error", err)
			}
		}
		commentIssue(client, owner, repo, index, fmt.Sprintf("⏳ Задача заблокирована открытыми зависимостями (%s). Запустится автоматически после их закрытия.", formatIssueRefs(openDeps)))
		outcomeRecorded = true
		slog.Info("issue blocked by open dependencies", "issue", index, "deps", openDeps)
		return outcomeNone, nil
	}

	branch := fmt.Sprintf("ai/issue-%d", index)
	var designPlan, scoutContext, coderReport, reviewerOutput, feedback, previousReviewFindings string
	var humanFeedback, prevReviewedSHA string

	// ai-revise: resolve the open PR (the webhook may carry only the issue
	// number), collect the human's review comments and keep them as the coder's
	// revision requirements (prepended to the latest stage feedback) and as the
	// reviewer's design intent. The branch already
	// carries the previous session's commits, so initialTree differs from
	// origin/main and the existing stalledOnEarlierChanges logic covers a coder
	// iteration that makes no progress.
	if isRevision {
		if prIndex == 0 {
			found, ferr := findOpenPullRequest(client, owner, repo, branch)
			if ferr != nil {
				return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index, fmt.Sprintf("не найден открытый Pull Request для ветки %s: %v", branch, ferr))
			}
			if found == 0 {
				return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index, fmt.Sprintf("не найден открытый Pull Request для ветки %s", branch))
			}
			prIndex = found
		}
		o.setRunningStage(t.key, "collecting human feedback", "")
		var n int
		humanFeedback, n = o.collectHumanFeedback(client, owner, repo, index, prIndex)
		// Sync-loop feedback (issue #37) collected from the upstream PR rides
		// with the task: prepend it so it always reaches the coder even though
		// the loop's local summary comment is bot-filtered here.
		if t.externalFeedback != "" {
			humanFeedback = t.externalFeedback + "\n\n" + humanFeedback
			// Count the upstream remarks (formatUpstreamFeedback's "- **…"
			// entries) so the start comment does not report 0 when every remark
			// came from the external PR/MR.
			for line := range strings.SplitSeq(t.externalFeedback, "\n") {
				if strings.HasPrefix(line, "- **") {
					n++
				}
			}
		}
		humanFeedback = strings.TrimSpace(humanFeedback)
		// Long review threads are condensed into a compact edit list so later
		// comments survive the composeCoderFeedback ceiling (fail-open).
		humanFeedback = condenseHumanFeedback(ctx, o.cfg.LLMGatewayURL, humanFeedback)
		commentIssue(client, owner, repo, index, fmt.Sprintf("🔁 Доработка по метке ai-revise: подхвачено %d замечаний/ревью человека (PR #%d). Запускаю кодера.", n, prIndex))
	}

	if _, _, err := client.CreateIssueComment(owner, repo, index, codegitea.CreateIssueCommentOption{
		Body: fmt.Sprintf("🤖 Оркестратор начал работу над задачей #%d", index),
	}); err != nil {
		slog.Warn("start comment failed", "error", err)
	}

	// 2. Prepare the workspace. Re-resolve the delivery mode from the live
	// labels first: a delivery label clicked right after the trigger (a second
	// webhook the queue-time snapshot missed) must already enable
	// syncUpstreamBaseBranch and the ff-only upstream->main mirror here.
	t.export = o.refreshTaskExport(client, owner, repo, index, t.export)
	ws, err := prepareWorkspace(ctx, o.cfg, owner, repo, index, t.export)
	if err != nil {
		return outcomeNone, fmt.Errorf("prepare workspace: %w", err)
	}
	slog.Info("workspace ready", "dir", ws)

	// Repository conventions (CONVENTIONS.md / ARCHITECTURE.md) are read once
	// and injected into every agent brief inside the KV-cacheable prefix.
	conventions := loadRepoConventions(ws)

	// 3. Re-index the repository — skipped when origin/main is unchanged since
	// the last successful index (see indexWorkspaceIfNeeded).
	o.setRunningStage(t.key, "indexing repository", "")
	o.indexWorkspaceIfNeeded(ctx, owner, repo, ws)

	// Capture the tree the task branch starts from (origin/main as of
	// prepareWorkspace) so a later no-diff iteration can tell "the task has no
	// changes at all" from "this iteration made no progress on a branch that
	// already carries changes from earlier iterations".
	initialTree, err := runGit(ctx, o.cfg.GiteaToken, ws, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return outcomeNone, fmt.Errorf("git rev-parse HEAD^{tree} (task start): %w", err)
	}
	// Revision tasks review only the delta made since this task started (the
	// branch already carries previously approved commits), so remember the
	// starting commit for collectReviewDeltaDiff.
	taskStartSHA, err := runGit(ctx, o.cfg.GiteaToken, ws, "rev-parse", "HEAD")
	if err != nil {
		return outcomeNone, fmt.Errorf("git rev-parse HEAD (task start): %w", err)
	}

	// 4. + 5. Scout, architect, then the coder/reviewer loop.
	for iteration := 1; iteration <= o.cfg.MaxReviewLoops; iteration++ {
		if iteration == 1 {
			if skipArchitect {
				slog.Info("architect skipped", "issue", index)
				if isRevision {
					commentIssue(client, owner, repo, index, "🔁 Доработка: шаги скаута и архитектора пропущены — работаю в существующей ветке.")
				} else {
					commentIssue(client, owner, repo, index, "⏭️ Задача помечена ai-simple/ai-simple-auto: шаги скаута и архитектора пропущены.")
				}
				designPlan = ""
			} else {
				commentIssue(client, owner, repo, index, "🔎 Скаут собирает контекст по задаче.")
				o.setRunningStage(t.key, "scout", "")
				scoutBrief := buildScoutBrief(index, title, body, repo, conventions)
				finishStage := beginStage("scout")
				scoutOut, scoutErr := runWithHeartbeat(ctx, client, owner, repo, index, iteration, "скаут", func() (string, error) {
					return o.runAgent(ctx, ws, o.cfg.ScoutAgent, o.cfg.FallbackAgent, scoutBrief)
				})
				finishStage()
				if scoutErr != nil {
					if ctx.Err() != nil {
						return outcomeNone, ctx.Err()
					}
					slog.Error("scout stage failed", "iteration", iteration, "error", scoutErr)
					return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index, o.agentStageFailureWithSummary(ctx, "скаут", scoutErr))
				}
				scoutContext = scoutOut
				slog.Info("scout done", "iteration", iteration, "chars", len(scoutContext))
				commentIssue(client, owner, repo, index, "🔎 Скаут собрал контекст. Запускаю архитектора.")

				commentIssue(client, owner, repo, index, "🏗️ Архитектор анализирует задачу.")
				o.setRunningStage(t.key, "architect", "")
				brief := buildArchitectBrief(index, title, body, repo, scoutContext, conventions)
				finishStage = beginStage("architect")
				out, err := runWithHeartbeat(ctx, client, owner, repo, index, iteration, "архитектор", func() (string, error) {
					return o.runAgent(ctx, ws, o.cfg.ArchitectAgent, o.cfg.ArchitectFallbackAgent, brief)
				})
				finishStage()
				if err != nil {
					if ctx.Err() != nil {
						return outcomeNone, ctx.Err()
					}
					slog.Error("architect stage failed", "iteration", iteration, "error", err)
					return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index, o.agentStageFailureWithSummary(ctx, "архитектор", err))
				}
				designPlan = out
				if len(designPlan) > architectWarnChars {
					slog.Warn("architect design exceeds budget", "chars", len(designPlan), "budget", architectWarnChars)
				}
				slog.Info("architect done", "iteration", iteration, "chars", len(out))
				commentIssue(client, owner, repo, index, "🏗️ Архитектор закончил.")
			}
		}

		// Starting level comes only from the explicit ai-coder-mid /
		// ai-coder-heavy labels on the task; the labels are not stripped at
		// pipeline start, so blocked/resumed and revised issues keep their
		// level.
		startLevel := t.coderStartLevel
		coderAgent := selectCoderAgentFrom(iteration, startLevel)
		coderBrief := buildCoderBrief(index, title, body, designPlan, composeCoderFeedback(humanFeedback, feedback), conventions, coderAgent)

		// Capture the base tree before the coder run so changes are decided by
		// comparing repository tree content, not just whether HEAD moved. A coder
		// can move HEAD (empty commit, or commit-then-revert) while leaving the tree
		// identical to the base. Per-iteration so a review-loop iteration compares
		// against the previous iteration's commit.
		baseTree, err := runGit(ctx, o.cfg.GiteaToken, ws, "rev-parse", "HEAD^{tree}")
		if err != nil {
			return outcomeNone, fmt.Errorf("git rev-parse HEAD^{tree} (before coder): %w", err)
		}

		commentIssue(client, owner, repo, index, fmt.Sprintf("💻 Запускаю кодера (итерация %d, уровень: %s).", iteration, coderAgent))
		o.setRunningStage(t.key, fmt.Sprintf("coder (iteration %d, %s)", iteration, coderAgent), "")
		finishStage := beginStage("coder")
		out, err := runWithHeartbeat(ctx, client, owner, repo, index, iteration, "кодер", func() (string, error) {
			return o.runAgent(ctx, ws, coderAgent, o.cfg.FallbackAgent, coderBrief)
		})
		finishStage()
		if err != nil {
			if ctx.Err() != nil {
				return outcomeNone, ctx.Err()
			}
			slog.Error("coder stage failed", "iteration", iteration, "error", err)
			// A coder timeout on an issue that has not been decomposed before is
			// handed to the architect for auto-decomposition instead of going
			// straight to ai-failed. The isDecomposed guard stops a subtask from
			// being decomposed again after its own timeout: it fails normally.
			if shouldAutoDecompose(err, t) {
				commentIssue(client, owner, repo, index, "⏱️ Кодер упёрся в таймаут — передаю задачу архитектору для автоматической декомпозиции.")
				o.setRunningStage(t.key, "decompose", "")
				createdNums, derr := o.decomposeTimedOutIssue(ctx, client, ws, t, title, body, scoutContext, designPlan, out, conventions)
				if derr == nil {
					removeWorkspace(o.cfg, repo, index)
					removeInProgressLabel(ctx, client, owner, repo, index)
					if decID := labelIDs[labelAIDecomposed]; decID > 0 {
						if err := addIssueLabel(ctx, client, owner, repo, index, decID); err != nil {
							slog.Warn("add ai-decomposed label", "error", err)
						}
					}
					commentIssue(client, owner, repo, index, fmt.Sprintf("🧩 Задача автоматически разбита архитектором на подзадачи: %s. Каждая поставлена в очередь с исходной триггер-меткой и ссылкой на родительскую задачу.", formatIssueRefs(createdNums)))
					o.pushTelegram(fmt.Sprintf("🧩 Задача %s/%s #%d (%s) упёрлась в таймаут кодера и автоматически разбита архитектором на %d подзадач: %s", owner, repo, index, title, len(createdNums), formatIssueRefs(createdNums)))
					outcomeRecorded = true
					tasksTotal.WithLabelValues(repo, "decomposed").Inc()
					slog.Info("issue decomposed into subtasks", "issue", index, "subtasks", createdNums)
					return outcomeCompleted, nil
				}
				slog.Warn("auto-decomposition failed", "issue", index, "error", derr)
				return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index, fmt.Sprintf("кодер упёрся в таймаут (%d мин), и автоматическая декомпозиция также не удалась: %v", int(o.cfg.AgentTimeout.Minutes()), derr))
			}
			return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index, o.agentStageFailureWithSummary(ctx, "кодер", err))
		}
		coderReport = out
		slog.Info("coder done", "iteration", iteration, "chars", len(out))

		// Decide whether the coder changed the repository by comparing the final
		// HEAD tree against the base tree. Any uncommitted changes are committed
		// first, so a dirty tree restored to the base and committed is still detected
		// as no change. This avoids pushing (and starting CI for) an empty commit or a
		// commit that reverts the tree back to the base.
		changed, headSHA, err := resolveCoderResult(ctx, o.cfg, ws, index, baseTree)
		if err != nil {
			return outcomeNone, fmt.Errorf("resolve coder result: %w", err)
		}
		if !changed {
			slog.Warn("coder produced no changes", "iteration", iteration)
			stalled := stalledOnEarlierChanges(initialTree, baseTree)
			if noChangesNeedsReview(nil, coderReport) && !stalled {
				declared := noChangesRequired(coderReport)
				if declared {
					slog.Info("coder reported no changes required", "iteration", iteration)
				} else {
					slog.Info("coder finished without changes, requesting human review", "iteration", iteration)
				}
				if nerr := markNoChanges(ctx, client, o.cfg, owner, repo, index, coderReport, declared); nerr != nil {
					return outcomeNone, nerr
				}
				outcomeRecorded = true
				tasksTotal.WithLabelValues(repo, "no_changes").Inc()
				return outcomeNoChanges, nil
			}
			// Iteration > 1 on a branch that already carries commits: the coder
			// explicitly confirms NO_CHANGES_REQUIRED after reviewer feedback — it
			// believes its earlier fixes addressed the remarks. That is not a stall
			// to fail: hand the branch to human review with the coder's report
			// instead of ai-failed. Silent stalls and returns after CI/fast-gate
			// feedback keep failing below.
			if stalled && noChangesRequired(coderReport) && strings.HasPrefix(feedback, "[reviewer]") {
				slog.Info("coder confirmed no changes after reviewer feedback; handing branch to human review", "iteration", iteration)
				autoMerge = false
				commentIssue(client, owner, repo, index, formatCoderReportComment(coderReport)+
					"\n\n✅ Кодер подтвердил, что правки после замечаний ревьюера уже внесены — передаю ветку на ручное ревью.")
				t.export = o.refreshTaskExport(client, owner, repo, index, t.export)
				o.setRunningStage(t.key, "finalizing", "")
				// The PR description must carry the coder's confirmation next to
				// the previous reviewer verdict: reviewerOutput alone still says
				// REQUEST CHANGES from the earlier iteration.
				reviewSummary := reviewerOutput
				if trimmed := strings.TrimSpace(coderReport); trimmed != "" {
					if strings.TrimSpace(reviewSummary) == "" {
						reviewSummary = "Coder response: " + trimmed
					} else {
						reviewSummary += "\n\nCoder response: " + trimmed
					}
				}
				if _, ferr := o.finalize(ctx, client, owner, repo, index, branch, title, body, designPlan, coderReport, reviewSummary, autoMerge, isRevision, prIndex, t.export); ferr != nil {
					return outcomeNone, ferr
				}
				outcomeRecorded = true
				tasksTotal.WithLabelValues(repo, "success").Inc()
				return outcomeCompleted, nil
			}
			if strings.TrimSpace(coderReport) != "" {
				commentIssue(client, owner, repo, index, formatCoderReportComment(coderReport))
			}
			reason := "кодер не внёс изменений в репозиторий"
			if stalled {
				reason = fmt.Sprintf("кодер не внёс новых изменений на итерации %d, хотя ветка %s уже содержит изменения — обратная связь CI/ревью не обработана", iteration, branch)
			}
			return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index, reason)
		}

		slog.Info("coder produced changes", "iteration", iteration, "sha", headSHA)

		// Read-only fast gate before push: never spend Docker CI on code that does
		// not even format or vet cleanly. The orchestrator only checks files here;
		// fixing them is the coder's job on the next iteration.
		o.setRunningStage(t.key, "fast gate", "")
		gateFeedback, passed := runFastGate(ctx, ws)
		if !passed {
			slog.Warn("fast gate failed, skipping push and CI", "iteration", iteration)
			if iteration >= o.cfg.MaxReviewLoops {
				return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index,
					"исчерпаны попытки: код не прошёл локальную проверку gofmt/go vet")
			}
			commentIssue(client, owner, repo, index, fmt.Sprintf(
				"⚡ Локальная проверка (gofmt / go vet) не пройдена — пропускаю CI и возвращаю кодеру (итерация %d).", iteration))
			feedback = "[fast-gate]\n" + compactFailureLog(ctx, o.cfg.LLMGatewayURL, gateFeedback) + "\n"
			continue
		}

		if _, err := runGit(ctx, o.cfg.GiteaToken, ws, "push", "--force-with-lease", "-u", "origin", branch); err != nil {
			return outcomeNone, fmt.Errorf("git push: %w", err)
		}

		// 6. Wait for CI.
		commentIssue(client, owner, repo, index, fmt.Sprintf("💻 Кодер закончил (итерация %d). Запускаю CI.", iteration))
		o.setRunningStage(t.key, "waiting for CI", "")
		finishStage = beginStage("ci")
		ciFeedback, outcome, cerr := pollCI(ctx, client, owner, repo, headSHA, o.cfg.CITimeout)
		finishStage()
		if cerr != nil {
			slog.Warn("CI polling failed, skipping CI", "error", cerr)
			ciRuns.WithLabelValues(repo, "skipped").Inc()
		}
		switch outcome {
		case "failure":
			slog.Warn("CI failed, returning to coder", "iteration", iteration, "feedback", ciFeedback)
			ciRuns.WithLabelValues(repo, "failure").Inc()
			commentIssue(client, owner, repo, index, fmt.Sprintf("⚠️ CI не прошёл. Возвращаюсь к кодеру (итерация %d).", iteration))
			feedback = compactFailureLog(ctx, o.cfg.LLMGatewayURL, ciFeedback)
			continue
		case "none":
			slog.Info("no CI configured, skipping CI")
			ciRuns.WithLabelValues(repo, "skipped").Inc()
			commentIssue(client, owner, repo, index, "ℹ️ CI не настроен, пропускаю проверку.")
		case "timeout":
			slog.Warn("CI still pending after timeout; reviewer runs, but finalize waits for the CI gate",
				"iteration", iteration, "ciTimeout", o.cfg.CITimeout)
			ciRuns.WithLabelValues(repo, "timeout").Inc()
			commentIssue(client, owner, repo, index, fmt.Sprintf(
				"⏳ CI не завершился за %s. Pull Request будет создан только после подтверждения результата CI.",
				o.cfg.CITimeout))
		case "success":
			slog.Info("CI passed")
			ciRuns.WithLabelValues(repo, "success").Inc()
			commentIssue(client, owner, repo, index, "✅ CI прошёл.")
		}

		// Reviewer: hand it the issue context, design intent, previous findings and
		// a pre-collected diff so it can judge immediately instead of exploring the
		// repository itself. Revision tasks (ai-revise) review only the delta made
		// since the task started on EVERY iteration — including a repeat iteration
		// after a no-change answer, where prevReviewedSHA would otherwise hand the
		// reviewer an empty diff: the branch was already reviewed and approved
		// before this task, and a full re-review burns the reviewer's step budget on
		// unchanged code (issue #45 incident). Other tasks use the delta since the
		// previous reviewed commit from iteration 2 on; collectReviewDeltaDiff falls
		// back to the full branch diff when that commit is not resolvable.
		var diffCtx string
		switch {
		case isRevision:
			diffCtx = collectReviewDeltaDiff(ctx, o.cfg.GiteaToken, ws, taskStartSHA)
		case iteration > 1 && prevReviewedSHA != "":
			diffCtx = collectReviewDeltaDiff(ctx, o.cfg.GiteaToken, ws, prevReviewedSHA)
		default:
			diffCtx = collectReviewDiff(ctx, o.cfg.GiteaToken, ws)
		}
		designIntent := designPlan
		if strings.TrimSpace(designIntent) == "" && humanFeedback != "" {
			designIntent = "Human revision requests:\n" + humanFeedback
		}
		revBrief := buildReviewerBrief(index, title, body, designIntent, diffCtx, conventions, previousReviewFindings, iteration, isRevision)
		// Post the stage transition unconditionally: CI may be absent, timed out
		// or have failed to poll, and without this comment the task looks stalled
		// until the reviewer's first heartbeat or verdict.
		commentIssue(client, owner, repo, index, fmt.Sprintf("🔍 Запускаю ревьюера (итерация %d).", iteration))
		o.setRunningStage(t.key, fmt.Sprintf("reviewer (iteration %d)", iteration), "")
		finishStage = beginStage("reviewer")
		revOut, revErr := runWithHeartbeat(ctx, client, owner, repo, index, iteration, "ревьюер", func() (string, error) {
			return o.runAgent(ctx, ws, o.cfg.ReviewerAgent, o.cfg.ReviewerFallbackAgent, revBrief)
		})
		finishStage()
		if revErr != nil {
			if ctx.Err() != nil {
				return outcomeNone, ctx.Err()
			}
			slog.Error("reviewer stage failed", "iteration", iteration, "error", revErr)
			return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index, o.agentStageFailureWithSummary(ctx, "ревьюер", revErr))
		}
		// A reviewer cut off by its step limit can end without any verdict marker;
		// parseVerdictWithFallback would read that fragment as REQUEST CHANGES and
		// send the coder an unusable fragment. Re-run once with the same brief plus
		// a no-tools requirement to answer from the already-embedded diff and emit
		// a final Verdict: line. The retry result replaces the original only when
		// it succeeds and the task was not cancelled meanwhile.
		if !hasExplicitVerdict(revOut) {
			slog.Info("reviewer output lacks an explicit verdict; retrying once", "iteration", iteration)
			finishStage = beginStage("reviewer")
			retryOut, retryErr := runWithHeartbeat(ctx, client, owner, repo, index, iteration, "ревьюер", func() (string, error) {
				return o.runAgent(ctx, ws, o.cfg.ReviewerAgent, o.cfg.ReviewerFallbackAgent, revBrief+reviewerVerdictRetryNote)
			})
			finishStage()
			if retryErr != nil {
				slog.Warn("reviewer verdict retry failed; keeping the original output", "iteration", iteration, "error", retryErr)
			} else if ctx.Err() == nil && strings.TrimSpace(retryOut) != "" {
				// An empty retry answer must not erase the first pass's text.
				revOut = retryOut
			}
		}
		reviewerOutput = revOut
		previousReviewFindings = revOut
		prevReviewedSHA = headSHA
		// Normalize the reviewer's free-form verdict with the cloud fast role,
		// falling back to the local keyword parser if the gateway is down.
		v := parseVerdictWithFallback(ctx, o.cfg.LLMGatewayURL, revOut)
		slog.Info("reviewer done", "iteration", iteration, "verdict", v)
		commentIssue(client, owner, repo, index, fmt.Sprintf("🔍 Ревьюер (итерация %d): %s.", iteration, v))

		switch {
		case v.approved():
			slog.Info("change approved by reviewer", "iteration", iteration, "verdict", v.String())
			// Final CI gate: ready-for-human is only granted with confirmed green
			// CI. The main poll may have timed out while jobs were still running, so
			// re-check the head SHA before creating the PR. outcome == "none" means
			// no CI is configured for this repo — nothing to confirm, proceed as before.
			if outcome != "none" {
				o.setRunningStage(t.key, "CI gate", "")
				gateOutcome, gateFeedback := checkCIGate(ctx, client, owner, repo, headSHA, ciGateTimeout)
				if ctx.Err() != nil {
					// Human paused during the gate wait (ai-paused cancels the task
					// context): unwind as a pause instead of finalizing or failing.
					slog.Info("CI gate interrupted by task cancellation", "iteration", iteration)
					return outcomeNone, ctx.Err()
				}
				switch gateOutcome {
				case "success":
					// Green — proceed to finalize below.
				case "none":
					// No CI signal for the commit at all (the main poll errored before
					// observing any status): same semantics as the main poll's "none" —
					// treat as no CI configured and proceed.
					slog.Info("CI gate: no statuses found for head SHA; proceeding as if CI is not configured",
						"iteration", iteration)
				case "failure":
					ciRuns.WithLabelValues(repo, "gate-failure").Inc()
					slog.Warn("CI failed at the final gate; sending changes back to coder",
						"iteration", iteration)
					if iteration >= o.cfg.MaxReviewLoops {
						return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index,
							"CI не подтверждён на финальной проверке (исчерпаны итерации)")
					}
					commentIssue(client, owner, repo, index, fmt.Sprintf(
						"❌ CI завершился с ошибкой на финальной проверке (итерация %d). Возвращаю изменения кодеру.", iteration))
					feedback = fmt.Sprintf("[ci-gate] CI упал после одобрения ревьюера:\n%s\n", compactFailureLog(ctx, o.cfg.LLMGatewayURL, gateFeedback))
					continue
				default:
					// Still pending when the gate budget ran out — fail-safe: better a
					// recoverable ai-failed than a PR with unconfirmed CI state.
					ciRuns.WithLabelValues(repo, "gate-timeout").Inc()
					slog.Warn("CI unresolved at the final gate; failing task (fail-safe)",
						"iteration", iteration, "gateTimeout", ciGateTimeout)
					return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index, fmt.Sprintf(
						"CI не подтверждён: не завершился за %s (основной таймаут) и %s (финальная проверка)",
						o.cfg.CITimeout, ciGateTimeout))
				}
			}

			// Auto-rebase onto the fresh base before auto-merge / upstream
			// delivery: the base may have moved while the agents worked, and
			// merging a stale branch would fail (or silently regress). In pr
			// mode the base is the synced upstream tip (refs/remotes/upstream/<base>
			// mirrored ff-only onto Gitea main), so conflicts with fresh upstream
			// edits surface here — not only at the merge --squash in
			// deliverToUpstream, and a lagging origin/main can never roll back
			// upstream commits. On conflict the task goes back to the coder
			// with the markers left in the working tree; a fast-gate failure
			// after the rebase also returns to the coder. Only when the loop
			// budget is exhausted does it fall through to finalize with
			// autoMerge=false (ready-for-human). A sync error never kills the
			// task: finalize's merge fallback hands the PR to a human if the
			// merge cannot proceed.
			// Re-resolve the delivery mode from the live labels once more: a
			// delivery label added while coder/reviewer ran must reset
			// autoMerge, sync the upstream base and rebase onto it before
			// finalize receives the fresh t.export.
			t.export = o.refreshTaskExport(client, owner, repo, index, t.export)
			// pr mode never auto-merges the local PR (finalize forces this off
			// too): reset it here so that ai-auto + ai-upstream-pr together still
			// sync and rebase onto the upstream tip, and no CI poll runs for an
			// export-only task.
			if t.export.mode == exportPR {
				autoMerge = false
			}
			if autoMerge || (t.export.mode == exportPR && strings.TrimSpace(t.export.settings.URL) != "") {
				syncBaseRef := "origin/main"
				if t.export.mode == exportPR {
					if syncUpstreamBaseBranch(ctx, o.cfg, owner, repo, ws, t.export.settings) {
						syncBaseRef = "refs/remotes/upstream/" + t.export.settings.baseBranch()
					}
				}
				rebased, conflictFiles, serr := syncBranchWithMain(ctx, o.cfg.GiteaToken, ws, branch, syncBaseRef)
				if serr != nil {
					slog.Warn("sync with base branch failed; proceeding to finalize", "branch", branch, "base", syncBaseRef, "error", serr)
				}
				switch {
				case len(conflictFiles) > 0:
					if iteration >= o.cfg.MaxReviewLoops {
						slog.Warn("conflict with base branch unresolved at the last iteration; handing PR to human review",
							"iteration", iteration, "base", syncBaseRef, "files", conflictFiles)
						commentIssue(client, owner, repo, index, fmt.Sprintf(
							"⚠️ Ветка main обновилась, конфликт в файлах (%s) не разрешён — итерации исчерпаны. Передаю PR на ручное ревью.",
							strings.Join(conflictFiles, ", ")))
						autoMerge = false
					} else {
						// Merge the fresh base into the branch WITHOUT committing so the
						// standard conflict markers land in the working tree for the
						// coder. A conflict error here is expected: never abort — the
						// markers must survive into the next iteration.
						if _, merr := runGit(ctx, o.cfg.GiteaToken, ws, "merge", "--no-commit", "--no-ff", syncBaseRef); merr != nil {
							slog.Warn("git merge left conflicts in the working tree (expected)", "base", syncBaseRef, "error", merr)
						}
						commentIssue(client, owner, repo, index, fmt.Sprintf(
							"⚠️ Ветка main обновилась, возник конфликт в файлах (%s). Возвращаю кодеру для разрешения конфликта (итерация %d).",
							strings.Join(conflictFiles, ", "), iteration+1))
						feedback = fmt.Sprintf("[rebase-conflict] Branch main was updated while this task was running, causing merge conflicts in:\n- %s\nResolve all conflict markers (<<<<<<< / ======= / >>>>>>>) in the working tree while preserving both the main branch changes and this issue's implementation, then run go test and go vet.\n", strings.Join(conflictFiles, "\n- "))
						// The merge into the fresh base invalidates the delta
						// baseline: the next iteration must review the full branch
						// diff, not a diff against the pre-merge commit.
						prevReviewedSHA = ""
						continue
					}
				case rebased:
					gateFeedback, passed := runFastGate(ctx, ws)
					if !passed {
						slog.Warn("fast gate failed after rebase onto the fresh base", "iteration", iteration)
						if iteration >= o.cfg.MaxReviewLoops {
							autoMerge = false
						} else {
							commentIssue(client, owner, repo, index, fmt.Sprintf(
								"⚡ Локальная проверка (gofmt / go vet) после ребейза на свежий main не пройдена — возвращаю кодеру (итерация %d).", iteration))
							feedback = "[fast-gate-after-rebase]\n" + compactFailureLog(ctx, o.cfg.LLMGatewayURL, gateFeedback) + "\n"
							// Rebase rewrote history: the delta baseline is gone.
							prevReviewedSHA = ""
							continue
						}
					}
					// Push the rebased branch so the local PR and the upstream
					// delivery squash both sit on the fresh base. pr mode always
					// pushes; auto-merge mode keeps its old guard — an exhausted
					// iteration that failed the gate falls through without the
					// push (pre-rebase branch handed to human review).
					if autoMerge || t.export.mode == exportPR {
						if _, err := runGit(ctx, o.cfg.GiteaToken, ws, "push", "--force-with-lease", "-u", "origin", branch); err != nil {
							return outcomeNone, fmt.Errorf("git push after rebase: %w", err)
						}
						headSHA, err = runGit(ctx, o.cfg.GiteaToken, ws, "rev-parse", "HEAD")
						if err != nil {
							return outcomeNone, fmt.Errorf("git rev-parse HEAD (after rebase): %w", err)
						}
					}
					// CI polling is an auto-merge concern only: pr mode never
					// auto-merges the local PR, the upstream MR is the review
					// vehicle.
					if autoMerge {
						commentIssue(client, owner, repo, index, "🔄 Ветка автоматически обновлена поверх свежего main (rebase). Проверяю CI перед авто-мержем.")
						if outcome != "none" {
							rebaseFb, rebaseOut, rcErr := pollCI(ctx, client, owner, repo, headSHA, o.cfg.CITimeout)
							if rcErr != nil {
								slog.Warn("CI polling after rebase failed", "error", rcErr)
							}
							if rebaseOut == "timeout" {
								// The main poll ran out of budget while jobs were still
								// running: give CI a final short window via the gate,
								// mirroring the pre-finalize gate semantics.
								gateOut, gateFb := checkCIGate(ctx, client, owner, repo, headSHA, ciGateTimeout)
								if ctx.Err() != nil {
									// Human paused during the gate wait (ai-paused cancels
									// the task context): unwind as a pause instead of
									// finalizing or failing.
									slog.Info("CI gate after rebase interrupted by task cancellation", "iteration", iteration)
									return outcomeNone, ctx.Err()
								}
								switch {
								case gateOut == "failure":
									rebaseFb, rebaseOut = gateFb, "failure"
								case gateOut != "success" && gateOut != "none":
									// Still unresolved at the final gate: fail-safe — hand
									// the PR to a human instead of merging unconfirmed CI.
									slog.Warn("CI unresolved after rebase at the final gate; handing PR to human review",
										"iteration", iteration, "gateTimeout", ciGateTimeout)
									commentIssue(client, owner, repo, index, fmt.Sprintf(
										"⏳ CI после ребейза не подтверждён за %s (основной таймаут) и %s (финальная проверка). Передаю PR на ручное ревью.",
										o.cfg.CITimeout, ciGateTimeout))
									autoMerge = false
								}
							}
							if rebaseOut == "failure" {
								slog.Warn("CI failed after rebase onto origin/main", "iteration", iteration)
								if iteration >= o.cfg.MaxReviewLoops {
									autoMerge = false
								} else {
									commentIssue(client, owner, repo, index, fmt.Sprintf(
										"⚠️ CI не прошёл после ребейза на свежий main. Возвращаю кодеру (итерация %d).", iteration))
									feedback = compactFailureLog(ctx, o.cfg.LLMGatewayURL, rebaseFb)
									// Rebase rewrote history: the delta baseline is gone.
									prevReviewedSHA = ""
									continue
								}
							}
						}
					}
				}
			}

			o.setRunningStage(t.key, "finalizing", "")
			merged, ferr := o.finalize(ctx, client, owner, repo, index, branch, title, body, designPlan, coderReport, reviewerOutput, autoMerge, isRevision, prIndex, t.export)
			if ferr != nil {
				return outcomeNone, ferr
			}
			outcomeRecorded = true
			tasksTotal.WithLabelValues(repo, "success").Inc()
			if merged {
				return outcomeAutoMerged, nil
			}
			return outcomeCompleted, nil
		case iteration >= o.cfg.MaxReviewLoops:
			slog.Warn("review loops exhausted", "iteration", iteration, "verdict", v.String())
			return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index, "исчерпано количество итераций ревью")
		default:
			slog.Warn("reviewer requested changes", "iteration", iteration, "verdict", v.String())
			reviewLoops.WithLabelValues(repo).Inc()
			commentIssue(client, owner, repo, index, fmt.Sprintf("🔁 Запускаю кодера с замечаниями ревьюера (итерация %d).", iteration+1))
			feedback = fmt.Sprintf("[reviewer] %s\n", revOut)
		}
	}

	// Should be unreachable; the loop handles exhaustion above.
	return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index, "исчерпано количество итераций ревью")
}

// branchDiffStat collects a best-effort `git diff --stat` snapshot of ws against
// origin/main (main...HEAD fallback) that feeds the commit-subject fast role in
// finalize. It returns "" when the workspace is missing, neither ref resolves or
// the git calls fail, so the subject falls back to its generic form.
func branchDiffStat(ctx context.Context, token, ws string) string {
	if _, statErr := os.Stat(ws); statErr != nil {
		return ""
	}
	stat, err := runGit(ctx, token, ws, "diff", "--stat", "origin/main...HEAD")
	if err != nil {
		stat, err = runGit(ctx, token, ws, "diff", "--stat", "main...HEAD")
		if err != nil {
			return ""
		}
	}
	return capRunes(stat, maxFeedbackRunes, feedbackTruncatedNote)
}

// finalize creates or updates the pull request and either tags it and the issue
// with ready-for-human for human review (autoMerge == false) or merges it straight
// into main after CI and reviewer approval (autoMerge == true). A failed
// auto-merge (e.g. a conflict that appeared on main while the agents worked)
// falls back to the human-review path instead of failing the task. Revision tasks
// (prIndex > 0) update the existing PR's description instead of creating a
// duplicate; when prIndex is unknown an open PR for the branch is looked up first
// so a stray creation can never hit a 409 conflict. Upstream delivery (issue
// #16) runs after the local finalize: pr mode never auto-merges the local PR (the
// upstream MR is the review vehicle) and push_main delivers after the local flow.
// It reports whether the PR was merged into main, for the idle-notification
// session summary.
func (o *orchestrator) finalize(ctx context.Context, client *codegitea.Client, owner, repo string, index int64, branch, title, body string, designPlan, coderReport, reviewerOutput string, autoMerge bool, isRevision bool, prIndex int64, export exportTarget) (autoMerged bool, err error) {
	// Best-effort human summary from the cloud fast role (Russian bullets, the
	// reviewer's remaining nits included when present); empty when disabled so
	// the PR body keeps its pre-summary layout.
	summary := summarizeChangeForHumans(ctx, o.cfg.LLMGatewayURL, title, body, coderReport, reviewerOutput)
	prBody := buildPRBody(index, title, body, designPlan, coderReport, reviewerOutput, summary)

	// PR and squash-merge title: a Conventional Commit subject derived from the
	// branch diff when the fast role produces one, else the exact legacy title.
	// Disabled gateway means zero HTTP and zero git calls — legacy title.
	prTitle := fmt.Sprintf("feat: %s (#%d)", title, index)
	if !fastGatewayDisabled(o.cfg.LLMGatewayURL) {
		if diffStat := branchDiffStat(ctx, o.cfg.GiteaToken, workspaceDir(o.cfg.WorkspacesDir, repo, index)); diffStat != "" {
			subject := generateCommitMessage(ctx, o.cfg.LLMGatewayURL, index, diffStat)
			if subject != "" && subject != fmt.Sprintf("feat: implement #%d", index) {
				prTitle = subject
				if !strings.HasSuffix(subject, fmt.Sprintf("(#%d)", index)) {
					prTitle = subject + fmt.Sprintf(" (#%d)", index)
				}
			}
		}
	}

	// Upstream PR delivery: the local Gitea PR stays for human review and is
	// never auto-merged; the upstream MR is the merge vehicle instead. The
	// delivery receives the RAW issue body: the export branch/number derive
	// from it (directive lines included) and deliverToUpstream cleans the body
	// itself right before the API call.
	if export.mode == exportPR {
		autoMerge = false
	}

	if prIndex == 0 {
		if found, ferr := findOpenPullRequest(client, owner, repo, branch); ferr == nil && found > 0 {
			slog.Info("open PR for branch already exists; reusing it instead of creating a duplicate", "branch", branch, "pr", found)
			prIndex = found
		}
	}

	var link string
	if prIndex > 0 {
		// The branch is already pushed and the PR exists: refresh its description
		// with the new coder/reviewer reports; Gitea picks the push up automatically.
		pr, _, err := client.EditPullRequest(owner, repo, prIndex, codegitea.EditPullRequestOption{Body: &prBody})
		if err != nil {
			return false, fmt.Errorf("update pull request: %w", err)
		}
		link = prHTMLURL(o.cfg.GiteaURL, owner, repo, prIndex, pr.HTMLURL)
	} else {
		pr, _, err := client.CreatePullRequest(owner, repo, codegitea.CreatePullRequestOption{
			Head:  branch,
			Base:  "main",
			Title: prTitle,
			Body:  prBody,
		})
		if err != nil {
			return false, fmt.Errorf("create pull request: %w", err)
		}
		prIndex = pr.Index
		link = prHTMLURL(o.cfg.GiteaURL, owner, repo, prIndex, pr.HTMLURL)
	}

	if autoMerge {
		deleteBranch := true
		// Squash keeps main history to one clean commit. "Closes #N" in the merge
		// message (the PR body carries it too) makes Gitea close the issue on
		// merge, which fires the issues "closed" webhook that unblocks dependents;
		// DeleteBranchAfterMerge removes the branch, and cleanupClosedPR already
		// tolerates the 404 when the pull_request: closed webhook races it.
		merged, mresp, merr := client.MergePullRequest(owner, repo, prIndex, codegitea.MergePullRequestOption{
			Style:                  codegitea.MergeStyleSquash,
			Title:                  prTitle,
			Message:                fmt.Sprintf("Closes #%d", index),
			DeleteBranchAfterMerge: &deleteBranch,
		})
		if merr == nil && merged {
			removeInProgressLabel(ctx, client, owner, repo, index)
			mergeMsg := fmt.Sprintf("🔀 Автоматический Pull Request создан и слит в main: %s", link)
			if isRevision {
				mergeMsg = fmt.Sprintf("🔁 Доработка завершена, Pull Request слит в main: %s", link)
			}
			commentIssue(client, owner, repo, index, mergeMsg)
			o.deliverUpstreamAndNotify(ctx, client, export, owner, repo, index, branch, title, body, prTitle)
			removeWorkspace(o.cfg, repo, index)
			slog.Info("pipeline complete (auto-merged)", "owner", owner, "repo", repo, "issue", index, "pr", prIndex)
			return true, nil
		}
		if merr == nil {
			// The SDK surfaces non-2xx merge responses as merged=false with a nil
			// error (getStatusCode does not map statuses), so build the message.
			if mresp != nil {
				merr = fmt.Errorf("merge rejected with status %d", mresp.StatusCode)
			} else {
				merr = errors.New("merge returned no confirmation")
			}
		}
		// Auto-merge failed: do not fail the task — hand PR and issue to the
		// standard human-review path below.
		slog.Warn("auto-merge failed; falling back to human review", "owner", owner, "repo", repo, "issue", index, "pr", prIndex, "error", merr)
		commentIssue(client, owner, repo, index, fmt.Sprintf("⚠️ Авто-мерж Pull Request не удался (%v). Передаю PR на ручное ревью: %s", merr, link))
	}

	readyID, _ := ensureLabel(ctx, client, owner, repo, labelReadyHuman, colorReadyHuman, descReadyHuman)
	if readyID > 0 {
		if _, _, err := client.AddIssueLabels(owner, repo, prIndex, codegitea.IssueLabelsOption{Labels: []int64{readyID}}); err != nil {
			slog.Warn("failed to set ready-for-human on PR (Gitea may not support issue-style label API on PRs)", "error", err)
		}
	}
	removeInProgressLabel(ctx, client, owner, repo, index)
	if readyID > 0 {
		if err := addIssueLabel(ctx, client, owner, repo, index, readyID); err != nil {
			slog.Warn("set ready-for-human on issue", "error", err)
		}
	}

	if o.cfg.HumanReviewer != "" && !strings.EqualFold(o.cfg.HumanReviewer, o.botUser) {
		if _, err := client.CreateReviewRequests(owner, repo, prIndex, codegitea.PullReviewRequestOptions{Reviewers: []string{o.cfg.HumanReviewer}}); err != nil {
			slog.Warn("create review request", "error", err)
		}
	} else if o.cfg.HumanReviewer != "" {
		slog.Info("review request skipped: reviewer is the PR author (same Gitea account)", "reviewer", o.cfg.HumanReviewer)
	}

	if !autoMerge {
		linkMsg := fmt.Sprintf("🔀 Автоматический Pull Request создан: %s", link)
		if isRevision {
			linkMsg = fmt.Sprintf("🔄 Pull Request обновлён по замечаниям ревью: %s", link)
		}
		if _, _, err := client.CreateIssueComment(owner, repo, index, codegitea.CreateIssueCommentOption{
			Body: linkMsg,
		}); err != nil {
			slog.Warn("link PR comment failed", "error", err)
		}
	}

	// Deliver to the configured upstream (issue #16) before dropping the
	// workspace: delivery runs git commands inside it.
	o.deliverUpstreamAndNotify(ctx, client, export, owner, repo, index, branch, title, body, prTitle)

	// The task is done: drop the workspace. Best-effort — a missing directory is
	// not an error.
	removeWorkspace(o.cfg, repo, index)

	slog.Info("pipeline complete", "owner", owner, "repo", repo, "issue", index, "pr", prIndex)
	return false, nil
}

// deliverUpstreamAndNotify performs the upstream delivery for a finalized task
// (issue #16): push_main pushes the single squash commit onto the upstream base
// branch, pr opens/reuses the upstream MR and comments its link on the Gitea
// issue plus a Telegram notification. issueBody is the RAW source issue text
// (branch/number derivation and body cleaning happen inside deliverToUpstream).
// An optional subject overrides the default "feat: <title> (#N)" squash/PR title
// with the Conventional Commit subject resolved in finalize. A delivery failure
// is comment + warn only — the local task is complete and must never fail
// because of it. Returns (pushed, failed): pushed reports that the work landed
// upstream (the 🚚 comment/notification was sent); failed reports a delivery
// error (the ⚠️ comment was already posted on the issue). (false, false) means
// nothing was delivered and nothing failed — the upstream base already carries
// the work (issue #61: the deferred delivery path comments this case itself) or
// delivery is not configured for the repo.
func (o *orchestrator) deliverUpstreamAndNotify(ctx context.Context, client *codegitea.Client, export exportTarget, owner, repo string, index int64, branch, title, issueBody string, subject ...string) (pushed bool, failed bool) {
	if !export.delivers() {
		return false, false
	}
	link, delivered, err := o.deliverToUpstream(ctx, export, owner, repo, index, branch, title, issueBody, subject...)
	if err != nil {
		slog.Warn("upstream delivery failed", "owner", owner, "repo", repo, "issue", index, "error", err)
		commentIssue(client, owner, repo, index, fmt.Sprintf("⚠️ Не удалось доставить задачу в апстрим: %v", err))
		return false, true
	}
	if !delivered {
		// Upstream already carries the work: deliverToUpstream warned already.
		return false, false
	}
	pushed = true
	if export.mode == exportPR {
		commentIssue(client, owner, repo, index, fmt.Sprintf("🚚 Задача доставлена в апстрим, Pull Request: %s", link))
		// Async on reindexWg (joined at shutdown), never gated by
		// nodeNotifyEnabled — this is a delivery report, not a node-status
		// ping — and panic-recovered so a notification can never take the
		// daemon down or delay the pipeline.
		if o.telegramClient != nil {
			o.reindexWg.Go(func() {
				defer func() {
					if rec := recover(); rec != nil {
						slog.Error("recovered panic in telegram delivery push", "error", fmt.Errorf("panic: %v", rec))
					}
				}()
				if err := sendTelegramMessage(o.telegramClient, o.cfg,
					fmt.Sprintf("ai-factory: задача #%d доставлена в апстрим (Pull Request): %s", index, link)); err != nil {
					slog.Warn("telegram delivery notification failed", "error", err)
				}
			})
		}
		return true, false
	}
	commentIssue(client, owner, repo, index,
		fmt.Sprintf("🚚 Задача доставлена в апстрим (push в %s).", export.settings.baseBranch()))
	return true, false
}

// getLastIndexedSHA returns the origin/main SHA recorded for owner/repo at the
// last successful index, or "" when the repo has never been indexed.
func (o *orchestrator) getLastIndexedSHA(owner, repo string) string {
	o.indexedMu.Lock()
	defer o.indexedMu.Unlock()
	return o.lastIndexedSHA[owner+"/"+repo]
}

// setLastIndexedSHA records sha as the origin/main SHA of the last successful
// index for owner/repo. Empty shas are ignored; the map is lazily initialized.
func (o *orchestrator) setLastIndexedSHA(owner, repo, sha string) {
	if sha == "" {
		return
	}
	o.indexedMu.Lock()
	defer o.indexedMu.Unlock()
	if o.lastIndexedSHA == nil {
		o.lastIndexedSHA = make(map[string]string)
	}
	o.lastIndexedSHA[owner+"/"+repo] = sha
}

// indexWorkspaceIfNeeded runs the indexer for ws unless origin/main is unchanged
// since the last successful index (processIssue step 3). Skipping avoids duplicate
// indexer runs — and their ollama/bge-m3 load on the node — when main has not
// moved, e.g. consecutive tasks or right after a push-triggered background
// re-index. The skip is keyed on the origin/main SHA recorded by the last
// successful run, which reindexMain also updates after merge-triggered re-indexes.
func (o *orchestrator) indexWorkspaceIfNeeded(ctx context.Context, owner, repo, ws string) {
	mainSHA, shaErr := runGit(ctx, o.cfg.GiteaToken, ws, "rev-parse", "origin/main")
	if shaErr == nil && mainSHA != "" && o.getLastIndexedSHA(owner, repo) == mainSHA {
		slog.Info("skipping indexing: origin/main unchanged since last index", "owner", owner, "repo", repo, "sha", mainSHA)
		return
	}
	finishStage := beginStage("indexer")
	err := runIndexer(ctx, o.cfg.IndexerBin, repo, ws)
	finishStage()
	if err != nil {
		slog.Warn("indexing failed, continuing", "error", err)
		return
	}
	// Only a successful run refreshes the cache: a failed index must not make the
	// next task believe the repo is already indexed.
	if mainSHA != "" {
		o.setLastIndexedSHA(owner, repo, mainSHA)
	}
}

// ---- fast gate ----

// fastGateVetTimeout bounds a single `go vet ./...` run inside the fast gate.
const fastGateVetTimeout = 30 * time.Second

// runFastGate is a read-only pre-push check: it finds every Go module in ws
// (directories containing go.mod, skipping .git and vendor — so both single- and
// multi-module repositories are covered) and runs `gofmt -l` plus `go vet ./...`
// in each. It never modifies files; fixing them is the coder's job. It returns a
// combined report and false when any module fails formatting or vetting, and
// ("", true) when everything is clean or no go.mod exists at all.
//
// A gate tool that is not on PATH is an environment problem, not a code problem:
// such a check is skipped with a warning instead of failing the gate. Failing it
// would send the coder an error it cannot fix, burn review-loop iterations on a
// retry that can never succeed, and end the task as ai-failed before the coder
// escalation ladder is reached.
func runFastGate(ctx context.Context, ws string) (string, bool) {
	var modules []string
	if err := filepath.WalkDir(ws, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entries are skipped, not fatal for the gate
		}
		if !d.IsDir() {
			return nil
		}
		switch d.Name() {
		case ".git", "vendor":
			return filepath.SkipDir
		}
		if _, statErr := os.Stat(filepath.Join(path, "go.mod")); statErr == nil {
			modules = append(modules, path)
		}
		return nil
	}); err != nil {
		return fmt.Sprintf("fast gate: обход воркспейса не удался: %v", err), false
	}
	if len(modules) == 0 {
		return "", true
	}

	var problems []string
	for _, mod := range modules {
		rel, relErr := filepath.Rel(ws, mod)
		if relErr != nil {
			rel = mod
		}
		if rel == "." {
			rel = "корень репозитория"
		}
		// gofmt -l is read-only: it only lists files whose formatting differs.
		gofmtOut, gofmtErr := runGateCmd(ctx, mod, "gofmt", "-l", ".")
		switch {
		case gateToolMissing(gofmtErr):
			slog.Warn("fast gate: gofmt not found, skipping formatting check", "module", rel)
		case gofmtErr != nil:
			problems = append(problems, fmt.Sprintf("модуль %s: gofmt не запустился: %v", rel, gofmtErr))
		case strings.TrimSpace(gofmtOut) != "":
			problems = append(problems, fmt.Sprintf(
				"модуль %s: неотформатированные файлы:\n%s\nПодсказка: запусти `gofmt -w` в %s и закоммить исправления.",
				rel, indentLines(gofmtOut), rel))
		}
		vetCtx, cancel := context.WithTimeout(ctx, fastGateVetTimeout)
		vetOut, vetErr := runGateCmd(vetCtx, mod, "go", "vet", "./...")
		cancel()
		switch {
		case gateToolMissing(vetErr):
			slog.Warn("fast gate: go not found, skipping vet", "module", rel)
		case vetErr != nil:
			msg := strings.TrimSpace(vetOut)
			if msg == "" {
				msg = vetErr.Error()
			}
			problems = append(problems, fmt.Sprintf("модуль %s: go vet не прошёл:\n%s", rel, msg))
		}
	}
	if len(problems) == 0 {
		return "", true
	}
	return strings.Join(problems, "\n\n"), false
}

// runGateCmd runs a read-only gate command in dir and returns its combined
// stdout+stderr output alongside the command's exit error.
func runGateCmd(ctx context.Context, dir, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	err := cmd.Run()
	return strings.TrimSpace(out.String()), err
}

// gateToolMissing reports whether err means the gate tool itself could not be
// started because its binary is absent from PATH, as opposed to the tool running
// and rejecting the code. exec.CommandContext stores that failure on the command
// and Run returns it wrapped in *exec.Error, so errors.Is reaches ErrNotFound.
func gateToolMissing(err error) bool {
	return errors.Is(err, exec.ErrNotFound)
}

// indentLines prefixes every line of s with two spaces for report formatting.
func indentLines(s string) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	for i, l := range lines {
		lines[i] = "  " + l
	}
	return strings.Join(lines, "\n")
}

// ---- CI ----

// pollCI waits for the combined status of a commit to resolve within timeout.
// It returns "success", "failure" (with a status summary), "none" when no CI is
// configured for the repo, or "timeout" when statuses are still pending after
// the budget. A "timeout" outcome does not fail the task: the pipeline continues
// to the reviewer, but finalize re-checks the commit via checkCIGate before
// creating the PR.
func pollCI(ctx context.Context, client *codegitea.Client, owner, repo, sha string, timeout time.Duration) (feedback string, outcome string, err error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	graceDone := time.After(ciGracePeriod)
	for {
		status, _, err := client.GetCombinedStatus(owner, repo, sha)
		if err != nil {
			return "", "", err
		}
		if status.TotalCount > 0 {
			switch status.State {
			case codegitea.StatusSuccess:
				return "", "success", nil
			case codegitea.StatusFailure, codegitea.StatusError:
				return collectStatuses(status), "failure", nil
			}
			// pending: keep polling until resolved or overall timeout.
			select {
			case <-ctx.Done():
				return "", "timeout", nil
			case <-time.After(ciPollInterval):
			}
			continue
		}

		// TotalCount == 0: statuses not yet reported. Distinguish "not started"
		// (runner still pending) from "not configured" — wait up to the grace
		// period for the first status, then treat as no CI.
		select {
		case <-graceDone:
			return "", "none", nil
		case <-ctx.Done():
			return "", "timeout", nil
		case <-time.After(ciPollInterval):
		}
	}
}

// checkCIGate re-checks CI right before finalize. The main poll can time out
// while jobs are still running, so this gate gives CI a final short window to
// resolve. It reuses pollCI — same grace semantics (no statuses within the
// grace period means "no CI signal" -> "none") — and tolerates transient API
// errors by retrying until the budget expires, so a flaky Gitea can neither
// silently pass an unconfirmed commit nor fail the task on a single blip.
func checkCIGate(ctx context.Context, client *codegitea.Client, owner, repo, sha string, budget time.Duration) (outcome, feedback string) {
	ctx, cancel := context.WithTimeout(ctx, budget)
	defer cancel()

	for {
		fb, out, err := pollCI(ctx, client, owner, repo, sha, budget)
		if err == nil {
			return out, fb
		}
		slog.Warn("CI gate: status request failed, retrying until budget expires", "error", err)
		select {
		case <-ctx.Done():
			return "timeout", ""
		case <-time.After(ciPollInterval):
		}
	}
}

func collectStatuses(status *codegitea.CombinedStatus) string {
	var b strings.Builder
	for _, s := range status.Statuses {
		name := s.Context
		state := string(s.State)
		if name == "" {
			name = s.Description
		}
		fmt.Fprintf(&b, "- [%s] %s: %s\n", state, name, s.Description)
	}
	return strings.TrimRight(b.String(), "\n")
}

// ---- failure handling ----

// shouldAutoDecompose reports whether a failed coder stage should trigger auto-
// decomposition: only on a timeout (errAgentTimeout, which also covers the
// both-attempts-failed join), and never for an issue that already carries
// ai-decomposed — a subtask whose own coder times out goes to ai-failed instead
// of being decomposed again.
func shouldAutoDecompose(err error, t task) bool {
	return errors.Is(err, errAgentTimeout) && !t.isDecomposed
}

// maxDecomposeAttempts bounds how many times the architect is asked for a
// parseable decomposition: one normal attempt plus one corrective retry. Agent
// execution errors (timeouts, launch failures) are not retried because the
// fallback logic has already run and the stage budget may be exhausted.
const maxDecomposeAttempts = 2

// decomposeTimedOutIssue runs the architect on a timed-out issue and creates the
// resulting subtasks in Gitea; it returns the created issue numbers. The agent
// stage reuses the workspace of the failed task. A parse failure gets one
// corrective retry with the same full brief plus an explicit JSON-only
// instruction; any remaining error (architect timeout, invalid JSON, Gitea
// failure) is returned so the caller can fall back to markFailed with an
// explanatory reason.
func (o *orchestrator) decomposeTimedOutIssue(ctx context.Context, client *codegitea.Client, ws string, t task, title, body, scoutContext, designPlan, coderPartial, conventions string) ([]int64, error) {
	baseBrief := buildDecomposeBrief(t.index, title, body, t.repo, scoutContext, designPlan, coderPartial, conventions)
	brief := baseBrief
	var lastParseErr error
	for attempt := 1; attempt <= maxDecomposeAttempts; attempt++ {
		if attempt > 1 {
			brief = buildDecomposeRetryBrief(baseBrief, lastParseErr)
		}
		finishStage := beginStage("decompose")
		out, err := runWithHeartbeat(ctx, client, t.owner, t.repo, t.index, 1, "архитектор (декомпозиция)", func() (string, error) {
			return o.runAgent(ctx, ws, o.cfg.ArchitectAgent, o.cfg.ArchitectFallbackAgent, brief)
		})
		finishStage()
		if err != nil {
			return nil, fmt.Errorf("architect decomposition stage: %w", err)
		}
		subs, err := parseDecomposedSubtasks(out)
		if err == nil {
			return o.createDecomposedSubtasks(ctx, client, t.owner, t.repo, t.index, subs, t.triggerLabel)
		}
		lastParseErr = err
		if attempt < maxDecomposeAttempts {
			slog.Warn("decomposition output invalid, retrying",
				"issue", t.index, "attempt", attempt, "max_attempts", maxDecomposeAttempts,
				"error", err, "output_chars", len(out))
		}
	}
	return nil, fmt.Errorf("decomposition failed after %d attempts: %w", maxDecomposeAttempts, lastParseErr)
}

// removeInProgressLabel best-effort removes ai-in-progress from the issue once
// the pipeline has reached a terminal outcome.
func removeInProgressLabel(ctx context.Context, client *codegitea.Client, owner, repo string, index int64) {
	inProgressID, err := ensureLabel(ctx, client, owner, repo, labelAIInProgress, colorAIInProgress, descAIInProgress)
	if err != nil {
		slog.Warn("ensure ai-in-progress label", "error", err)
		return
	}
	if inProgressID <= 0 {
		return
	}
	if err := removeIssueLabel(ctx, client, owner, repo, index, inProgressID); err != nil {
		slog.Warn("remove ai-in-progress label from issue", "error", err)
	}
}

// noChangesRequired reports whether the coder explicitly declared that the task
// was already implemented and no edits were needed.
func noChangesRequired(report string) bool {
	return strings.Contains(strings.ToUpper(report), "NO_CHANGES_REQUIRED")
}

// noChangesNeedsReview decides how to handle a coder run that left no diff: a
// successful run with a report is treated as a "no changes" outcome for human
// review; an execution error or empty output is a failure.
func noChangesNeedsReview(runErr error, report string) bool {
	return runErr == nil && strings.TrimSpace(report) != ""
}

// formatCoderReportComment wraps the coder's report for an issue comment and
// truncates oversized reports so the comment stays manageable.
func formatCoderReportComment(report string) string {
	report = strings.TrimSpace(report)
	if runes := []rune(report); len(runes) > maxReportCommentChars {
		report = string(runes[:maxReportCommentChars]) + "\n\n… (отчёт обрезан)"
	}
	return "📝 Отчёт кодера:\n\n" + report
}

// markNoChanges records a terminal "coder produced no diff" outcome: it posts
// the coder's report, switches the issue from ai-in-progress to ai-no-changes
// and asks for human review. The workspace is dropped like on failure.
func markNoChanges(ctx context.Context, client *codegitea.Client, cfg config, owner, repo string, index int64, report string, declared bool) error {
	removeWorkspace(cfg, repo, index)
	removeInProgressLabel(ctx, client, owner, repo, index)

	labelID, err := ensureLabel(ctx, client, owner, repo, labelAINoChanges, colorAINoChanges, descAINoChanges)
	if err != nil {
		return fmt.Errorf("ensure ai-no-changes label: %w", err)
	}
	if err := addIssueLabel(ctx, client, owner, repo, index, labelID); err != nil {
		return fmt.Errorf("add ai-no-changes label: %w", err)
	}

	status := "ℹ️ Кодер завершился без изменений в репозитории — возможно, задача уже решена. Нужна проверка человеком."
	if declared {
		status = "✅ Кодер сообщил, что задача уже решена и изменения не требуются. Нужна проверка человеком."
	}
	body := status
	if report = strings.TrimSpace(report); report != "" {
		body += "\n\n" + formatCoderReportComment(report)
	}
	commentIssue(client, owner, repo, index, body)
	return nil
}

func markFailed(ctx context.Context, client *codegitea.Client, cfg config, owner, repo string, index int64, reason string) error {
	slog.Warn("marking issue as failed", "reason", reason)
	if err := failIssue(ctx, client, cfg, owner, repo, index, errors.New(reason)); err != nil {
		return err
	}
	return nil
}

func failIssue(ctx context.Context, client *codegitea.Client, cfg config, owner, repo string, index int64, cause error) error {
	// The task is over: drop the workspace regardless of whether the labeling
	// below succeeds. Best-effort cleanup so a failure never leaves the dir behind.
	removeWorkspace(cfg, repo, index)
	removeInProgressLabel(ctx, client, owner, repo, index)

	failedID, err := ensureLabel(ctx, client, owner, repo, labelAIFailed, colorAIFailed, descAIFailed)
	if err != nil {
		return fmt.Errorf("ensure ai-failed label: %w", err)
	}
	if err := addIssueLabel(ctx, client, owner, repo, index, failedID); err != nil {
		return fmt.Errorf("add ai-failed label: %w", err)
	}
	if _, _, err := client.CreateIssueComment(owner, repo, index, codegitea.CreateIssueCommentOption{
		Body: fmt.Sprintf("🚫 Оркестратор завершил работу с ошибкой: %v", cause),
	}); err != nil {
		return fmt.Errorf("fail comment: %w", err)
	}
	return nil
}

// pauseIssue records a human pause (ai-paused): it takes ai-in-progress and
// any trigger label off the issue, puts ai-paused on and comments. The
// workspace and task branch are deliberately preserved on disk so a later
// ai-ready resumes where the pipeline stopped. Removing the trigger labels
// keeps the paused issue in its canonical ai-paused-only state, so unrelated
// label updates cannot be mistaken for a resume. cfg is part of the
// failIssue/markFailed signature family; pauseIssue needs no config because it
// never removes the workspace.
func pauseIssue(ctx context.Context, client *codegitea.Client, cfg config, owner, repo string, index int64) {
	removeInProgressLabel(ctx, client, owner, repo, index)

	if issue, _, err := client.GetIssue(owner, repo, index); err != nil {
		slog.Warn("pause: fetch issue labels", "error", err)
	} else {
		for _, l := range issue.Labels {
			switch l.Name {
			case labelAIReady, labelAISimple, labelAIAuto, labelAISimpleAuto, labelAIRevise:
				if err := removeIssueLabel(ctx, client, owner, repo, index, l.ID); err != nil {
					slog.Warn("pause: remove trigger label", "label", l.Name, "error", err)
				}
			}
		}
	}

	pausedID, err := ensureLabel(ctx, client, owner, repo, labelAIPaused, colorAIPaused, descAIPaused)
	if err != nil {
		slog.Warn("ensure ai-paused label", "error", err)
	} else if err := addIssueLabel(ctx, client, owner, repo, index, pausedID); err != nil {
		slog.Warn("add ai-paused label", "error", err)
	}

	commentIssue(client, owner, repo, index, "⏸️ Задача поставлена на паузу. Воркспейс и ветка сохранены; для продолжения верните исходную триггер-метку (ai-ready / ai-simple / ai-auto / ai-simple-auto).")
}
