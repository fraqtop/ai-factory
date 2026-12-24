package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	codegitea "code.gitea.io/sdk/gitea"
)

// taskOutcome classifies how a pipeline task ended, for the idle-notification
// session summary. outcomeNone covers outcomes the summary does not count:
// blocked-by-dependency, human-paused (ai-paused) and dropped-at-shutdown tasks.
type taskOutcome int

const (
	outcomeNone       taskOutcome = iota
	outcomeCompleted              // PR created or updated for human review
	outcomeAutoMerged             // PR merged into main automatically (subset of completed)
	outcomeNoChanges              // finished with ai-no-changes
	outcomeFailed                 // finished with ai-failed
)

// sessionStats accumulates the current working session's task outcomes. It is
// reset when a new task starts after an idle period (see beginSession).
type sessionStats struct {
	completed    int
	autoMerged   int
	noChanges    int
	failed       int
	touchedRepos map[string]struct{} // "owner/repo" keys worked on this session
}

// sessionSnapshot is a copy of sessionStats taken under idleMu so the
// notification (including its best-effort Gitea checks) builds outside the lock.
type sessionSnapshot struct {
	completed  int
	autoMerged int
	noChanges  int
	failed     int
	repos      []string
}

func (s *sessionStats) snapshotLocked() sessionSnapshot {
	snap := sessionSnapshot{
		completed:  s.completed,
		autoMerged: s.autoMerged,
		noChanges:  s.noChanges,
		failed:     s.failed,
	}
	for repo := range s.touchedRepos {
		snap.repos = append(snap.repos, repo)
	}
	slices.Sort(snap.repos)
	return snap
}

// beginSession marks the start of a task. If the factory was idle (a task ran
// before and the idle clock was running, or a notification was already sent),
// the previous session is over: reset its counters. Then clear the idle markers
// so the monitor stays quiet while this task runs, and record the repo in the
// session's touched set for the notification's repository checks.
func (o *orchestrator) beginSession(t task) {
	o.idleMu.Lock()
	defer o.idleMu.Unlock()
	if !o.idleSince.IsZero() || o.idleNotified {
		o.sessionStats = sessionStats{}
	}
	o.idleSince = time.Time{}
	o.idleNotified = false
	if o.sessionStats.touchedRepos == nil {
		o.sessionStats.touchedRepos = make(map[string]struct{})
	}
	o.sessionStats.touchedRepos[t.owner+"/"+t.repo] = struct{}{}
}

// finishTask folds a finished task's outcome into the session stats and, when no
// worker is left and nothing is queued, starts the idle clock. The caller
// decrements activeWorkers BEFORE this runs, so the == 0 check sees this worker
// gone; with MaxConcurrentTasks > 1 two finishing workers can both reach the
// check — the worst case is idleSince being stamped twice at ~the same instant,
// which is harmless because idleNotified is only set by the monitor.
func (o *orchestrator) finishTask(outcome taskOutcome) {
	o.idleMu.Lock()
	defer o.idleMu.Unlock()
	switch outcome {
	case outcomeCompleted:
		o.sessionStats.completed++
	case outcomeAutoMerged:
		o.sessionStats.completed++
		o.sessionStats.autoMerged++
	case outcomeNoChanges:
		o.sessionStats.noChanges++
	case outcomeFailed:
		o.sessionStats.failed++
	}
	if o.activeWorkers.Load() == 0 && len(o.taskQueue) == 0 {
		o.idleSince = time.Now()
	}
}

// handleNodeNotifyStatus reports the current node-notification state as plain
// text "on" or "off".
func (o *orchestrator) handleNodeNotifyStatus(w http.ResponseWriter, _ *http.Request) {
	state := "off"
	if o.nodeNotifyEnabled.Load() {
		state = "on"
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = fmt.Fprint(w, state)
}

// handleNodeNotifyOn enables node-switch notifications and removes the off
// marker so the choice survives restarts. Accepts GET as well for browser use.
func (o *orchestrator) handleNodeNotifyOn(w http.ResponseWriter, _ *http.Request) {
	o.nodeNotifyEnabled.Store(true)
	if err := os.Remove(o.cfg.NodeNotifyFlagFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("remove node-notify flag file", "file", o.cfg.NodeNotifyFlagFile, "error", err)
	}
	_, _ = fmt.Fprint(w, "node notifications: on")
}

// handleNodeNotifyOff disables node-switch notifications and writes the off
// marker so the choice survives restarts. Accepts GET as well for browser use.
func (o *orchestrator) handleNodeNotifyOff(w http.ResponseWriter, _ *http.Request) {
	o.nodeNotifyEnabled.Store(false)
	if err := os.WriteFile(o.cfg.NodeNotifyFlagFile, []byte("off\n"), 0o644); err != nil {
		slog.Warn("write node-notify flag file", "file", o.cfg.NodeNotifyFlagFile, "error", err)
	}
	_, _ = fmt.Fprint(w, "node notifications: off")
}

// ---- idle notification (Telegram) ----

// telegramMessage is the Telegram Bot API sendMessage request body.
type telegramMessage struct {
	ChatID                string `json:"chat_id"`
	Text                  string `json:"text"`
	DisableWebPagePreview bool   `json:"disable_web_page_preview"`
}

// newTelegramClient builds the HTTP client for Telegram Bot API calls: a 15s
// timeout. Requests go straight to the configured base — the direct Bot API or a
// self-hosted relay; no local proxy is involved.
func newTelegramClient() *http.Client {
	return &http.Client{Timeout: 15 * time.Second}
}

// sendTelegramMessage posts text to the configured chat via cfg.TelegramAPIBase
// (falling back to telegramAPIBase when unset), trimming any trailing slash. When
// cfg.TelegramRelaySecret is set it is sent as X-Relay-Secret so the relay can
// authenticate the request. It never panics and its errors never carry the bot
// token or the relay secret (maskTelegramSecret): a failed request surfaces the
// URL, which embeds the token, so mask both.
func sendTelegramMessage(client *http.Client, cfg config, text string) error {
	if client == nil {
		return errors.New("telegram client is not configured")
	}
	base := cmp.Or(cfg.TelegramAPIBase, telegramAPIBase)
	apiURL := fmt.Sprintf("%s/bot%s/sendMessage", strings.TrimRight(base, "/"), cfg.TelegramBotToken)
	body, err := json.Marshal(telegramMessage{
		ChatID:                cfg.TelegramChatID,
		Text:                  text,
		DisableWebPagePreview: true,
	})
	if err != nil {
		return fmt.Errorf("telegram encode message: %w", err)
	}
	req, err := http.NewRequest(http.MethodPost, apiURL, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("telegram build request: %v", maskTelegramSecret(err.Error(), cfg))
	}
	req.Header.Set("Content-Type", "application/json")
	if cfg.TelegramRelaySecret != "" {
		req.Header.Set("X-Relay-Secret", cfg.TelegramRelaySecret)
	}
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("telegram sendMessage: %v", maskTelegramSecret(err.Error(), cfg))
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("telegram sendMessage: unexpected status %d", resp.StatusCode)
	}
	return nil
}

// maskTelegramSecret redacts the bot token and, when set, the relay secret from
// error text so neither can leak into logs.
func maskTelegramSecret(s string, cfg config) string {
	return maskSecret(maskSecret(s, cfg.TelegramBotToken), cfg.TelegramRelaySecret)
}

// nodeMac and nodeRTX are the two machine names used in node-switch
// notifications: Node 1 (Mac M2 Max) and Node 2 (RTX 3080).
const (
	nodeMac = "Mac"
	nodeRTX = "RTX"
)

// nodeForRole maps a pipeline agent role to the machine it runs on: Mac hosts
// architect/reviewer, RTX hosts scout, the coder ladder, the fallback and the
// node-specific fallbacks (reviewer-fallback/architect-fallback, rtx/tiel-coder).
// Unknown roles map to themselves.
func nodeForRole(role string) string {
	switch role {
	case defaultArchitectAgent, defaultReviewerAgent:
		return nodeMac
	case defaultScoutAgent, defaultCoderAgent, coderAgentMid, coderAgentHeavy, defaultFallbackAgent, defaultReviewerFallbackAgent, defaultArchitectFallbackAgent:
		return nodeRTX
	default:
		return role
	}
}

// pushTelegram sends text to the configured chat asynchronously on reindexWg
// (joined at shutdown), skipping entirely when Telegram is not configured or
// node notifications are toggled off. It never blocks the caller and a panic
// in the send is recovered, so a notification can never take the daemon down.
func (o *orchestrator) pushTelegram(text string) {
	if o.telegramClient == nil || !o.nodeNotifyEnabled.Load() {
		return
	}
	o.reindexWg.Go(func() {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("recovered panic in telegram push", "error", fmt.Errorf("panic: %v", rec))
			}
		}()
		if err := sendTelegramMessage(o.telegramClient, o.cfg, text); err != nil {
			slog.Warn("telegram node notification failed", "error", err)
		}
	})
}

// notifyNodeSwitch pushes a compact notification that the task moved to
// targetNode for stage, freeing freeNode. An empty freeNode means the agent
// stages are done and both nodes are free.
func (o *orchestrator) notifyNodeSwitch(owner, repo string, index int64, title, targetNode, stage, freeNode string) {
	var msg string
	if freeNode != "" {
		msg = fmt.Sprintf("🔀 [%s] %s/%s #%d (%s) → этап: %s. Нода %s свободна.", targetNode, owner, repo, index, title, stage, freeNode)
	} else {
		msg = fmt.Sprintf("⚪ %s/%s #%d (%s) — %s. Обе ноды свободны.", owner, repo, index, title, stage)
	}
	o.pushTelegram(msg)
}

// nodeTracker follows which node a task's pipeline currently runs on and pushes
// notifications only on actual node transitions: a stage restarting on the same
// node (fast-gate or CI feedback loops) stays silent. All mutations happen on
// the task's own goroutine, so no locking is needed.
type nodeTracker struct {
	o       *orchestrator
	owner   string
	repo    string
	index   int64
	title   string
	current string
}

// moveTo records that the pipeline moved to node for stage and notifies when
// that is a real transition (node differs from the current one).
func (n *nodeTracker) moveTo(node, stage, freeNode string) {
	if n.current == node {
		return
	}
	n.current = node
	n.o.notifyNodeSwitch(n.owner, n.repo, n.index, n.title, node, stage, freeNode)
}

// fallbackSwitch records that a stage moved from its primary node to the
// fallback agent's node (e.g. architect on Mac falling back to RTX) and pushes
// the warning notification.
func (n *nodeTracker) fallbackSwitch(primary, fallbackAgent string) {
	n.current = nodeForRole(fallbackAgent)
	n.o.pushTelegram(fmt.Sprintf("⚠️ [RTX Fallback] %s/%s #%d: Mac недоступен, этап %s переключён на RTX.", n.owner, n.repo, n.index, primary))
}

// finish announces at task end that the agent stages are done and both nodes
// are free. It is a no-op when the pipeline never reached an agent stage, and
// also when the factory immediately continues with another task — a queued task
// or one running on another worker makes "both nodes free" stale the moment it
// lands, so only a truly idle factory announces it.
func (n *nodeTracker) finish() {
	if n.current == "" {
		return
	}
	// This worker still holds its activeWorkers slot while processIssue runs,
	// so >1 means another task is running concurrently; a non-empty queue means
	// the next task starts the instant this one ends.
	if len(n.o.taskQueue) > 0 || n.o.activeWorkers.Load() > 1 {
		return
	}
	// Auto-merge closes the issue, and Gitea's "closed" webhook re-queues
	// dependent tasks asynchronously (unblockDependents on reindexWg) — that
	// lands after this point, so an immediate push would announce "both nodes
	// free" a moment before the factory picks up the next task. Re-check after
	// a short pause and stay silent when work has arrived in the meantime.
	n.o.reindexWg.Go(func() {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("recovered panic in finish notification", "error", fmt.Errorf("panic: %v", rec))
			}
		}()
		select {
		case <-time.After(nodeFinishDelay):
		case <-n.o.reindexCtx.Done():
			return
		}
		if n.o.activeWorkers.Load() == 0 && len(n.o.taskQueue) == 0 && !n.o.draining.Load() {
			n.o.notifyNodeSwitch(n.owner, n.repo, n.index, n.title, "", "этап агентов завершён", "")
		}
	})
}

// runIdleMonitor ticks every idleCheckInterval until ctx is done, checking the
// idle state and sending at most one Telegram notification per idle period.
func (o *orchestrator) runIdleMonitor(ctx context.Context) {
	ticker := time.NewTicker(idleCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			o.checkIdleAndNotify(ctx)
		}
	}
}

// checkIdleAndNotify sends one Telegram notification when the factory has been
// idle for at least cfg.IdleNotifyTimeout: no worker is active, nothing is
// queued, shutdown has not started, and the idle clock (set by finishTask once
// the last task finished) is older than the timeout. idleNotified is set before
// the network call so a slow send cannot double-fire; the session snapshot is
// taken under idleMu and the message (including its best-effort Gitea checks)
// builds outside the lock.
func (o *orchestrator) checkIdleAndNotify(ctx context.Context) {
	if o.telegramClient == nil {
		return
	}
	o.idleMu.Lock()
	if o.draining.Load() || o.activeWorkers.Load() > 0 || len(o.taskQueue) > 0 {
		o.idleMu.Unlock()
		return
	}
	if o.idleSince.IsZero() || o.idleNotified || time.Since(o.idleSince) < o.cfg.IdleNotifyTimeout {
		o.idleMu.Unlock()
		return
	}
	o.idleNotified = true
	snap := o.sessionStats.snapshotLocked()
	idleDuration := time.Since(o.idleSince)
	o.idleMu.Unlock()

	text := o.buildIdleMessage(ctx, snap, idleDuration)
	if err := sendTelegramMessage(o.telegramClient, o.cfg, text); err != nil {
		slog.Warn("telegram idle notification failed", "error", err)
	}
}

// buildIdleMessage renders the idle notification: downtime in minutes, the
// session summary counters, and — best-effort, bounded by idleRepoCheckTimeout —
// the open ready-for-human PRs and ai-blocked issues of every repo touched this
// session, so the message shows why the pipeline is waiting. Gitea errors never
// block the push; the summary goes out regardless.
func (o *orchestrator) buildIdleMessage(ctx context.Context, snap sessionSnapshot, idleDuration time.Duration) string {
	var b strings.Builder
	fmt.Fprintf(&b, "🏭 AI-фабрика простаивает %d мин.\n\n", int(idleDuration.Minutes()))
	b.WriteString("Итоги сессии:\n")
	fmt.Fprintf(&b, "✅ Выполнено: %d (авто-мерж: %d)\n", snap.completed, snap.autoMerged)
	fmt.Fprintf(&b, "👀 На ручной проверке: %d\n", snap.completed-snap.autoMerged)
	fmt.Fprintf(&b, "ℹ️ Без изменений: %d\n", snap.noChanges)
	fmt.Fprintf(&b, "❌ С ошибкой: %d\n", snap.failed)

	if len(snap.repos) == 0 {
		return b.String()
	}
	checkCtx, cancel := context.WithTimeout(ctx, idleRepoCheckTimeout)
	defer cancel()
	client, err := codegitea.NewClient(o.cfg.GiteaURL,
		codegitea.SetToken(o.cfg.GiteaToken),
		codegitea.SetHTTPClient(&http.Client{Timeout: idleRepoCheckTimeout}))
	if err != nil {
		return b.String()
	}
	for _, repoKey := range snap.repos {
		owner, repo, ok := strings.Cut(repoKey, "/")
		if !ok || owner == "" || repo == "" {
			continue
		}
		// Open PRs waiting for human review.
		prs, _, perr := client.ListRepoPullRequests(owner, repo, codegitea.ListPullRequestsOptions{State: codegitea.StateOpen})
		if perr == nil {
			nums := make([]int64, 0)
			for _, pr := range prs {
				if prHasLabel(pr.Labels, labelReadyHuman) {
					nums = append(nums, pr.Index)
				}
			}
			if len(nums) > 0 {
				fmt.Fprintf(&b, "\n🔍 PR %s ждут ревью\n", formatIssueRefs(nums))
			}
		}
		// Issues still blocked by open dependencies.
		blocked, berr := listBlockedIssues(checkCtx, o.cfg, owner, repo)
		if berr == nil && len(blocked) > 0 {
			nums := make([]int64, 0, len(blocked))
			for _, bi := range blocked {
				nums = append(nums, bi.number)
			}
			fmt.Fprintf(&b, "\n⏳ Заблокированы (ai-blocked): %s — ждут закрытия зависимостей\n", formatIssueRefs(nums))
		}
	}
	return b.String()
}
