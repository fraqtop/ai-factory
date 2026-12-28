// Command orchestrator is a daemon that consumes Gitea "issues labeled" webhooks
// and runs an autonomous software-engineering pipeline for the flagged issue:
//
//	gitea webhook (ai-ready) -> labels + workspace -> indexer
//	  -> scout -> architect -> coder -> git push + CI -> reviewer (loops up to MAX_REVIEW_LOOPS)
//	  -> pull request + human review request.
package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const (
	defaultListenAddr     = ":8090"
	defaultHumanReviewer  = "fraq"
	defaultMaxReviewLoops = 4

	// defaultGatewayURL is the LLM_GATEWAY_URL default: the local gateway that
	// serves the cloud-only "fast" role. Unset env -> this value; an explicit
	// empty or "off" value disables the fast-LLM tasks instead.
	defaultGatewayURL = "http://127.0.0.1:8318"

	// defaultCITimeoutMinutes is the budget for the main CI poll; CI_TIMEOUT_MINUTES
	// overrides it. If CI does not resolve within this budget the task still goes to
	// the reviewer, but finalize waits for the final CI gate (ciGateTimeout) and only
	// creates the PR with confirmed green CI.
	defaultCITimeoutMinutes = 25

	// Pipeline roles. FallbackAgent is tried once when any role's primary
	// agent run fails, for example because its model or server is unavailable.
	defaultScoutAgent     = "scout"
	defaultArchitectAgent = "architect"
	defaultCoderAgent     = "coder"
	defaultReviewerAgent  = "reviewer"
	defaultFallbackAgent  = "fallback"

	// defaultReviewerFallbackAgent is the RTX-hosted reviewer fallback
	// (rtx/tiel-coder): it shares the reviewer sampling role but runs on the
	// other node, so it gets its own agent name instead of the generic fallback.
	defaultReviewerFallbackAgent = "reviewer-fallback"

	// defaultArchitectFallbackAgent is the RTX-hosted architect fallback, the
	// counterpart of the reviewer fallback: named explicitly so node and color
	// mappings treat it as a first-class role instead of an unknown one.
	defaultArchitectFallbackAgent = "architect-fallback"

	// Coder escalation ladder (agent roles, not model names): the first two
	// attempts use the base coder (the second one is an extra chance to fix the
	// first review's findings), a third iteration escalates to coder-mid and
	// further retries to coder-heavy. selectCoderAgent maps iterations onto these.
	coderAgentMid   = "coder-mid"
	coderAgentHeavy = "coder-heavy"

	// mainBranchRef is the only push ref that triggers a background re-index.
	mainBranchRef = "refs/heads/main"

	// defaultMaxConcurrentTasks is the number of pipeline workers the global task
	// queue runs. It defaults to 1 so issues are processed strictly sequentially,
	// which is the whole point of PLAN-7 (avoid overloading the 8 GB / GPU box).
	defaultMaxConcurrentTasks = 1

	// taskQueueBuffer is the capacity shared by both lanes of the in-memory
	// priority task queue (revisions + new tasks). When it fills, the webhook
	// returns 503 until a worker drains a slot.
	taskQueueBuffer = 100

	webhookMaxBytes = 10 << 20 // 10 MiB

	// defaultAgentTimeoutMinutes is the shared budget for one agent stage
	// (scout, architect, coder, reviewer), covering the primary attempt and any
	// fallback attempt within the same deadline. AGENT_TIMEOUT_MINUTES
	// overrides it; a stage that exceeds its budget is killed and labeled
	// errAgentTimeout.
	defaultAgentTimeoutMinutes = 30

	heartbeatInterval      = 5 * time.Minute
	gitTimeout             = 10 * time.Minute
	ciGateTimeout          = 5 * time.Minute
	reindexTimeout         = 30 * time.Minute
	shutdownNotifyTimeout  = 10 * time.Second
	dependencyCheckTimeout = 10 * time.Second

	// idleRepoCheckTimeout bounds the best-effort repository checks (open PRs and
	// blocked issues) in the idle notification so a slow Gitea never delays the push.
	idleRepoCheckTimeout = 10 * time.Second

	// architectWarnChars is the design length above which a warning is logged.
	// The architect output is never truncated; the budget is enforced by the brief.
	architectWarnChars = 8000

	// maxReportCommentChars caps the coder report posted as an issue comment.
	maxReportCommentChars = 8000

	identityName  = "AI Orchestrator"
	identityEmail = "orchestrator@ai-factory.local"
)

// CI polling knobs are package-level vars rather than consts so tests can
// shorten them; the defaults below are the production values.
var (
	ciPollInterval = 10 * time.Second
	ciGracePeriod  = 90 * time.Second

	// idleCheckInterval is how often runIdleMonitor checks the idle state. A var
	// so tests can shorten it.
	idleCheckInterval = 15 * time.Second

	// telegramAPIBase is the Telegram Bot API root. A var so tests can point it
	// at a mock server.
	telegramAPIBase = "https://api.telegram.org"
)

// Label names and colours used across the pipeline.
const (
	labelAIReady = "ai-ready"
	colorAIReady = "#0e8a16"
	descAIReady  = "Task is ready for the AI engineering pipeline."

	labelAIInProgress = "ai-in-progress"
	colorAIInProgress = "#fbca04"
	descAIInProgress  = "The AI pipeline is currently working on this task."

	labelReadyHuman = "ready-for-human"
	colorReadyHuman = "#5319e7"
	descReadyHuman  = "A pull request is ready for human review."

	labelAIFailed = "ai-failed"
	colorAIFailed = "#d93f0b"
	descAIFailed  = "The AI pipeline failed to complete the task."

	labelAISimple = "ai-simple"
	colorAISimple = "#1d76db"
	descAISimple  = "Trigger the pipeline straight to the coder, skipping the architect step."

	labelAIAuto = "ai-auto"
	colorAIAuto = "#1a7f37"
	descAIAuto  = "Trigger the full AI pipeline and auto-merge the PR into main after CI and reviewer approval."

	labelAISimpleAuto = "ai-simple-auto"
	colorAISimpleAuto = "#8250df"
	descAISimpleAuto  = "Trigger the pipeline straight to the coder (skipping scout/architect) and auto-merge into main."

	labelAIRevise = "ai-revise"
	colorAIRevise = "#e36209"
	descAIRevise  = "Send an open PR back to the AI coder to address human review comments."

	labelAINoChanges = "ai-no-changes"
	colorAINoChanges = "#0969da"
	descAINoChanges  = "Coder produced no changes; the task may already be done and needs human review."

	labelAIPaused = "ai-paused"
	colorAIPaused = "#d4c5f9"
	descAIPaused  = "Task paused by human; workspace and branch are preserved."

	labelAIBlocked = "ai-blocked"
	colorAIBlocked = "#e99695"
	descAIBlocked  = "Task is blocked by open dependency issues; will auto-start when resolved."

	labelAIDecomposed = "ai-decomposed"
	colorAIDecomposed = "#006b75"
	descAIDecomposed  = "Issue was decomposed by the architect after a coder timeout, or is a subtask of one."

	labelAILocalOnly = "ai-local-only"
	colorAILocalOnly = "#c5def5"
	descAILocalOnly  = "Override: keep the finished work local only; never deliver it to the configured upstream."

	labelAIPushMain = "ai-push-main"
	colorAIPushMain = "#bf8700"
	descAIPushMain  = "Override: deliver the finished work to the upstream as a single squash commit on the upstream base branch."

	labelAIUpstreamPR = "ai-upstream-pr"
	colorAIUpstreamPR = "#1f883d"
	descAIUpstreamPR  = "Override: deliver the finished work to the upstream as an export branch with a pull/merge request."

	labelAICoderMid = "ai-coder-mid"
	colorAICoderMid = "#a2eeef"
	descAICoderMid  = "Start the coder at the mid level (escalates to heavy after two attempts)."

	labelAICoderHeavy = "ai-coder-heavy"
	colorAICoderHeavy = "#7057ff"
	descAICoderHeavy  = "Start the coder at the heavy level and stay there for all iterations."
)

// labelSpec describes one pipeline label: its name, colour and description.
type labelSpec struct {
	name, color, desc string
}

// pipelineLabels is the single catalogue of every pipeline label the
// orchestrator manages. It is ensured in every repo at daemon start
// (syncAllRepoLabels) and on the first webhook from a repo created after start
// (ensureRepoLabelsOnce), so no label ever has to be created by hand in the UI.
var pipelineLabels = []labelSpec{
	{labelAIReady, colorAIReady, descAIReady},
	{labelAISimple, colorAISimple, descAISimple},
	{labelAIAuto, colorAIAuto, descAIAuto},
	{labelAISimpleAuto, colorAISimpleAuto, descAISimpleAuto},
	{labelAIRevise, colorAIRevise, descAIRevise},
	{labelAIInProgress, colorAIInProgress, descAIInProgress},
	{labelReadyHuman, colorReadyHuman, descReadyHuman},
	{labelAIFailed, colorAIFailed, descAIFailed},
	{labelAINoChanges, colorAINoChanges, descAINoChanges},
	{labelAIPaused, colorAIPaused, descAIPaused},
	{labelAIBlocked, colorAIBlocked, descAIBlocked},
	{labelAIDecomposed, colorAIDecomposed, descAIDecomposed},
	{labelAILocalOnly, colorAILocalOnly, descAILocalOnly},
	{labelAIPushMain, colorAIPushMain, descAIPushMain},
	{labelAIUpstreamPR, colorAIUpstreamPR, descAIUpstreamPR},
	{labelAICoderMid, colorAICoderMid, descAICoderMid},
	{labelAICoderHeavy, colorAICoderHeavy, descAICoderHeavy},
}

// config holds the daemon configuration, read from the environment.
type config struct {
	ListenAddr         string
	GiteaURL           string
	GiteaToken         string
	GiteaWebhookSecret string
	HumanReviewer      string
	IndexerBin         string
	OpenCodeBin        string
	ScoutAgent         string
	ArchitectAgent     string
	ReviewerAgent      string
	FallbackAgent      string

	// ArchitectFallbackAgent is the architect stage's fallback agent (RTX-hosted);
	// it shares the architect sampling role but is a distinct agent name.
	ArchitectFallbackAgent string

	// ReviewerFallbackAgent is the reviewer stage's fallback agent (RTX-hosted);
	// it shares the reviewer sampling role but is a distinct agent name.
	ReviewerFallbackAgent string

	// Sampling holds the per-role sampling configuration: env values parsed at
	// startup (restart to change) plus the hot-reloaded override file path.
	Sampling samplingSettings

	// UpstreamsFile is the hot-reloaded upstreams.json mapping "owner/repo" to
	// a remote repository (GitHub/GitLab) the completed work is delivered to.
	// Empty file or missing entry = no delivery (legacy behaviour).
	UpstreamsFile string

	// UpstreamsStateFile persists the upstream PR sync state (comment cursors
	// and auto-round counters) across restarts; empty disables persistence.
	UpstreamsStateFile string

	// UpstreamPRSyncMinutes is the tick of the background upstream PR sync
	// loop; <= 0 disables the loop entirely.
	UpstreamPRSyncMinutes int

	// UpstreamIssuePollMinutes is the tick of the background import of open
	// external issues assigned to the token owner (per-repo import_assigned
	// opt-in); <= 0 disables the poller entirely.
	UpstreamIssuePollMinutes int

	WorkspacesDir      string
	MaxReviewLoops     int
	MaxConcurrentTasks int
	CITimeout          time.Duration
	AgentTimeout       time.Duration

	// Telegram idle notifications. The monitor only runs when the token, chat ID
	// and a positive IdleNotifyTimeout are set; otherwise it is inert. Requests go
	// to TelegramAPIBase — the direct Bot API or a self-hosted relay (Layero) —
	// authenticated with X-Relay-Secret when TelegramRelaySecret is set.
	TelegramBotToken    string
	TelegramChatID      string
	TelegramAPIBase     string
	TelegramRelaySecret string
	IdleNotifyTimeout   time.Duration

	// Node-switch notifications (Mac/RTX). NodeNotifyDefault is the state the
	// daemon starts with when the flag file is absent; NodeNotifyFlagFile is
	// the on-disk marker written by POST /notify/nodes/off and removed by
	// POST /notify/nodes/on, so the toggle survives restarts.
	NodeNotifyDefault  bool
	NodeNotifyFlagFile string

	// StoppedTasksFile is the JSON file where handleQueueStop (aistop) remembers
	// the tasks it drained from the queue, so handleQueueResume (airesume) can
	// re-enqueue them even after a daemon restart. An empty path disables
	// persistence.
	StoppedTasksFile string

	// LLMGatewayURL is the OpenAI-compatible gateway that serves the cloud-only
	// "fast" role (Groq + gemini-3-5-flash-lite). It backs the lightweight
	// fast-LLM tasks (summaries, verdict normalization, search-query expansion,
	// commit messages). An empty string disables them: every fast call then
	// fails open to the pre-existing local logic.
	LLMGatewayURL string
}

// defaultIndexerBin is the default indexer path: <repo>/bin/indexer, derived from
// the orchestrator executable location (deploy.sh builds both as <repo>/bin/*).
// INDEXER_BIN overrides; empty when the location can't be derived.
func defaultIndexerBin() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(exe), "indexer")
}

// defaultWorkspacesDir is the default workspaces directory: <repo>/workspaces
// (parent of the bin directory). WORKSPACES_DIR overrides; empty when the
// location can't be derived.
func defaultWorkspacesDir() string {
	exe, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Join(filepath.Dir(filepath.Dir(exe)), "workspaces")
}

// defaultOpenCodeBin is the default opencode binary path: ~/.opencode/bin/opencode
// (the installer default). OPENCODE_BIN overrides.
func defaultOpenCodeBin() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".opencode", "bin", "opencode")
}

func loadConfig() config {
	maxLoops := getEnvInt("MAX_REVIEW_LOOPS", defaultMaxReviewLoops)
	if maxLoops < 1 {
		maxLoops = defaultMaxReviewLoops
	}
	maxTasks := getEnvInt("MAX_CONCURRENT_TASKS", defaultMaxConcurrentTasks)
	if maxTasks < 1 {
		maxTasks = defaultMaxConcurrentTasks
	}
	ciTimeoutMin := getEnvInt("CI_TIMEOUT_MINUTES", defaultCITimeoutMinutes)
	if ciTimeoutMin < 1 {
		ciTimeoutMin = defaultCITimeoutMinutes
	}
	agentTimeoutMin := getEnvInt("AGENT_TIMEOUT_MINUTES", defaultAgentTimeoutMinutes)
	if agentTimeoutMin < 1 {
		agentTimeoutMin = defaultAgentTimeoutMinutes
	}
	idleNotifyMin := getEnvInt("IDLE_NOTIFY_MINUTES", 0)
	workspacesDir := getEnv("WORKSPACES_DIR", defaultWorkspacesDir())
	return config{
		ListenAddr:         getEnv("LISTEN_ADDR", defaultListenAddr),
		GiteaURL:           getEnv("GITEA_URL", ""),
		GiteaToken:         getEnv("GITEA_TOKEN", ""),
		GiteaWebhookSecret: getEnv("GITEA_WEBHOOK_SECRET", ""),
		HumanReviewer:      getEnv("HUMAN_REVIEWER", defaultHumanReviewer),
		IndexerBin:         getEnv("INDEXER_BIN", defaultIndexerBin()),
		OpenCodeBin:        getEnv("OPENCODE_BIN", defaultOpenCodeBin()),
		ScoutAgent:         getEnv("SCOUT_AGENT", defaultScoutAgent),
		ArchitectAgent:     getEnv("ARCHITECT_AGENT", defaultArchitectAgent),
		ReviewerAgent:      getEnv("REVIEWER_AGENT", defaultReviewerAgent),
		FallbackAgent:      getEnv("FALLBACK_AGENT", defaultFallbackAgent),

		ArchitectFallbackAgent: getEnv("ARCHITECT_FALLBACK_AGENT", defaultArchitectFallbackAgent),

		ReviewerFallbackAgent: getEnv("REVIEWER_FALLBACK_AGENT", defaultReviewerFallbackAgent),

		Sampling: newSamplingSettings(os.Getenv("ROLE_SAMPLING"), getEnv("ROLE_SAMPLING_FILE", defaultRoleSamplingFilePath())),

		UpstreamsFile: getEnv("UPSTREAM_REPOS_FILE", defaultUpstreamsFilePath()),

		UpstreamsStateFile:    getEnv("UPSTREAM_STATE_FILE", defaultUpstreamStateFilePath()),
		UpstreamPRSyncMinutes: getEnvInt("UPSTREAM_PR_SYNC_MINUTES", 3),

		UpstreamIssuePollMinutes: getEnvInt("UPSTREAM_ISSUE_POLL_MINUTES", 5),

		WorkspacesDir:      workspacesDir,
		MaxReviewLoops:     maxLoops,
		MaxConcurrentTasks: maxTasks,
		CITimeout:          time.Duration(ciTimeoutMin) * time.Minute,
		AgentTimeout:       time.Duration(agentTimeoutMin) * time.Minute,

		TelegramBotToken:    getEnv("TELEGRAM_BOT_TOKEN", ""),
		TelegramChatID:      getEnv("TELEGRAM_CHAT_ID", ""),
		TelegramAPIBase:     getEnv("TELEGRAM_API_BASE", telegramAPIBase),
		TelegramRelaySecret: getEnv("TELEGRAM_RELAY_SECRET", ""),
		IdleNotifyTimeout:   time.Duration(idleNotifyMin) * time.Minute,

		NodeNotifyDefault:  getEnvBool("NODE_NOTIFY_DEFAULT", true),
		NodeNotifyFlagFile: getEnv("NODE_NOTIFY_FLAG_FILE", filepath.Join(workspacesDir, ".node-notify-disabled")),

		StoppedTasksFile: getEnv("AI_STOPPED_TASKS_FILE", defaultStoppedTasksFilePath()),

		LLMGatewayURL: loadGatewayURL(),
	}
}

func getEnv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}

func getEnvInt(key string, def int) int {
	if v := os.Getenv(key); v != "" {
		if n, err := strconv.Atoi(strings.TrimSpace(v)); err == nil {
			return n
		}
	}
	return def
}

func getEnvBool(key string, def bool) bool {
	if v := os.Getenv(key); v != "" {
		if b, err := strconv.ParseBool(strings.TrimSpace(v)); err == nil {
			return b
		}
	}
	return def
}

// loadGatewayURL reads LLM_GATEWAY_URL for the cloud-only "fast" role. An unset
// variable yields defaultGatewayURL; an explicit empty or "off" value disables
// the fast-LLM tasks (returns ""). LookupEnv is required here because getEnv
// collapses "unset" and "empty" and could not express disable-via-empty.
func loadGatewayURL() string {
	if v, ok := os.LookupEnv("LLM_GATEWAY_URL"); ok {
		if v == "" || strings.EqualFold(v, "off") {
			return ""
		}
		return v
	}
	return defaultGatewayURL
}

func main() {
	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))

	cfg := loadConfig()

	if cfg.GiteaWebhookSecret == "" {
		slog.Error("GITEA_WEBHOOK_SECRET is required to prevent webhook forgery; aborting")
		os.Exit(1)
	}

	if err := os.MkdirAll(cfg.WorkspacesDir, 0o755); err != nil {
		slog.Error("create workspaces directory", "dir", cfg.WorkspacesDir, "error", err)
	}

	if cfg.GiteaToken == "" || strings.Contains(cfg.GiteaToken, "<GITEA_API_TOKEN>") {
		slog.Warn("GITEA_TOKEN is unset or a placeholder — webhook processing will fail, but the health endpoint is available",
			"has_token", cfg.GiteaToken != "" && !strings.Contains(cfg.GiteaToken, "<GITEA_API_TOKEN>"))
	}

	srv := &orchestrator{cfg: cfg, botUser: resolveBotUser(cfg)}
	if srv.botUser != "" {
		slog.Info("authenticated as Gitea user", "user", srv.botUser)
	}
	// Node-switch notifications start enabled only when the default says so and
	// no off-marker is on disk (written by POST /notify/nodes/off).
	if cfg.NodeNotifyDefault {
		if _, err := os.Stat(cfg.NodeNotifyFlagFile); errors.Is(err, fs.ErrNotExist) {
			srv.nodeNotifyEnabled.Store(true)
		}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", srv.handleHealth)
	mux.HandleFunc("POST /webhook/gitea", srv.handleWebhook)
	mux.HandleFunc("GET /notify/nodes", srv.handleNodeNotifyStatus)
	mux.HandleFunc("/notify/nodes/on", srv.handleNodeNotifyOn)
	mux.HandleFunc("/notify/nodes/off", srv.handleNodeNotifyOff)
	mux.HandleFunc("/queue/stop", srv.handleQueueStop)
	mux.HandleFunc("/queue/resume", srv.handleQueueResume)
	mux.HandleFunc("GET /status", srv.handleStatus)
	mux.Handle("/metrics", promhttp.Handler())

	httpSrv := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           mux,
		ReadHeaderTimeout: 30 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      2 * time.Minute,
		IdleTimeout:       5 * time.Minute,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Wire the global task queue: a two-lane priority queue (revisions before
	// new tasks, FIFO within each lane, shared taskQueueBuffer cap) plus one
	// worker goroutine per configured slot. Workers pick tasks until shutdown;
	// the queue is never closed (send-on-closed panic risk), so workers exit via
	// ctx.Done() and leftovers are dropped after Wait().
	srv.taskQueue = newPriorityTaskQueue(taskQueueBuffer)
	srv.processTask = srv.runTask
	srv.reindexFn = srv.reindexMain
	// reindexCtx drives the background re-index goroutines (push-triggered and
	// merge-cleanup-triggered). It is cancelled on shutdown so the git/indexer
	// child processes they spawn (exec.CommandContext) are terminated promptly
	// instead of being orphaned when the process exits.
	srv.reindexCtx, srv.reindexCancel = context.WithCancel(context.Background())
	defer srv.reindexCancel()
	// Ensure the pipeline labels exist in every repo visible to the token at
	// start. Runs in the background so startup is never blocked by a slow Gitea;
	// reindexCtx cancels it on shutdown and reindexWg.Wait() below joins it.
	srv.reindexWg.Go(func() {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("recovered panic in startup label sync", "error", fmt.Errorf("panic: %v", rec))
			}
		}()
		srv.syncAllRepoLabels(srv.reindexCtx)
	})
	for range cfg.MaxConcurrentTasks {
		srv.workersWg.Go(func() { srv.runWorker(ctx) })
	}

	// Idle notification: only when fully configured (token + chat ID + positive
	// timeout); otherwise the monitor is inert and Telegram never affects the
	// pipeline. It runs on reindexWg so shutdown joins it after the signal
	// context is cancelled.
	if cfg.TelegramBotToken != "" && cfg.TelegramChatID != "" && cfg.IdleNotifyTimeout > 0 {
		srv.telegramClient = newTelegramClient()
		srv.reindexWg.Go(func() {
			defer func() {
				if rec := recover(); rec != nil {
					slog.Error("recovered panic in idle monitor", "error", fmt.Errorf("panic: %v", rec))
				}
			}()
			srv.runIdleMonitor(ctx)
		})
	}

	// Background upstream PR sync (issue #37): reconciles exported PRs with
	// their upstream fate (merged/closed/new human comments) on a fixed tick.
	// Disabled when UPSTREAM_PR_SYNC_MINUTES <= 0; runs on reindexWg so
	// shutdown cancels and joins it.
	if cfg.UpstreamPRSyncMinutes > 0 {
		srv.reindexWg.Go(func() {
			defer func() {
				if rec := recover(); rec != nil {
					slog.Error("recovered panic in upstream PR sync", "error", fmt.Errorf("panic: %v", rec))
				}
			}()
			srv.runUpstreamPRSync(srv.reindexCtx)
		})
	}

	// Background upstream issue import (issue #50): open external issues
	// assigned to the token owner are imported into local Gitea per repo
	// opt-in (import_assigned). Disabled when UPSTREAM_ISSUE_POLL_MINUTES <= 0;
	// runs on reindexWg so shutdown cancels and joins it.
	if cfg.UpstreamIssuePollMinutes > 0 {
		srv.reindexWg.Go(func() {
			defer func() {
				if rec := recover(); rec != nil {
					slog.Error("recovered panic in upstream issue poll", "error", fmt.Errorf("panic: %v", rec))
				}
			}()
			srv.runUpstreamIssuePoll(srv.reindexCtx)
		})
	}

	go func() {
		slog.Info("orchestrator listening", "addr", cfg.ListenAddr, "gitea_url", cfg.GiteaURL)
		if err := httpSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			slog.Error("http server error", "error", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	slog.Info("shutdown signal received")
	srv.draining.Store(true)
	// Cancel in-flight re-indexes so their git/indexer child processes are
	// terminated promptly instead of orphaned once the process exits.
	srv.reindexCancel()
	// Let the in-flight task finish, then drop any tasks still queued and release
	// their dedup keys. Keep the HTTP listener up while the task drains: the
	// ai-paused webhook is the only way to cancel a running pipeline, and a
	// graceful restart must not make pause unreachable. New issue tasks are
	// already rejected with 503 by the draining guard, so the listener only
	// serves control requests (pause/resume) during this window.
	srv.workersWg.Wait()

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := httpSrv.Shutdown(shutdownCtx); err != nil {
		slog.Error("graceful shutdown failed", "error", err)
	}

	// Wait for in-flight re-index goroutines to unwind after cancellation,
	// bounded by a deadline so a stuck child can never hang shutdown.
	reindexDone := make(chan struct{})
	go func() { srv.reindexWg.Wait(); close(reindexDone) }()
	select {
	case <-reindexDone:
	case <-time.After(shutdownNotifyTimeout):
		slog.Warn("re-index shutdown deadline exceeded; proceeding")
	}

	// Drop any tasks still queued, posting a comment per task. Notifications run
	// in tracked goroutines bounded by a deadline so a blackholed Gitea can never
	// hang shutdown.
	var notifyWg sync.WaitGroup
	srv.dropQueuedTasks(&notifyWg)
	notifyDone := make(chan struct{})
	go func() { notifyWg.Wait(); close(notifyDone) }()
	select {
	case <-notifyDone:
	case <-time.After(shutdownNotifyTimeout):
		slog.Warn("drop-notification deadline exceeded; proceeding")
	}
	slog.Info("orchestrator stopped")
}

type orchestrator struct {
	cfg config
	store

	// stoppedTasksMu serializes every read-modify-write of the stopped-tasks
	// file: handleQueueStop's load+merge+save and handleQueueResume's initial
	// read, consumed-task drop and final merge. Without it a parallel
	// aistop/airesume pair can clobber each other's batch on disk.
	stoppedTasksMu sync.Mutex

	// botUser is the username owning GiteaToken, resolved at startup. It is
	// used to skip review requests that would target the PR author (Gitea
	// rejects "poster of pr can't be reviewer").
	botUser string

	// taskQueue is the global two-lane priority queue of issue tasks waiting for
	// a free worker: revisions (isRevision) are served before new tasks, FIFO
	// within each lane. It is never closed; on shutdown the workers exit via
	// ctx.Done() and any remaining tasks are dropped (see dropQueuedTasks).
	taskQueue *priorityTaskQueue
	// workersWg tracks the pipeline worker goroutines so shutdown can wait for
	// the in-flight task to finish.
	workersWg sync.WaitGroup
	// reindexWg tracks background re-index goroutines (push-triggered and
	// merge-cleanup-triggered). On shutdown their context is cancelled, so the
	// git/indexer child processes they spawn are killed and the goroutines
	// return; shutdown waits on this group so it never orphans them.
	reindexWg sync.WaitGroup
	// activeWorkers is the number of workers currently running a task.
	activeWorkers atomic.Int64
	// draining is set when shutdown has started; the webhook returns 503 for
	// new issue tasks and push re-indexes while it is true.
	draining atomic.Bool
	// processTask is the function each worker calls for a dequeued task; it
	// returns the task's outcome for the idle-notification session summary. It is
	// set to o.runTask at startup; tests override it to observe queue behavior
	// without a live Gitea.
	processTask func(t task) taskOutcome
	// reindexFn re-indexes a repo's main branch on push. It is set to
	// o.reindexMain at startup; tests override it to observe push handling
	// without a live clone.
	reindexFn func(ctx context.Context, owner, repo string)
	// reindexCtx drives background re-index goroutines (push-triggered and
	// merge-cleanup-triggered). It is cancelled on shutdown so the git/indexer
	// child processes they spawn are killed rather than orphaned. Set at
	// startup and cancelled in main's shutdown sequence.
	reindexCtx context.Context
	// reindexCancel cancels reindexCtx.
	reindexCancel context.CancelFunc

	// indexedMu guards lastIndexedSHA.
	indexedMu sync.Mutex
	// lastIndexedSHA records, per "owner/repo", the origin/main SHA at which the
	// indexer last completed successfully (set by processIssue's indexing step and
	// by reindexMain after merge-triggered re-indexes). A task whose workspace is
	// already on that SHA skips the duplicate indexer run — no wasted CPU/RAM/disk
	// on the node when main has not moved.
	lastIndexedSHA map[string]string

	// syncedRepos caches repos whose pipeline labels are already ensured, keyed
	// "owner/repo". It is written by the startup sync (syncAllRepoLabels) and by
	// webhook-driven ensureRepoLabelsOnce so repeated webhooks for a known repo
	// never re-issue label requests.
	syncedRepos sync.Map

	// cancelsMu guards cancels; cancels maps a running task's key
	// ("owner/repo#N") to its context cancel function so the webhook can abort
	// the in-flight pipeline when a human adds the ai-paused label (see
	// abortTask, runTask and pauseIssue).
	cancelsMu sync.Mutex
	cancels   map[string]context.CancelFunc

	// pausedMu guards pausedKeys; pausedKeys marks tasks a human paused via
	// ai-paused while they were still queued or had not yet registered their
	// cancel function. runWorker and runTask consume the marker to skip the
	// pipeline instead of starting work the webhook could not abort yet.
	pausedMu   sync.Mutex
	pausedKeys map[string]bool

	// statusMu guards running; running maps a task key ("owner/repo#N") to the
	// task a worker is currently processing (stage, node, start time). It backs
	// GET /status and the aistatus shell command. Written by processIssue on
	// the task's own goroutine, read by the HTTP handler.
	statusMu sync.Mutex
	running  map[string]runningTask

	// telegramClient sends idle notifications; nil when Telegram is not
	// configured (missing token/chat ID or non-positive timeout).
	telegramClient *http.Client

	// upstreamStateMu guards upstreamState, the persisted upstream PR sync
	// state (comment cursors + auto-round counters), lazily loaded from
	// cfg.UpstreamsStateFile. Mutated by the sync loop and by the ai-revise
	// webhook (which resets the round counter for a manual revision).
	upstreamStateMu sync.Mutex
	upstreamState   map[string]upstreamSyncState

	// upstreamOwnerMu guards upstreamOwnerCache: the upstream API token owner
	// logins per API base (GET {apiBase}/user), fetched once so the sync loop
	// can filter the token's own comments out of human feedback.
	upstreamOwnerMu    sync.Mutex
	upstreamOwnerCache map[string]string

	// nodeNotifyEnabled gates the Mac/RTX node-switch notifications. It is
	// toggled at runtime by POST /notify/nodes/{on,off} and persisted through
	// cfg.NodeNotifyFlagFile so the choice survives restarts.
	nodeNotifyEnabled atomic.Bool

	// idleMu guards the idle-tracking state below: idleSince/idleNotified and the
	// sessionStats counters. The idle monitor reads activeWorkers/taskQueue under
	// this lock too, so a worker finishing concurrently can never race the
	// notification decision (see beginSession/finishTask/checkIdleAndNotify).
	idleMu       sync.Mutex
	idleSince    time.Time
	idleNotified bool
	sessionStats sessionStats
}

func (o *orchestrator) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
}

func repositoryOwner(p webhookPayload) string {
	return resolveOwner("", p.Repository.Owner.Username, p.Repository.Owner.Name)
}

// resolveOwner resolves a repository owner username, tolerating the different
// shapes Gitea uses across webhook events: pull_request payloads carry
// "owner.login", issue payloads carry "owner.username"/"owner.name". The
// arguments are ordered (login, username, name) to match the payload fields and
// the priority: login wins, then username, then name.
func resolveOwner(login, username, name string) string {
	if login != "" {
		return login
	}
	if username != "" {
		return username
	}
	return name
}

// resolveBotUser returns the username owning the configured token, or "" if it
// cannot be determined (missing token, unreachable Gitea). Best-effort: a failed
// lookup only means review requests are attempted and may warn. The request is
// bounded by dependencyCheckTimeout so an unresponsive Gitea never delays the
// HTTP server start.
func resolveBotUser(cfg config) string {
	if cfg.GiteaToken == "" || strings.Contains(cfg.GiteaToken, "<GITEA_API_TOKEN>") {
		return ""
	}
	ctx, cancel := context.WithTimeout(context.Background(), dependencyCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(cfg.GiteaURL, "/")+"/api/v1/user", nil)
	if err != nil {
		return ""
	}
	req.Header.Set("Authorization", "token "+cfg.GiteaToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		slog.Warn("resolve bot user: gitea unreachable", "error", err)
		return ""
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		slog.Warn("resolve bot user: unexpected status", "status", resp.StatusCode)
		return ""
	}
	var u struct {
		Username string `json:"username"`
	}
	if err := json.UnmarshalRead(io.LimitReader(resp.Body, 1<<20), &u); err != nil {
		slog.Warn("resolve bot user: decode response", "error", err)
		return ""
	}
	return u.Username
}

// stripSignaturePrefix removes the "sha256=" (or "sha1=") algorithm prefix that
// Gitea attaches to X-Gitea-Signature; the SDK decodes the bare hex value.
func stripSignaturePrefix(s string) string {
	if i := strings.IndexByte(s, '='); i >= 0 {
		return s[i+1:]
	}
	return s
}
