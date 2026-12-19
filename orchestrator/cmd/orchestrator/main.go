// Command orchestrator is a daemon that consumes Gitea "issues labeled" webhooks
// and runs an autonomous software-engineering pipeline for the flagged issue:
//
//	gitea webhook (ai-ready) -> labels + workspace -> indexer
//	  -> scout -> architect -> coder -> git push + CI -> reviewer (loops up to MAX_REVIEW_LOOPS)
//	  -> pull request + human review request.
package main

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	codegitea "code.gitea.io/sdk/gitea"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

const (
	defaultListenAddr     = ":8090"
	defaultIndexerBin     = "/home/fraq/projects/ai-factory/bin/indexer"
	defaultOpenCodeBin    = "/home/fraq/.opencode/bin/opencode"
	defaultWorkspacesDir  = "/home/fraq/projects/ai-factory/workspaces"
	defaultHumanReviewer  = "fraq"
	defaultMaxReviewLoops = 3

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

	// Coder escalation ladder (agent roles, not model names): the first attempt
	// uses the base coder, a second iteration escalates to coder-mid and further
	// retries to coder-heavy. selectCoderAgent maps iterations onto these.
	coderAgentMid   = "coder-mid"
	coderAgentHeavy = "coder-heavy"

	// mainBranchRef is the only push ref that triggers a background re-index.
	mainBranchRef = "refs/heads/main"

	// defaultMaxConcurrentTasks is the number of pipeline workers the global task
	// queue runs. It defaults to 1 so issues are processed strictly sequentially,
	// which is the whole point of PLAN-7 (avoid overloading the 8 GB / GPU box).
	defaultMaxConcurrentTasks = 1

	// taskQueueBuffer is the capacity of the in-memory FIFO task queue. When it
	// fills, the webhook returns 503 until a worker drains a slot.
	taskQueueBuffer = 100

	webhookMaxBytes = 10 << 20 // 10 MiB

	// defaultAgentTimeoutMinutes is the budget for a single agent run (scout,
	// architect, coder, reviewer). AGENT_TIMEOUT_MINUTES overrides it; a run that
	// exceeds its budget is killed and labeled errAgentTimeout.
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
	workspacesDir := getEnv("WORKSPACES_DIR", defaultWorkspacesDir)
	return config{
		ListenAddr:         getEnv("LISTEN_ADDR", defaultListenAddr),
		GiteaURL:           getEnv("GITEA_URL", ""),
		GiteaToken:         getEnv("GITEA_TOKEN", ""),
		GiteaWebhookSecret: getEnv("GITEA_WEBHOOK_SECRET", ""),
		HumanReviewer:      getEnv("HUMAN_REVIEWER", defaultHumanReviewer),
		IndexerBin:         getEnv("INDEXER_BIN", defaultIndexerBin),
		OpenCodeBin:        getEnv("OPENCODE_BIN", defaultOpenCodeBin),
		ScoutAgent:         getEnv("SCOUT_AGENT", defaultScoutAgent),
		ArchitectAgent:     getEnv("ARCHITECT_AGENT", defaultArchitectAgent),
		ReviewerAgent:      getEnv("REVIEWER_AGENT", defaultReviewerAgent),
		FallbackAgent:      getEnv("FALLBACK_AGENT", defaultFallbackAgent),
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

// webhookPayload is the subset of the Gitea "issues" (labeled) event we care about.
type webhookPayload struct {
	Action string `json:"action"`
	Issue  struct {
		Number int        `json:"number"`
		Title  string     `json:"title"`
		Body   string     `json:"body"`
		Labels []labelRef `json:"labels"`
	} `json:"issue"`
	Repository struct {
		Name  string `json:"name"`
		Owner struct {
			Username string `json:"username"`
			Name     string `json:"name"`
		} `json:"owner"`
	} `json:"repository"`
}

// pullRequestPayload is the subset of the Gitea "pull_request" event we care
// about. Gitea's native webhook carries no typed payload, so the fields we need
// are declared here. The repository owner may arrive as "login" (repository
// object) or "username"/"name", so all three are captured.
type pullRequestPayload struct {
	Action      string `json:"action"`
	PullRequest struct {
		Merged bool       `json:"merged"`
		Number int        `json:"number"`
		State  string     `json:"state"`
		Labels []labelRef `json:"labels"`
		Head   struct {
			Ref string `json:"ref"`
		} `json:"head"`
	} `json:"pull_request"`
	Repository struct {
		Name  string `json:"name"`
		Owner struct {
			Login    string `json:"login"`
			Username string `json:"username"`
			Name     string `json:"name"`
		} `json:"owner"`
	} `json:"repository"`
}

type labelRef struct {
	ID   int64  `json:"id"`
	Name string `json:"name"`
}

// store holds the in-flight dedup map.
type store struct {
	mu       sync.Mutex
	inFlight map[string]bool
}

func (s *store) try(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.inFlight == nil {
		s.inFlight = make(map[string]bool)
	}
	if s.inFlight[key] {
		return false
	}
	s.inFlight[key] = true
	return true
}

func (s *store) release(key string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.inFlight, key)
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

	// Wire the global task queue: a buffered FIFO channel plus one worker
	// goroutine per configured slot. Workers pick tasks until shutdown; the
	// channel is never closed (send-on-closed panic risk), so workers exit via
	// ctx.Done() and leftovers are dropped after Wait().
	srv.taskQueue = make(chan task, taskQueueBuffer)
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

	// botUser is the username owning GiteaToken, resolved at startup. It is
	// used to skip review requests that would target the PR author (Gitea
	// rejects "poster of pr can't be reviewer").
	botUser string

	// taskQueue is the global FIFO queue of issue tasks waiting for a free
	// worker. It is never closed; on shutdown the workers exit via ctx.Done()
	// and any remaining tasks are dropped (see dropQueuedTasks).
	taskQueue chan task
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

	// telegramClient sends idle notifications; nil when Telegram is not
	// configured (missing token/chat ID or non-positive timeout).
	telegramClient *http.Client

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

// setCancel records the cancel function of a running task under its key so the
// webhook can abort it when a human adds the ai-paused label. The map is
// lazily initialized because the orchestrator is constructed without one.
func (o *orchestrator) setCancel(key string, fn context.CancelFunc) {
	o.cancelsMu.Lock()
	defer o.cancelsMu.Unlock()
	if o.cancels == nil {
		o.cancels = make(map[string]context.CancelFunc)
	}
	o.cancels[key] = fn
}

// delCancel removes a task's cancel function once the task finished.
func (o *orchestrator) delCancel(key string) {
	o.cancelsMu.Lock()
	defer o.cancelsMu.Unlock()
	delete(o.cancels, key)
}

// abortTask cancels the running task registered under key and reports whether
// a task was found. Called from handleWebhook when ai-paused lands on an issue
// without ai-ready; the cancelled pipeline unwinds with context.Canceled and
// runTask turns that into a pause instead of a failure.
func (o *orchestrator) abortTask(key string) bool {
	o.cancelsMu.Lock()
	fn := o.cancels[key]
	o.cancelsMu.Unlock()
	if fn == nil {
		return false
	}
	fn()
	return true
}

// markPaused records that a human paused key via ai-paused. abortTask only
// cancels a pipeline that is already running, so the marker lets a worker skip
// a task still waiting in the queue and lets runTask re-check after it
// registers its cancel function, closing the start race.
func (o *orchestrator) markPaused(key string) {
	o.pausedMu.Lock()
	defer o.pausedMu.Unlock()
	if o.pausedKeys == nil {
		o.pausedKeys = make(map[string]bool)
	}
	o.pausedKeys[key] = true
}

// takePaused reports whether key carries a pause marker and clears it.
func (o *orchestrator) takePaused(key string) bool {
	o.pausedMu.Lock()
	defer o.pausedMu.Unlock()
	if !o.pausedKeys[key] {
		return false
	}
	delete(o.pausedKeys, key)
	return true
}

// clearPaused removes a pause marker left for key. It is called on resume (a
// trigger label next to ai-paused) and when a task finishes, so a stale marker
// can never pause the next run of the same issue.
func (o *orchestrator) clearPaused(key string) {
	o.pausedMu.Lock()
	defer o.pausedMu.Unlock()
	delete(o.pausedKeys, key)
}

// task is a single pipeline unit dequeued by a worker. key is the dedup key
// "owner/repo#N"; skipArchitect is set for ai-simple/ai-simple-auto issues,
// autoMerge for ai-auto/ai-simple-auto issues (PR merged into main after CI
// and reviewer approval instead of ready-for-human). isRevision marks an
// ai-revise task: an open PR is sent back to the coder with the human's review
// comments; prIndex is the open PR number when known from the webhook (0 when
// the label landed on the issue and processIssue must resolve it).
type task struct {
	key           string
	owner, repo   string
	index         int64
	title, body   string
	skipArchitect bool
	autoMerge     bool
	isRevision    bool
	prIndex       int64
}

func (o *orchestrator) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok"))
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

func (o *orchestrator) handleWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, webhookMaxBytes))
	if err != nil {
		slog.Warn("read webhook body", "error", err)
		http.Error(w, "read failed", http.StatusBadRequest)
		return
	}

	ok, err := codegitea.VerifyWebhookSignature(o.cfg.GiteaWebhookSecret, stripSignaturePrefix(r.Header.Get("X-Gitea-Signature")), body)
	if err != nil || !ok {
		slog.Warn("webhook signature verification failed")
		http.Error(w, "invalid signature", http.StatusUnauthorized)
		return
	}

	// Accept both the "issues" (labeled) event that drives the pipeline and the
	// "pull_request" event used to clean up after an ai task branch is closed.
	// Both are HMAC-verified above; anything else is ignored.
	event := r.Header.Get("X-Gitea-Event")
	if event == "pull_request" {
		o.handlePullRequest(w, body)
		return
	}
	if event == "push" {
		o.handlePush(w, body)
		return
	}
	if event != "issues" {
		slog.Info("webhook ignored: unknown event", "event", event)
		w.WriteHeader(http.StatusOK)
		return
	}

	var payload webhookPayload
	if err := json.UnmarshalRead(bytes.NewReader(body), &payload); err != nil {
		slog.Warn("decode webhook payload", "error", err)
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}

	// Any issues event (even "opened", before any label exists) from a repo
	// created after daemon start is the first signal that the repo exists: make
	// sure its pipeline labels are synced. Cached per repo, so later webhooks
	// are no-ops and the webhook itself never waits on Gitea API calls.
	o.ensureRepoLabelsOnce(repositoryOwner(payload), payload.Repository.Name)

	// Issue closed (typically its PR merged with "Closes #N"): any ai-blocked
	// issues in this repo may have just become unblocked. Ack immediately and do
	// the re-check in the background so the webhook never waits on Gitea API calls.
	if payload.Action == "closed" {
		owner := repositoryOwner(payload)
		repo := payload.Repository.Name
		if owner == "" || repo == "" {
			slog.Warn("close webhook missing repository/owner", "owner", owner, "repo", repo)
			http.Error(w, "missing repository", http.StatusBadRequest)
			return
		}
		if o.draining.Load() {
			slog.Info("rejecting close webhook: orchestrator shutting down", "owner", owner, "repo", repo)
			http.Error(w, "orchestrator shutting down", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		o.reindexWg.Go(func() {
			defer func() {
				if rec := recover(); rec != nil {
					slog.Error("recovered panic in unblockDependents", "owner", owner, "repo", repo, "error", fmt.Errorf("panic: %v", rec))
				}
			}()
			o.unblockDependents(o.reindexCtx, owner, repo)
		})
		return
	}

	// Gitea's native label event uses action "label_updated" (GitHub-style
	// "labeled" never arrives) and carries no top-level label field: the issue
	// object holds the resulting label set. Trigger when any of the trigger
	// labels (ai-ready, ai-simple, ai-auto, ai-simple-auto, ai-revise) is present
	// and ai-in-progress is not; the orchestrator adds ai-in-progress first and
	// then best-effort removes ALL trigger labels at pipeline start, so its own
	// label transitions stay guarded and never re-trigger processing.
	if payload.Action != "label_updated" {
		slog.Info("webhook ignored: not a label update", "action", payload.Action)
		w.WriteHeader(http.StatusOK)
		return
	}

	owner := repositoryOwner(payload)
	repo := payload.Repository.Name
	index := int64(payload.Issue.Number)
	key := fmt.Sprintf("%s/%s#%d", owner, repo, index)

	hasReady, hasInProgress, hasSimple, hasPaused, hasBlocked := false, false, false, false, false
	hasAuto, hasSimpleAuto, hasRevise := false, false, false
	for _, l := range payload.Issue.Labels {
		switch l.Name {
		case labelAIReady:
			hasReady = true
		case labelAIInProgress:
			hasInProgress = true
		case labelAISimple:
			hasSimple = true
		case labelAIAuto:
			hasAuto = true
		case labelAISimpleAuto:
			hasSimpleAuto = true
		case labelAIRevise:
			hasRevise = true
		case labelAIPaused:
			hasPaused = true
		case labelAIBlocked:
			hasBlocked = true
		}
	}

	// Manual pause: ai-paused without ANY trigger label aborts the in-flight task
	// (its context is cancelled; runTask then marks the issue paused instead of
	// failed). Ack and return so the task is not re-queued while ai-paused sits
	// on it. ai-paused together with any of the five trigger labels (including
	// ai-revise) is a resume: it falls through to the normal queueing path, and
	// processIssue takes ai-paused off at start.
	if hasPaused && !hasReady && !hasSimple && !hasAuto && !hasSimpleAuto && !hasRevise {
		// Mark the key before aborting: abortTask only cancels a pipeline that
		// is already running, while a task still queued (or one that has not
		// yet registered its cancel function) must be skipped when a worker
		// picks it up. runWorker and runTask consume the marker.
		o.markPaused(key)
		if o.abortTask(key) {
			slog.Info("task paused via webhook", "key", key)
		} else {
			slog.Info("task marked paused via webhook", "key", key)
		}
		w.WriteHeader(http.StatusOK)
		return
	}

	// A trigger label alongside ai-paused is a resume. Drop any pause marker
	// left by a pause that landed while the task was queued, so the resumed
	// task is not immediately paused again when it starts.
	if hasReady || hasSimple || hasAuto || hasSimpleAuto || hasRevise {
		o.clearPaused(key)
	}

	// Blocked issues wait for their dependencies: the dependency gate in
	// processIssue keeps the issue's original trigger label on it alongside
	// ai-blocked, so the label_updated webhook fired by that re-add must not
	// re-queue the task — otherwise block → re-add → webhook → block would loop
	// forever. unblockDependents removes ai-blocked first, so the webhook that
	// re-queues an unblocked issue never carries this label.
	if hasBlocked {
		slog.Info("webhook ignored: issue ai-blocked, waiting for dependencies", "issue", payload.Issue.Number)
		w.WriteHeader(http.StatusOK)
		return
	}

	if !hasReady && !hasSimple && !hasAuto && !hasSimpleAuto && !hasRevise {
		slog.Info("webhook ignored: no trigger label (ai-ready/ai-simple/ai-auto/ai-simple-auto/ai-revise) on issue", "issue", payload.Issue.Number)
		w.WriteHeader(http.StatusOK)
		return
	}
	if hasInProgress {
		slog.Info("webhook ignored: issue already in progress", "issue", payload.Issue.Number)
		w.WriteHeader(http.StatusOK)
		return
	}

	if owner == "" || repo == "" {
		slog.Warn("webhook missing repository/owner", "owner", owner, "repo", repo)
		http.Error(w, "missing repository", http.StatusBadRequest)
		return
	}

	// Once shutdown has started, reject new issue tasks with 503 before marking
	// dedup so a rejected task never leaves a stale inFlight entry (and a
	// concurrent duplicate webhook is not handed a misleading 202).
	if o.draining.Load() {
		slog.Info("rejecting issue task: orchestrator shutting down", "key", key)
		http.Error(w, "orchestrator shutting down", http.StatusServiceUnavailable)
		return
	}

	if !o.store.try(key) {
		slog.Info("issue already being processed", "key", key)
		w.WriteHeader(http.StatusAccepted)
		return
	}

	slog.Info("queuing issue", "owner", owner, "repo", repo, "number", index, "title", payload.Issue.Title)
	busy := o.activeWorkers.Load() >= int64(o.cfg.MaxConcurrentTasks) || len(o.taskQueue) > 0
	t := task{
		key:           key,
		owner:         owner,
		repo:          repo,
		index:         index,
		title:         payload.Issue.Title,
		body:          payload.Issue.Body,
		skipArchitect: hasSimple || hasSimpleAuto || hasRevise,
		autoMerge:     hasAuto || hasSimpleAuto,
		isRevision:    hasRevise,
	}
	select {
	case o.taskQueue <- t:
	default:
		// Queue is full: release dedup so the task can be retried later and
		// signal backpressure with 503.
		o.store.release(key)
		http.Error(w, "queue full", http.StatusServiceUnavailable)
		return
	}
	if busy {
		go o.notifyQueued(owner, repo, index) // best-effort; recover-guarded
	}
	w.WriteHeader(http.StatusAccepted)
}

// runWorker pulls tasks from the queue until shutdown. A task that is already
// running when shutdown lands runs to completion (no context cancellation);
// once ctx is done the worker stops taking new tasks. The channel is never
// closed, so the worker exits via ctx.Done(). The worker owns its slot
// accounting (activeWorkers) so that overriding processTask never desynchronizes
// the busy signal used by the webhook.
func (o *orchestrator) runWorker(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		default:
		}
		select {
		case t := <-o.taskQueue:
			// ctx may have been cancelled between the outer guard and this
			// receive; drop the task instead of starting it post-signal.
			// Release its dedup key so a later webhook can pick it up, and let
			// the ctx.Done() branch below exit the worker on the next iteration.
			if ctx.Err() != nil {
				o.store.release(t.key)
				slog.Info("dropped task after shutdown signal", "key", t.key)
				continue
			}
			// A human may have paused this task while it was still queued: drop
			// it without starting the pipeline. runTask re-checks the marker
			// after registering its cancel function to close the start race.
			if o.takePaused(t.key) {
				o.store.release(t.key)
				slog.Info("dropped paused task", "key", t.key)
				continue
			}
			o.activeWorkers.Add(1)
			o.beginSession(t)
			var outcome taskOutcome
			func() {
				defer func() {
					// Decrement first so finishTask's idle check (activeWorkers == 0
					// && queue empty) sees this worker gone; see finishTask for the
					// concurrent-finish reasoning.
					o.activeWorkers.Add(-1)
					o.finishTask(outcome)
				}()
				outcome = o.processTask(t)
			}()
		case <-ctx.Done():
			return
		}
	}
}

// runTask processes a single dequeued task: it accounts for the task in the
// active-tasks gauge, releases its dedup key on completion, recovers from
// panics, and runs the issue pipeline. The worker slot accounting
// (activeWorkers) lives in runWorker, which wraps this call. runTask runs to
// completion even if shutdown arrives mid-task. It returns the task's outcome
// for the idle-notification session summary; a recovered panic counts as failed.
func (o *orchestrator) runTask(t task) (outcome taskOutcome) {
	key := t.key
	slog.Info("processing issue", "owner", t.owner, "repo", t.repo, "number", t.index, "title", t.title)
	activeTasks.Inc()
	defer activeTasks.Dec()
	defer o.store.release(key)
	defer func() {
		if rec := recover(); rec != nil {
			outcome = outcomeFailed
			err := fmt.Errorf("panic: %v", rec)
			slog.Error("recovered panic in pipeline", "key", key, "error", err)
			if client, cerr := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken(o.cfg.GiteaToken)); cerr == nil {
				failIssue(context.Background(), client, o.cfg, t.owner, t.repo, t.index, err)
			}
		}
	}()

	// A cancellable context lets the webhook abort this task when a human adds
	// the ai-paused label (see abortTask): cancellation unwinds processIssue
	// with context.Canceled instead of running the pipeline to completion.
	taskCtx, cancel := context.WithCancel(context.Background())
	o.setCancel(key, cancel)
	defer o.delCancel(key)
	defer cancel()
	// A pause marker may have been set while this task was queued or between
	// the worker's check and setCancel. Now that both the marker and the cancel
	// function are visible, honour it instead of starting the pipeline.
	if o.takePaused(key) {
		cancel()
		slog.Info("task paused before start, preserving workspace", "key", key)
		if client, cerr := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken(o.cfg.GiteaToken)); cerr == nil {
			pauseIssue(context.Background(), client, o.cfg, t.owner, t.repo, t.index)
		}
		return outcomeNone
	}
	defer o.clearPaused(key)

	res, err := o.processIssue(taskCtx, t)
	if err != nil {
		if errors.Is(err, context.Canceled) {
			// Human pause: keep the workspace and branch on disk and mark the
			// issue paused; a later ai-ready resumes it. Not a failure.
			slog.Info("task paused, preserving workspace", "key", key)
			if client, cerr := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken(o.cfg.GiteaToken)); cerr == nil {
				pauseIssue(context.Background(), client, o.cfg, t.owner, t.repo, t.index)
			}
			return outcomeNone
		}
		slog.Error("pipeline failed", "key", key, "error", err)
		// Best-effort cleanup so a regular error (clone/push/Gitea failure)
		// does not leave the issue stuck in ai-in-progress forever.
		if client, cerr := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken(o.cfg.GiteaToken)); cerr == nil {
			failIssue(context.Background(), client, o.cfg, t.owner, t.repo, t.index, err)
		}
		return outcomeFailed
	}
	return res
}

// notifyQueued posts a best-effort comment telling the issue author the task is
// queued and will start after the current one finishes. It runs in its own
// goroutine and recovers from panics so it can never fail the webhook ack.
// giteaNotifyClient returns a Gitea client with a bounded HTTP client. The SDK's
// default client has no timeout and probes /api/v1/version before every call, so
// on the shutdown notification path a blackholed Gitea would otherwise block
// indefinitely.
func giteaNotifyClient(o *orchestrator) (*codegitea.Client, error) {
	return codegitea.NewClient(o.cfg.GiteaURL,
		codegitea.SetToken(o.cfg.GiteaToken),
		codegitea.SetHTTPClient(&http.Client{Timeout: 5 * time.Second}))
}

func (o *orchestrator) notifyQueued(owner, repo string, index int64) {
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("recovered panic in notifyQueued", "owner", owner, "repo", repo, "issue", index, "error", fmt.Errorf("panic: %v", rec))
		}
	}()
	client, err := giteaNotifyClient(o)
	if err != nil {
		slog.Warn("notifyQueued: create gitea client", "error", err)
		return
	}
	commentIssue(client, owner, repo, index, "📋 Задача добавлена в очередь AI-фабрики и начнётся автоматически после завершения текущей.")
}

// dropQueuedTasks releases the dedup keys for any tasks still waiting in the
// queue at shutdown and posts a best-effort comment on each so the author knows
// the task was dropped. It drains the queue non-blockingly and posts each
// comment in its own goroutine tracked by wg, so the whole set of notifications
// is bounded by the caller's deadline rather than by Gitea's latency.
func (o *orchestrator) dropQueuedTasks(wg *sync.WaitGroup) {
	for {
		select {
		case t := <-o.taskQueue:
			o.store.release(t.key)
			slog.Info("dropped queued task at shutdown", "key", t.key, "owner", t.owner, "repo", t.repo, "number", t.index)
			wg.Go(func() { o.notifyDropped(t.owner, t.repo, t.index) })
		default:
			return
		}
	}
}

// notifyDropped posts a best-effort comment telling the issue author the task
// was dropped because the orchestrator shut down before it started.
func (o *orchestrator) notifyDropped(owner, repo string, index int64) {
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("recovered panic in notifyDropped", "owner", owner, "repo", repo, "issue", index, "error", fmt.Errorf("panic: %v", rec))
		}
	}()
	client, err := giteaNotifyClient(o)
	if err != nil {
		slog.Warn("notifyDropped: create gitea client", "error", err)
		return
	}
	commentIssue(client, owner, repo, index, "⏹️ Оркестратор остановлен до начала задачи; задача снята с очереди. Снимите и заново поставьте лейбл ai-ready, ai-simple, ai-auto или ai-simple-auto для перезапуска.")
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
// architect/reviewer, RTX hosts scout, the coder ladder and the fallback.
// Unknown roles map to themselves.
func nodeForRole(role string) string {
	switch role {
	case defaultArchitectAgent, defaultReviewerAgent:
		return nodeMac
	case defaultScoutAgent, defaultCoderAgent, coderAgentMid, coderAgentHeavy, defaultFallbackAgent:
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
	n.o.notifyNodeSwitch(n.owner, n.repo, n.index, n.title, "", "этап агентов завершён", "")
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

// prHasLabel reports whether a PR carries the named label.
func prHasLabel(labels []*codegitea.Label, name string) bool {
	for _, l := range labels {
		if l != nil && l.Name == name {
			return true
		}
	}
	return false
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
// lookup only means review requests are attempted and may warn.
func resolveBotUser(cfg config) string {
	if cfg.GiteaToken == "" || strings.Contains(cfg.GiteaToken, "<GITEA_API_TOKEN>") {
		return ""
	}
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, strings.TrimRight(cfg.GiteaURL, "/")+"/api/v1/user", nil)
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

// selectCoderAgent maps a coder iteration onto the escalation ladder: the first
// attempt uses the base coder, a second iteration escalates to coder-mid and
// further retries to coder-heavy. The names are OpenCode agent roles, not
// concrete models, so the ladder stays valid when models change.
func selectCoderAgent(iteration int) string {
	switch {
	case iteration <= 1:
		return defaultCoderAgent
	case iteration == 2:
		return coderAgentMid
	default:
		return coderAgentHeavy
	}
}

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

	outcomeRecorded := false
	defer func() {
		// A cancelled context means a human paused the task via ai-paused: it is
		// not a failure and must not be counted as one.
		if !outcomeRecorded && ctx.Err() == nil {
			tasksTotal.WithLabelValues(repo, "failed").Inc()
		}
	}()

	client, err := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken(o.cfg.GiteaToken))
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
	var designPlan, scoutContext, coderReport, reviewerOutput, feedback string

	// ai-revise: resolve the open PR (the webhook may carry only the issue
	// number), collect the human's review comments and seed them as the coder's
	// initial feedback before entering the iteration loop. The branch already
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
		humanFeedback, n := o.collectHumanFeedback(client, owner, repo, index, prIndex)
		if strings.TrimSpace(humanFeedback) != "" {
			feedback = "[human-review]\n" + humanFeedback + "\n"
		}
		commentIssue(client, owner, repo, index, fmt.Sprintf("🔁 Доработка по метке ai-revise: подхвачено %d замечаний/ревью человека (PR #%d). Запускаю кодера.", n, prIndex))
	}

	if _, _, err := client.CreateIssueComment(owner, repo, index, codegitea.CreateIssueCommentOption{
		Body: fmt.Sprintf("🤖 Оркестратор начал работу над задачей #%d", index),
	}); err != nil {
		slog.Warn("start comment failed", "error", err)
	}

	// 2. Prepare the workspace.
	ws, err := prepareWorkspace(ctx, o.cfg, owner, repo, index)
	if err != nil {
		return outcomeNone, fmt.Errorf("prepare workspace: %w", err)
	}
	slog.Info("workspace ready", "dir", ws)

	// Repository conventions (CONVENTIONS.md / ARCHITECTURE.md) are read once
	// and injected into every agent brief inside the KV-cacheable prefix.
	conventions := loadRepoConventions(ws)

	// 3. Re-index the repository — skipped when origin/main is unchanged since
	// the last successful index (see indexWorkspaceIfNeeded).
	o.indexWorkspaceIfNeeded(ctx, owner, repo, ws)

	// Capture the tree the task branch starts from (origin/main as of
	// prepareWorkspace) so a later no-diff iteration can tell "the task has no
	// changes at all" from "this iteration made no progress on a branch that
	// already carries changes from earlier iterations".
	initialTree, err := runGit(ctx, o.cfg.GiteaToken, ws, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return outcomeNone, fmt.Errorf("git rev-parse HEAD^{tree} (task start): %w", err)
	}

	// 4. + 5. Scout, architect, then the coder/reviewer loop.
	// Node-switch notifications: track which node (Mac/RTX) the pipeline runs
	// on and push Telegram only on actual transitions; finish announces that
	// both nodes are free when the task leaves the agent stages.
	nt := &nodeTracker{o: o, owner: owner, repo: repo, index: index, title: title}
	defer nt.finish()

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
				nt.moveTo(nodeRTX, "scout", nodeMac)
				scoutBrief := buildScoutBrief(index, title, body, repo, conventions)
				start := time.Now()
				scoutOut, scoutErr := runWithHeartbeat(ctx, client, owner, repo, index, iteration, "скаут", func() (string, error) {
					return o.runAgent(ctx, ws, o.cfg.ScoutAgent, o.cfg.FallbackAgent, scoutBrief, nt.fallbackSwitch)
				})
				stageDuration.WithLabelValues("scout").Observe(time.Since(start).Seconds())
				if scoutErr != nil {
					if ctx.Err() != nil {
						return outcomeNone, ctx.Err()
					}
					slog.Error("scout stage failed", "iteration", iteration, "error", scoutErr)
					return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index, o.agentStageFailure("скаут", scoutErr))
				}
				scoutContext = scoutOut
				slog.Info("scout done", "iteration", iteration, "chars", len(scoutContext))
				commentIssue(client, owner, repo, index, "🔎 Скаут собрал контекст. Запускаю архитектора.")

				commentIssue(client, owner, repo, index, "🏗️ Архитектор анализирует задачу.")
				nt.moveTo(nodeMac, "architect", nodeRTX)
				brief := buildArchitectBrief(index, title, body, repo, scoutContext, conventions)
				start = time.Now()
				out, err := runWithHeartbeat(ctx, client, owner, repo, index, iteration, "архитектор", func() (string, error) {
					return o.runAgent(ctx, ws, o.cfg.ArchitectAgent, o.cfg.FallbackAgent, brief, nt.fallbackSwitch)
				})
				stageDuration.WithLabelValues("architect").Observe(time.Since(start).Seconds())
				if err != nil {
					if ctx.Err() != nil {
						return outcomeNone, ctx.Err()
					}
					slog.Error("architect stage failed", "iteration", iteration, "error", err)
					return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index, o.agentStageFailure("архитектор", err))
				}
				designPlan = out
				if len(designPlan) > architectWarnChars {
					slog.Warn("architect design exceeds budget", "chars", len(designPlan), "budget", architectWarnChars)
				}
				slog.Info("architect done", "iteration", iteration, "chars", len(out))
				commentIssue(client, owner, repo, index, "🏗️ Архитектор закончил.")
			}
		}

		coderAgent := selectCoderAgent(iteration)
		coderBrief := buildCoderBrief(index, title, body, designPlan, feedback, conventions, coderAgent)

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
		nt.moveTo(nodeRTX, fmt.Sprintf("coder (%s, итер. %d)", coderAgent, iteration), nodeMac)
		start := time.Now()
		out, err := runWithHeartbeat(ctx, client, owner, repo, index, iteration, "кодер", func() (string, error) {
			return o.runAgent(ctx, ws, coderAgent, o.cfg.FallbackAgent, coderBrief, nt.fallbackSwitch)
		})
		stageDuration.WithLabelValues("coder").Observe(time.Since(start).Seconds())
		if err != nil {
			if ctx.Err() != nil {
				return outcomeNone, ctx.Err()
			}
			slog.Error("coder stage failed", "iteration", iteration, "error", err)
			return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index, o.agentStageFailure("кодер", err))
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
		gateFeedback, passed := runFastGate(ctx, ws)
		if !passed {
			slog.Warn("fast gate failed, skipping push and CI", "iteration", iteration)
			if iteration >= o.cfg.MaxReviewLoops {
				return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index,
					"исчерпаны попытки: код не прошёл локальную проверку gofmt/go vet")
			}
			commentIssue(client, owner, repo, index, fmt.Sprintf(
				"⚡ Локальная проверка (gofmt / go vet) не пройдена — пропускаю CI и возвращаю кодеру (итерация %d).", iteration))
			feedback += "\n[fast-gate]\n" + gateFeedback + "\n"
			continue
		}

		if _, err := runGit(ctx, o.cfg.GiteaToken, ws, "push", "--force-with-lease", "-u", "origin", branch); err != nil {
			return outcomeNone, fmt.Errorf("git push: %w", err)
		}

		// 6. Wait for CI.
		commentIssue(client, owner, repo, index, fmt.Sprintf("💻 Кодер закончил (итерация %d). Запускаю CI.", iteration))
		start = time.Now()
		ciFeedback, outcome, cerr := pollCI(ctx, client, owner, repo, headSHA, o.cfg.CITimeout)
		stageDuration.WithLabelValues("ci").Observe(time.Since(start).Seconds())
		if cerr != nil {
			slog.Warn("CI polling failed, skipping CI", "error", cerr)
			ciRuns.WithLabelValues(repo, "skipped").Inc()
		}
		switch outcome {
		case "failure":
			slog.Warn("CI failed, returning to coder", "iteration", iteration, "feedback", ciFeedback)
			ciRuns.WithLabelValues(repo, "failure").Inc()
			commentIssue(client, owner, repo, index, fmt.Sprintf("⚠️ CI не прошёл. Возвращаюсь к кодеру (итерация %d).", iteration))
			feedback += ciFeedback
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

		// Reviewer: hand it the issue context and a pre-collected diff so it can
		// judge immediately instead of exploring the repository itself.
		diffCtx := collectReviewDiff(ctx, o.cfg.GiteaToken, ws)
		revBrief := buildReviewerBrief(index, title, body, diffCtx, conventions, iteration)
		// Post the stage transition unconditionally: CI may be absent, timed out
		// or have failed to poll, and without this comment the task looks stalled
		// until the reviewer's first heartbeat or verdict.
		commentIssue(client, owner, repo, index, fmt.Sprintf("🔍 Запускаю ревьюера (итерация %d).", iteration))
		nt.moveTo(nodeMac, fmt.Sprintf("reviewer (итер. %d)", iteration), nodeRTX)
		start = time.Now()
		revOut, revErr := runWithHeartbeat(ctx, client, owner, repo, index, iteration, "ревьюер", func() (string, error) {
			return o.runAgent(ctx, ws, o.cfg.ReviewerAgent, o.cfg.FallbackAgent, revBrief, nt.fallbackSwitch)
		})
		stageDuration.WithLabelValues("reviewer").Observe(time.Since(start).Seconds())
		if revErr != nil {
			if ctx.Err() != nil {
				return outcomeNone, ctx.Err()
			}
			slog.Error("reviewer stage failed", "iteration", iteration, "error", revErr)
			return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index, o.agentStageFailure("ревьюер", revErr))
		}
		reviewerOutput = revOut
		v := parseVerdict(revOut)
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
					feedback += fmt.Sprintf("[ci-gate] CI упал после одобрения ревьюера:\n%s\n", gateFeedback)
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

			// Auto-rebase onto fresh origin/main before auto-merge: main may have
			// moved while the agents worked, and merging a stale branch would fail
			// (or silently regress). On conflict the task goes back to the coder
			// with the markers left in the working tree; a fast-gate or CI failure
			// after the rebase also returns to the coder. Only when the loop budget
			// is exhausted does it fall through to finalize with autoMerge=false
			// (ready-for-human). A sync error never kills the task: finalize's
			// merge fallback hands the PR to a human if the merge cannot proceed.
			if autoMerge {
				rebased, conflictFiles, serr := syncBranchWithMain(ctx, o.cfg.GiteaToken, ws, branch)
				if serr != nil {
					slog.Warn("sync with origin/main failed; proceeding to finalize", "branch", branch, "error", serr)
				}
				switch {
				case len(conflictFiles) > 0:
					if iteration >= o.cfg.MaxReviewLoops {
						slog.Warn("conflict with origin/main unresolved at the last iteration; handing PR to human review",
							"iteration", iteration, "files", conflictFiles)
						commentIssue(client, owner, repo, index, fmt.Sprintf(
							"⚠️ Ветка main обновилась, конфликт в файлах (%s) не разрешён — итерации исчерпаны. Передаю PR на ручное ревью.",
							strings.Join(conflictFiles, ", ")))
						autoMerge = false
					} else {
						// Merge origin/main into the branch WITHOUT committing so the
						// standard conflict markers land in the working tree for the
						// coder. A conflict error here is expected: never abort — the
						// markers must survive into the next iteration.
						if _, merr := runGit(ctx, o.cfg.GiteaToken, ws, "merge", "--no-commit", "--no-ff", "origin/main"); merr != nil {
							slog.Warn("git merge origin/main left conflicts in the working tree (expected)", "error", merr)
						}
						commentIssue(client, owner, repo, index, fmt.Sprintf(
							"⚠️ Ветка main обновилась, возник конфликт в файлах (%s). Возвращаю кодеру для разрешения конфликта (итерация %d).",
							strings.Join(conflictFiles, ", "), iteration+1))
						feedback += fmt.Sprintf("\n[rebase-conflict] Branch main was updated while this task was running, causing merge conflicts in:\n- %s\nResolve all conflict markers (<<<<<<< / ======= / >>>>>>>) in the working tree while preserving both the main branch changes and this issue's implementation, then run go test and go vet.\n", strings.Join(conflictFiles, "\n- "))
						continue
					}
				case rebased:
					gateFeedback, passed := runFastGate(ctx, ws)
					if !passed {
						slog.Warn("fast gate failed after rebase onto origin/main", "iteration", iteration)
						if iteration >= o.cfg.MaxReviewLoops {
							autoMerge = false
						} else {
							commentIssue(client, owner, repo, index, fmt.Sprintf(
								"⚡ Локальная проверка (gofmt / go vet) после ребейза на свежий main не пройдена — возвращаю кодеру (итерация %d).", iteration))
							feedback += "\n[fast-gate-after-rebase]\n" + gateFeedback + "\n"
							continue
						}
					}
					if autoMerge {
						if _, err := runGit(ctx, o.cfg.GiteaToken, ws, "push", "--force-with-lease", "-u", "origin", branch); err != nil {
							return outcomeNone, fmt.Errorf("git push after rebase: %w", err)
						}
						headSHA, err = runGit(ctx, o.cfg.GiteaToken, ws, "rev-parse", "HEAD")
						if err != nil {
							return outcomeNone, fmt.Errorf("git rev-parse HEAD (after rebase): %w", err)
						}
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
									feedback += rebaseFb
									continue
								}
							}
						}
					}
				}
			}

			merged, ferr := o.finalize(ctx, client, owner, repo, index, branch, title, body, designPlan, coderReport, reviewerOutput, autoMerge, isRevision, prIndex)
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
			feedback += fmt.Sprintf("[reviewer] %s\n", revOut)
		}
	}

	// Should be unreachable; the loop handles exhaustion above.
	return outcomeFailed, markFailed(ctx, client, o.cfg, owner, repo, index, "исчерпано количество итераций ревью")
}

// finalize creates or updates the pull request and either tags it and the issue
// with ready-for-human for human review (autoMerge == false) or merges it straight
// into main after CI and reviewer approval (autoMerge == true). A failed
// auto-merge (e.g. a conflict that appeared on main while the agents worked)
// falls back to the human-review path instead of failing the task. Revision tasks
// (prIndex > 0) update the existing PR's description instead of creating a
// duplicate; when prIndex is unknown an open PR for the branch is looked up first
// so a stray creation can never hit a 409 conflict. It reports whether the PR was
// merged into main, for the idle-notification session summary.
func (o *orchestrator) finalize(ctx context.Context, client *codegitea.Client, owner, repo string, index int64, branch, title, body string, designPlan, coderReport, reviewerOutput string, autoMerge bool, isRevision bool, prIndex int64) (autoMerged bool, err error) {
	prBody := buildPRBody(index, title, body, designPlan, coderReport, reviewerOutput)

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
			Title: fmt.Sprintf("feat: %s (#%d)", title, index),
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
			Title:                  fmt.Sprintf("feat: %s (#%d)", title, index),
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

	// The task is done: drop the workspace. Best-effort — a missing directory is
	// not an error.
	removeWorkspace(o.cfg, repo, index)

	slog.Info("pipeline complete", "owner", owner, "repo", repo, "issue", index, "pr", prIndex)
	return false, nil
}

// ---- pull_request cleanup ----

// pushPayload is the subset of the Gitea "push" event we care about: the push
// ref and the repository owner/name.
type pushPayload struct {
	Ref        string `json:"ref"`
	Repository struct {
		Name  string `json:"name"`
		Owner struct {
			Login    string `json:"login"`
			Username string `json:"username"`
			Name     string `json:"name"`
		} `json:"owner"`
	} `json:"repository"`
}

// handlePush handles Gitea "push" webhooks. A push to the main branch triggers a
// background re-index of the repository (fresh clone to a temp dir). Pushes to
// other refs are ignored. Re-indexing is deduplicated per repo so a push that
// arrives while a re-index is already running is dropped (logged, 200).
func (o *orchestrator) handlePush(w http.ResponseWriter, body []byte) {
	var payload pushPayload
	if err := json.UnmarshalRead(bytes.NewReader(body), &payload); err != nil {
		slog.Warn("decode push payload", "error", err)
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}

	if payload.Ref != mainBranchRef {
		slog.Info("push ignored: not the main branch", "ref", payload.Ref)
		w.WriteHeader(http.StatusOK)
		return
	}

	owner := resolveOwner(payload.Repository.Owner.Login, payload.Repository.Owner.Username, payload.Repository.Owner.Name)
	repo := payload.Repository.Name
	if owner == "" || repo == "" {
		slog.Warn("push missing repository/owner", "owner", owner, "repo", repo)
		http.Error(w, "missing repository", http.StatusBadRequest)
		return
	}

	// First push from a repo created after daemon start: sync its labels once.
	o.ensureRepoLabelsOnce(owner, repo)

	if o.draining.Load() {
		slog.Info("rejecting re-index: orchestrator shutting down", "owner", owner, "repo", repo)
		http.Error(w, "orchestrator shutting down", http.StatusServiceUnavailable)
		return
	}

	key := "reindex:" + owner + "/" + repo
	if !o.store.try(key) {
		slog.Info("re-index already running", "owner", owner, "repo", repo)
		w.WriteHeader(http.StatusOK)
		return
	}

	slog.Info("push triggered re-index", "owner", owner, "repo", repo, "ref", payload.Ref)
	w.WriteHeader(http.StatusAccepted)
	// Track the re-index so shutdown can wait for it (and its cancelable
	// context kills the git/indexer child processes instead of orphaning them).
	o.reindexWg.Go(func() {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("recovered panic in push re-index", "owner", owner, "repo", repo, "error", fmt.Errorf("panic: %v", rec))
			}
		}()
		defer o.store.release(key)
		o.reindexFn(o.reindexCtx, owner, repo)
	})
}

// handlePullRequest handles Gitea "pull_request" webhooks. It parses and classifies
// the event synchronously (returning the appropriate HTTP status), then performs
// the asynchronous cleanup in a goroutine so the webhook ack is prompt. Closed-PR
// events never touch the issues pipeline; the only exception is "label_updated"
// carrying ai-revise, which queues a revision task back to the coder (see
// handlePRLabelUpdated).
func (o *orchestrator) handlePullRequest(w http.ResponseWriter, body []byte) {
	var payload pullRequestPayload
	if err := json.UnmarshalRead(bytes.NewReader(body), &payload); err != nil {
		slog.Warn("decode pull_request payload", "error", err)
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}

	repo := payload.Repository.Name
	owner := resolveOwner(payload.Repository.Owner.Login, payload.Repository.Owner.Username, payload.Repository.Owner.Name)

	// First PR event from a repo created after daemon start: sync its labels once.
	o.ensureRepoLabelsOnce(owner, repo)

	if payload.Action == "label_updated" {
		o.handlePRLabelUpdated(w, payload, owner, repo)
		return
	}

	index, ok, err := prWebhookClassify(payload.Action, payload.PullRequest.Head.Ref)
	if err != nil {
		slog.Warn("pull_request ignored: malformed ai branch", "ref", payload.PullRequest.Head.Ref, "error", err)
		w.WriteHeader(http.StatusOK)
		return
	}
	if !ok {
		slog.Info("pull_request ignored: not a closed ai task", "action", payload.Action, "ref", payload.PullRequest.Head.Ref)
		w.WriteHeader(http.StatusOK)
		return
	}
	if owner == "" || repo == "" {
		slog.Warn("pull_request missing repository/owner", "owner", owner, "repo", repo)
		http.Error(w, "missing repository", http.StatusBadRequest)
		return
	}

	slog.Info("pull_request closed: cleaning up ai task", "owner", owner, "repo", repo, "issue", index, "branch", payload.PullRequest.Head.Ref, "merged", payload.PullRequest.Merged)
	w.WriteHeader(http.StatusAccepted)

	// Track the cleanup so shutdown can wait for it and cancel its context
	// (killing any git/indexer child processes instead of orphaning them).
	o.reindexWg.Go(func() {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("recovered panic in pull_request cleanup", "owner", owner, "repo", repo, "issue", index, "error", fmt.Errorf("panic: %v", rec))
			}
		}()
		o.cleanupClosedPR(o.reindexCtx, owner, repo, index, payload.PullRequest.Head.Ref, payload.PullRequest.Merged)
	})
}

// handlePRLabelUpdated queues a revision task when the ai-revise label lands on
// an open ai/issue-N pull request: a human left review comments and wants the PR
// sent back to the coder. The task keeps the existing branch (index parsed from
// the head ref), carries the PR number for finalize, skips scout/architect and
// auto-merges when ai-auto/ai-simple-auto sits on the PR alongside ai-revise.
// Everything else is acknowledged with 200 and ignored.
func (o *orchestrator) handlePRLabelUpdated(w http.ResponseWriter, payload pullRequestPayload, owner, repo string) {
	issueIndex, ok, perr := parseAiIssueBranch(payload.PullRequest.Head.Ref)
	if perr != nil || !ok {
		slog.Info("pull_request label webhook ignored: not an ai task branch", "ref", payload.PullRequest.Head.Ref, "error", perr)
		w.WriteHeader(http.StatusOK)
		return
	}

	hasRevise, hasInProgress := false, false
	hasAuto, hasSimpleAuto := false, false
	for _, l := range payload.PullRequest.Labels {
		switch l.Name {
		case labelAIRevise:
			hasRevise = true
		case labelAIInProgress:
			hasInProgress = true
		case labelAIAuto:
			hasAuto = true
		case labelAISimpleAuto:
			hasSimpleAuto = true
		}
	}
	if !hasRevise || hasInProgress {
		slog.Info("pull_request label webhook ignored: ai-revise not set (or PR in progress)", "pr", payload.PullRequest.Number, "ref", payload.PullRequest.Head.Ref)
		w.WriteHeader(http.StatusOK)
		return
	}
	// Only an open PR can be sent back for revision; a closed/merged one has
	// nothing to update. An empty state (payloads without it) is tolerated.
	if payload.PullRequest.State != "" && payload.PullRequest.State != "open" {
		slog.Info("pull_request label webhook ignored: PR not open", "pr", payload.PullRequest.Number, "state", payload.PullRequest.State)
		w.WriteHeader(http.StatusOK)
		return
	}

	if owner == "" || repo == "" {
		slog.Warn("pull_request missing repository/owner", "owner", owner, "repo", repo)
		http.Error(w, "missing repository", http.StatusBadRequest)
		return
	}

	key := fmt.Sprintf("%s/%s#%d", owner, repo, issueIndex)
	if o.draining.Load() {
		slog.Info("rejecting revision task: orchestrator shutting down", "key", key)
		http.Error(w, "orchestrator shutting down", http.StatusServiceUnavailable)
		return
	}
	if !o.store.try(key) {
		slog.Info("revision already being processed", "key", key)
		w.WriteHeader(http.StatusAccepted)
		return
	}

	t := task{
		key:           key,
		owner:         owner,
		repo:          repo,
		index:         issueIndex,
		skipArchitect: true,
		isRevision:    true,
		autoMerge:     hasAuto || hasSimpleAuto,
		prIndex:       int64(payload.PullRequest.Number),
	}
	select {
	case o.taskQueue <- t:
	default:
		// Queue is full: release dedup so the task can be retried later and
		// signal backpressure with 503.
		o.store.release(key)
		http.Error(w, "queue full", http.StatusServiceUnavailable)
		return
	}
	slog.Info("queuing revision", "owner", owner, "repo", repo, "issue", issueIndex, "pr", payload.PullRequest.Number)
	w.WriteHeader(http.StatusAccepted)
}

// cleanupClosedPR removes the workspace and remote branch for a closed ai task
// branch, and re-indexes main when the branch was merged.
func (o *orchestrator) cleanupClosedPR(ctx context.Context, owner, repo string, index int64, headRef string, merged bool) {
	// 1. Remove the local workspace directory (best-effort; missing is fine).
	removeWorkspace(o.cfg, repo, index)

	// 2. Delete the remote ai branch, tolerating an already-gone (404) branch.
	client, err := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken(o.cfg.GiteaToken))
	if err != nil {
		slog.Warn("pull_request: create gitea client", "error", err)
	} else {
		ok, resp, derr := client.DeleteRepoBranch(owner, repo, headRef)
		switch {
		case derr != nil:
			slog.Warn("pull_request: delete remote branch failed", "owner", owner, "repo", repo, "branch", headRef, "error", derr)
		case ok:
			slog.Info("pull_request: remote branch deleted", "owner", owner, "repo", repo, "branch", headRef)
		case resp != nil && resp.StatusCode == http.StatusNotFound:
			slog.Info("pull_request: remote branch already gone", "owner", owner, "repo", repo, "branch", headRef)
		default:
			slog.Warn("pull_request: delete remote branch failed", "owner", owner, "repo", repo, "branch", headRef, "status", resp.StatusCode)
		}
	}

	// 3. A merged PR means main changed: re-index it so the vector index stays
	// current with the latest code. Deduplicated per repo so a push-triggered
	// re-index and this merge-triggered one never run concurrently.
	if merged {
		key := "reindex:" + owner + "/" + repo
		if !o.store.try(key) {
			slog.Info("re-index already running, skipping merge re-index", "owner", owner, "repo", repo)
			return
		}
		defer o.store.release(key)
		o.reindexFn(ctx, owner, repo)
	}
}

// reindexMain clones main into a temp dir, indexes it, and removes the temp dir.
// The clone reuses the same authenticated-URL pattern as prepareWorkspace.
func (o *orchestrator) reindexMain(ctx context.Context, owner, repo string) {
	// If shutdown already cancelled the context, skip work and log so the
	// cancellation is visible rather than surfacing as a confusing clone error.
	if ctx.Err() != nil {
		slog.Info("re-index skipped: shutdown in progress", "owner", owner, "repo", repo)
		return
	}
	// MkdirTemp yields a unique directory so two merges of the same repo within
	// one second cannot collide on a destination path.
	tmpDir, err := os.MkdirTemp("", "reindex-"+repo+"-")
	if err != nil {
		slog.Error("re-index: create temp dir", "repo", repo, "error", err)
		return
	}
	defer os.RemoveAll(tmpDir)

	slog.Info("re-indexing main after merge", "repo", repo, "dir", tmpDir)

	ctx, cancel := context.WithTimeout(ctx, reindexTimeout)
	defer cancel()

	cloneURL, err := cloneRepoURL(o.cfg, owner, repo)
	if err != nil {
		slog.Error("re-index: build clone url", "repo", repo, "error", err)
		return
	}
	// tmpDir already exists (MkdirTemp created it), so clone into ".".
	if _, err := runGit(ctx, o.cfg.GiteaToken, tmpDir, "clone", cloneURL, "."); err != nil {
		slog.Error("re-index: clone failed", "repo", repo, "error", err)
		return
	}
	// Ensure main is checked out even if the repository's default branch differs.
	if _, err := runGit(ctx, o.cfg.GiteaToken, tmpDir, "checkout", "-B", "main", "origin/main"); err != nil {
		slog.Warn("re-index: checkout main (continuing with default branch)", "repo", repo, "error", err)
	}
	headSHA, _ := runGit(ctx, o.cfg.GiteaToken, tmpDir, "rev-parse", "HEAD")
	if err := runIndexer(ctx, o.cfg.IndexerBin, repo, tmpDir); err != nil {
		slog.Error("re-index: indexer failed", "repo", repo, "error", err)
		return
	}
	// Record the indexed SHA so the next task on this repo skips a duplicate
	// index run at pipeline start (see indexWorkspaceIfNeeded).
	if headSHA != "" {
		o.setLastIndexedSHA(owner, repo, headSHA)
	}
	slog.Info("re-index complete", "repo", repo)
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
	start := time.Now()
	err := runIndexer(ctx, o.cfg.IndexerBin, repo, ws)
	stageDuration.WithLabelValues("indexer").Observe(time.Since(start).Seconds())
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

// prWebhookClassify decides whether a pull_request webhook should trigger
// ai-pipeline cleanup. It returns ok=false for events that must be ignored (not
// "closed", not an ai/issue- branch, or a malformed number) and ok=true with the
// parsed issue number otherwise. A malformed number is reported via err.
func prWebhookClassify(action, headRef string) (index int64, ok bool, err error) {
	if action != "closed" {
		return 0, false, nil
	}
	n, found, perr := parseAiIssueBranch(headRef)
	if perr != nil {
		return 0, false, perr
	}
	if !found {
		return 0, false, nil
	}
	return n, true, nil
}

// parseAiIssueBranch extracts the issue number from an ai pipeline branch
// reference such as "ai/issue-42". It returns ok=false for non-ai branches and
// err != nil for a branch with a non-numeric suffix.
func parseAiIssueBranch(headRef string) (index int64, ok bool, err error) {
	numStr, found := strings.CutPrefix(headRef, "ai/issue-")
	if !found {
		return 0, false, nil
	}
	n, aerr := strconv.Atoi(numStr)
	if aerr != nil {
		return 0, false, fmt.Errorf("parse issue number from %q: %w", headRef, aerr)
	}
	return int64(n), true, nil
}

// findOpenPullRequest returns the index of the open pull request whose head ref
// is branch, or 0 when none exists. A list failure is returned as an error so
// callers can decide between failing and proceeding.
func findOpenPullRequest(client *codegitea.Client, owner, repo, branch string) (int64, error) {
	prs, _, err := client.ListRepoPullRequests(owner, repo, codegitea.ListPullRequestsOptions{State: codegitea.StateOpen})
	if err != nil {
		return 0, fmt.Errorf("list open pull requests: %w", err)
	}
	for _, pr := range prs {
		if pr != nil && pr.Head.Ref == branch {
			return pr.Index, nil
		}
	}
	return 0, nil
}

// ---- issue dependencies ----

// getOpenDependencies returns the numbers of the issue's blocker issues that are
// still open — the issues this issue depends on. A non-200 response or a decode
// failure is returned as an error; callers decide how to treat "cannot tell".
func getOpenDependencies(ctx context.Context, cfg config, owner, repo string, index int64) ([]int64, error) {
	url := fmt.Sprintf("%s/api/v1/repos/%s/%s/issues/%d/dependencies", strings.TrimRight(cfg.GiteaURL, "/"), owner, repo, index)
	ctx, cancel := context.WithTimeout(ctx, dependencyCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build dependencies request: %w", err)
	}
	req.Header.Set("Authorization", "token "+cfg.GiteaToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("get dependencies: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("get dependencies: unexpected status %d", resp.StatusCode)
	}
	var issues []struct {
		Number int64  `json:"number"`
		State  string `json:"state"`
	}
	if err := json.UnmarshalRead(resp.Body, &issues); err != nil {
		return nil, fmt.Errorf("decode dependencies: %w", err)
	}
	nums := make([]int64, 0, len(issues))
	for _, i := range issues {
		if i.State == "open" {
			nums = append(nums, i.Number)
		}
	}
	slices.Sort(nums)
	return nums, nil
}

// blockedIssue is an open issue carrying the ai-blocked label. The trigger
// labels it still carries are reported too: the dependency gate preserves the
// original trigger through the block cycle, so unblockDependents only needs to
// supply a trigger label when none survived.
type blockedIssue struct {
	number        int64
	hasReady      bool
	hasSimple     bool
	hasAuto       bool
	hasSimpleAuto bool
}

// listBlockedIssues returns the open issues in the repo carrying the ai-blocked
// label, with their surviving trigger labels. Gitea's server-side labels= filter
// proved unreliable (it ignores or misparses it), so the open-issue list is
// filtered client-side by label name; the issue list response carries each
// issue's labels.
func listBlockedIssues(ctx context.Context, cfg config, owner, repo string) ([]blockedIssue, error) {
	url := fmt.Sprintf("%s/api/v1/repos/%s/%s/issues?state=open&limit=50&type=issues", strings.TrimRight(cfg.GiteaURL, "/"), owner, repo)
	ctx, cancel := context.WithTimeout(ctx, dependencyCheckTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, fmt.Errorf("build list issues request: %w", err)
	}
	req.Header.Set("Authorization", "token "+cfg.GiteaToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("list issues: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("list issues: unexpected status %d", resp.StatusCode)
	}
	var issues []struct {
		Number int64 `json:"number"`
		Labels []struct {
			Name string `json:"name"`
		} `json:"labels"`
	}
	if err := json.UnmarshalRead(resp.Body, &issues); err != nil {
		return nil, fmt.Errorf("decode issues: %w", err)
	}
	out := make([]blockedIssue, 0, len(issues))
	for _, i := range issues {
		bi := blockedIssue{number: i.Number}
		isBlocked := false
		for _, l := range i.Labels {
			switch l.Name {
			case labelAIBlocked:
				isBlocked = true
			case labelAIReady:
				bi.hasReady = true
			case labelAISimple:
				bi.hasSimple = true
			case labelAIAuto:
				bi.hasAuto = true
			case labelAISimpleAuto:
				bi.hasSimpleAuto = true
			}
		}
		if isBlocked {
			out = append(out, bi)
		}
	}
	return out, nil
}

// formatIssueRefs renders issue numbers as "#12, #15" for comments.
func formatIssueRefs(nums []int64) string {
	parts := make([]string, 0, len(nums))
	for _, n := range nums {
		parts = append(parts, fmt.Sprintf("#%d", n))
	}
	return strings.Join(parts, ", ")
}

// unblockDependents re-queues every ai-blocked issue in the repo whose blockers
// are all closed now. Driven by the issues "closed" webhook; runs on reindexWg
// so shutdown waits for it and cancels its context on exit. Re-queueing happens
// by removing ai-blocked: the dependency gate preserved the issue's original
// trigger label (ai-ready, ai-simple, ai-auto or ai-simple-auto) while it was
// blocked, so the resulting label_updated webhook enqueues the task through the
// normal path with the original routing (and re-runs the dependency gate).
// Issues blocked before that preservation existed carry no trigger label; they
// get ai-ready as a fallback.
func (o *orchestrator) unblockDependents(ctx context.Context, owner, repo string) {
	blocked, err := listBlockedIssues(ctx, o.cfg, owner, repo)
	if err != nil {
		slog.Warn("unblock dependents: list ai-blocked issues", "owner", owner, "repo", repo, "error", err)
		return
	}
	if len(blocked) == 0 {
		return
	}
	client, err := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken(o.cfg.GiteaToken))
	if err != nil {
		slog.Warn("unblock dependents: create gitea client", "error", err)
		return
	}
	blockedID, _ := ensureLabel(ctx, client, owner, repo, labelAIBlocked, colorAIBlocked, descAIBlocked)
	readyID, _ := ensureLabel(ctx, client, owner, repo, labelAIReady, colorAIReady, descAIReady)
	for _, bi := range blocked {
		openDeps, derr := getOpenDependencies(ctx, o.cfg, owner, repo, bi.number)
		if derr != nil || len(openDeps) > 0 {
			continue // still blocked, or the check failed: leave the label alone
		}
		if blockedID > 0 {
			if err := removeIssueLabel(ctx, client, owner, repo, bi.number, blockedID); err != nil {
				slog.Warn("unblock dependents: remove ai-blocked", "issue", bi.number, "error", err)
			}
		}
		if !bi.hasReady && !bi.hasSimple && !bi.hasAuto && !bi.hasSimpleAuto && readyID > 0 {
			// Legacy blocked issue without a preserved trigger label: ai-ready
			// re-queues it through the normal webhook path. If any of the four
			// triggers survived (including ai-auto/ai-simple-auto), removing
			// ai-blocked alone fires label_updated and the task restarts with its
			// original routing and auto-merge.
			if err := addIssueLabel(ctx, client, owner, repo, bi.number, readyID); err != nil {
				slog.Warn("unblock dependents: add ai-ready", "issue", bi.number, "error", err)
			}
		}
		commentIssue(client, owner, repo, bi.number, "🔓 Все блокирующие задачи закрыты — ставлю задачу в очередь AI-фабрики.")
		slog.Info("unblocked dependent issue", "owner", owner, "repo", repo, "issue", bi.number)
	}
}

// ---- label helpers ----

func ensureLabel(ctx context.Context, client *codegitea.Client, owner, repo, name, color, desc string) (int64, error) {
	labels, _, err := client.ListRepoLabels(owner, repo, codegitea.ListLabelsOptions{})
	if err != nil {
		return 0, fmt.Errorf("list labels: %w", err)
	}
	for _, l := range labels {
		if l.Name == name {
			return l.ID, nil
		}
	}
	created, _, err := client.CreateLabel(owner, repo, codegitea.CreateLabelOption{Name: name, Color: color, Description: desc})
	if err != nil {
		// The label may have been created concurrently (e.g. 409 conflict):
		// list again and return the found ID rather than failing.
		labels, _, listErr := client.ListRepoLabels(owner, repo, codegitea.ListLabelsOptions{})
		if listErr == nil {
			for _, l := range labels {
				if l.Name == name {
					return l.ID, nil
				}
			}
		}
		return 0, fmt.Errorf("create label %s: %w", name, err)
	}
	return created.ID, nil
}

func addIssueLabel(ctx context.Context, client *codegitea.Client, owner, repo string, index, labelID int64) error {
	_, _, err := client.AddIssueLabels(owner, repo, index, codegitea.IssueLabelsOption{Labels: []int64{labelID}})
	return err
}

func removeIssueLabel(ctx context.Context, client *codegitea.Client, owner, repo string, index, labelID int64) error {
	_, err := client.DeleteIssueLabel(owner, repo, index, labelID)
	return err
}

// ensureRepoLabels ensures every pipeline label exists in owner/repo and
// returns a name -> ID map of the labels that resolved. Per-label failures are
// logged and skipped so one bad label never blocks the rest.
func (o *orchestrator) ensureRepoLabels(ctx context.Context, client *codegitea.Client, owner, repo string) map[string]int64 {
	labelIDs := make(map[string]int64, len(pipelineLabels))
	for _, l := range pipelineLabels {
		id, err := ensureLabel(ctx, client, owner, repo, l.name, l.color, l.desc)
		if err != nil {
			slog.Warn("ensure label", "label", l.name, "error", err)
			continue
		}
		labelIDs[l.name] = id
	}
	return labelIDs
}

// syncAllRepoLabels ensures the pipeline labels exist in every repo visible to
// the configured token. It runs at daemon start in a background goroutine and
// aborts promptly once ctx is cancelled (shutdown). Repos are listed with
// pagination so the sync never stops at the first page.
func (o *orchestrator) syncAllRepoLabels(ctx context.Context) {
	if o.cfg.GiteaToken == "" || strings.Contains(o.cfg.GiteaToken, "<GITEA_API_TOKEN>") {
		return
	}
	client, err := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken(o.cfg.GiteaToken))
	if err != nil {
		slog.Warn("startup label sync: create gitea client", "error", err)
		return
	}
	const pageSize = 50
	for page := 1; ; page++ {
		if ctx.Err() != nil {
			return
		}
		repos, _, err := client.ListMyRepos(codegitea.ListReposOptions{
			ListOptions: codegitea.ListOptions{Page: page, PageSize: pageSize},
		})
		if err != nil {
			slog.Warn("startup label sync: list repos", "error", err)
			return
		}
		for _, r := range repos {
			if ctx.Err() != nil {
				return
			}
			if r == nil || r.Owner == nil || r.Owner.UserName == "" || r.Name == "" {
				continue
			}
			o.ensureRepoLabels(ctx, client, r.Owner.UserName, r.Name)
			o.syncedRepos.Store(r.Owner.UserName+"/"+r.Name, true)
		}
		if len(repos) < pageSize {
			return
		}
	}
}

// ensureRepoLabelsOnce ensures the pipeline labels for owner/repo at most once
// per repo: the first webhook from a repo created after daemon start triggers
// the sync, later webhooks hit the cache and do nothing. The sync runs in a
// background goroutine tracked by reindexWg; if no label resolved (bad token,
// unreachable Gitea) the cache entry is dropped so the next webhook retries.
func (o *orchestrator) ensureRepoLabelsOnce(owner, repo string) {
	if owner == "" || repo == "" || o.draining.Load() {
		return
	}
	key := owner + "/" + repo
	if _, loaded := o.syncedRepos.LoadOrStore(key, true); loaded {
		return
	}
	ctx := o.reindexCtx
	if ctx == nil { // test orchestrators may be built without one
		ctx = context.Background()
	}
	o.reindexWg.Go(func() {
		defer func() {
			if rec := recover(); rec != nil {
				slog.Error("recovered panic in label sync", "repo", key, "error", fmt.Errorf("panic: %v", rec))
				o.syncedRepos.Delete(key)
			}
		}()
		client, err := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken(o.cfg.GiteaToken))
		if err != nil {
			slog.Warn("label sync: create gitea client", "repo", key, "error", err)
			o.syncedRepos.Delete(key)
			return
		}
		if ids := o.ensureRepoLabels(ctx, client, owner, repo); len(ids) == 0 {
			slog.Warn("label sync: no labels resolved", "repo", key)
			o.syncedRepos.Delete(key)
		}
	})
}

// ---- progress comments ----

// commentIssue posts a best-effort progress comment on the issue. Failures are
// only logged: a comment must never fail the pipeline.
func commentIssue(client *codegitea.Client, owner, repo string, index int64, body string) {
	if _, _, err := client.CreateIssueComment(owner, repo, index, codegitea.CreateIssueCommentOption{Body: body}); err != nil {
		slog.Warn("issue comment failed", "issue", index, "error", err)
	}
}

// runWithHeartbeat runs fn while posting a periodic comment so a long agent run
// does not look stalled. The heartbeat goroutine stops when fn returns.
func runWithHeartbeat(ctx context.Context, client *codegitea.Client, owner, repo string, index int64, iteration int, stage string, fn func() (string, error)) (string, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	go func() {
		ticker := time.NewTicker(heartbeatInterval)
		defer ticker.Stop()
		start := time.Now()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				commentIssue(client, owner, repo, index, fmt.Sprintf("⏳ %s работает уже %d мин (итерация %d).", stage, int(time.Since(start).Minutes()), iteration))
			}
		}
	}()
	return fn()
}

// ---- human feedback (ai-revise) ----

// orchestratorCommentPrefixes are the emoji prefixes of every service comment
// the orchestrator posts. They are filtered out when collecting human feedback
// so bot chatter never reaches the coder.
var orchestratorCommentPrefixes = []string{
	"🤖", "📋", "⏹️", "⏳", "⏭️", "🔎", "🏗️", "💻", "⚡", "⚠️", "ℹ️", "✅", "🔍", "❌", "🔁", "🔀", "📝", "🚫", "⏸️", "🔓",
}

// isOrchestratorComment reports whether body starts with one of the
// orchestrator's service-comment emoji prefixes.
func isOrchestratorComment(body string) bool {
	trimmed := strings.TrimSpace(body)
	for _, p := range orchestratorCommentPrefixes {
		if strings.HasPrefix(trimmed, p) {
			return true
		}
	}
	return false
}

// collectHumanFeedback gathers the human's review comments for a revision:
// PR reviews with their inline code comments, plus discussion comments on the
// PR and the source issue. Bot and orchestrator service comments are filtered
// out. It returns the assembled feedback block (empty when nothing was found)
// and the number of entries collected, so the start comment can report it.
func (o *orchestrator) collectHumanFeedback(client *codegitea.Client, owner, repo string, issueIndex, prIndex int64) (string, int) {
	var reviewEntries, discussionEntries []string

	if prIndex > 0 {
		reviews, _, err := client.ListPullReviews(owner, repo, prIndex, codegitea.ListPullReviewsOptions{})
		if err != nil {
			slog.Warn("list pull reviews", "owner", owner, "repo", repo, "pr", prIndex, "error", err)
		}
		for _, r := range reviews {
			if r == nil {
				continue
			}
			if r.Reviewer != nil && strings.EqualFold(r.Reviewer.UserName, o.botUser) {
				continue
			}
			if b := strings.TrimSpace(r.Body); b != "" {
				reviewEntries = append(reviewEntries, b)
			}
			comments, _, cerr := client.ListPullReviewComments(owner, repo, prIndex, r.ID)
			if cerr != nil {
				slog.Warn("list pull review comments", "pr", prIndex, "review", r.ID, "error", cerr)
				continue
			}
			for _, c := range comments {
				if c == nil {
					continue
				}
				if c.Reviewer != nil && strings.EqualFold(c.Reviewer.UserName, o.botUser) {
					continue
				}
				b := strings.TrimSpace(c.Body)
				if b == "" {
					continue
				}
				loc := c.Path
				if c.LineNum > 0 {
					loc = fmt.Sprintf("%s:%d", c.Path, c.LineNum)
				}
				reviewEntries = append(reviewEntries, fmt.Sprintf("%s — %s", loc, b))
			}
		}
	}

	for _, idx := range []int64{prIndex, issueIndex} {
		if idx <= 0 {
			continue
		}
		comments, _, err := client.ListIssueComments(owner, repo, idx, codegitea.ListIssueCommentOptions{})
		if err != nil {
			slog.Warn("list issue comments", "owner", owner, "repo", repo, "index", idx, "error", err)
			continue
		}
		for _, c := range comments {
			if c == nil {
				continue
			}
			b := strings.TrimSpace(c.Body)
			if b == "" {
				continue
			}
			if c.Poster != nil && strings.EqualFold(c.Poster.UserName, o.botUser) {
				continue
			}
			if isOrchestratorComment(b) {
				continue
			}
			discussionEntries = append(discussionEntries, b)
		}
	}

	count := len(reviewEntries) + len(discussionEntries)
	if count == 0 {
		return "", 0
	}

	var b strings.Builder
	if len(reviewEntries) > 0 {
		b.WriteString("## PR Review & Inline Comments\n\n")
		for i, e := range reviewEntries {
			if i > 0 {
				b.WriteString("\n")
			}
			b.WriteString(e)
			b.WriteString("\n")
		}
	}
	if len(discussionEntries) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n")
		}
		b.WriteString("## Discussion Comments\n\n")
		for i, e := range discussionEntries {
			if i > 0 {
				b.WriteString("\n")
			}
			b.WriteString(e)
			b.WriteString("\n")
		}
	}
	return b.String(), count
}

// ---- workspace / git ----

// workspaceDir returns the deterministic workspace path for a task. It is the
// single source of truth for the <repo>-issue-<N> layout, so cleanup and
// preparation always agree on the directory.
func workspaceDir(workspacesDir, repo string, index int64) string {
	return filepath.Join(workspacesDir, fmt.Sprintf("%s-issue-%d", repo, index))
}

// removeWorkspace deletes a task's workspace directory if present. It is
// best-effort: a removal failure is only logged so it never fails the surrounding
// operation.
func removeWorkspace(cfg config, repo string, index int64) {
	wsDir := workspaceDir(cfg.WorkspacesDir, repo, index)
	// Defense-in-depth: never remove a path that escapes the workspaces dir, even
	// if repo contained a "/" or "..".
	if !withinWorkspaces(cfg.WorkspacesDir, wsDir) {
		slog.Warn("workspace cleanup skipped: path escapes workspaces dir", "repo", repo, "dir", wsDir)
		return
	}
	// Only log a successful cleanup when something actually existed; a missing
	// directory (e.g. a failure before prepareWorkspace) is reported at debug.
	if _, err := os.Stat(wsDir); os.IsNotExist(err) {
		slog.Debug("workspace cleanup skipped: dir absent", "dir", wsDir)
		return
	}
	if err := os.RemoveAll(wsDir); err != nil {
		slog.Warn("workspace cleanup failed", "dir", wsDir, "error", err)
		return
	}
	slog.Info("workspace cleaned up", "dir", wsDir)
}

// withinWorkspaces reports whether p, after cleaning, stays inside base. It
// guards RemoveAll against a repo value that would form an escaping path.
func withinWorkspaces(base, p string) bool {
	base = filepath.Clean(base)
	p = filepath.Clean(p)
	return p == base || strings.HasPrefix(p, base+string(os.PathSeparator))
}

// cloneRepoURL builds the authenticated clone URL for owner/repo from the
// orchestrator config, embedding the token in the URL authority so special
// characters are escaped. Reused by workspace preparation and by the
// background re-index.
func cloneRepoURL(cfg config, owner, repo string) (string, error) {
	u, err := url.Parse(cfg.GiteaURL)
	if err != nil {
		return "", fmt.Errorf("parse gitea url: %w", err)
	}
	scheme := u.Scheme
	if scheme == "" {
		scheme = "http"
	}
	uu := url.URL{
		Scheme: scheme,
		Host:   u.Host,
		Path:   "/" + owner + "/" + repo + ".git",
		User:   url.User(cfg.GiteaToken),
	}
	return uu.String(), nil
}

// bootstrapEmptyRepo gives a commit-less repository its first commit on main
// and pushes it, so origin/main exists for the task branch, merge, diff and PR
// steps that follow. A freshly created Gitea repo has no commits at all, which
// makes every origin/main reference below fail; this seeds one empty commit.
// It is a no-op when origin/main already resolves or when HEAD resolves at all
// (the repo has commits — leave it alone).
func bootstrapEmptyRepo(ctx context.Context, token, ws string) error {
	if _, err := runGit(ctx, token, ws, "rev-parse", "--verify", "origin/main"); err == nil {
		return nil
	}
	if _, err := runGit(ctx, token, ws, "rev-parse", "--verify", "HEAD"); err == nil {
		return nil // repo has commits; not the empty-repo case
	}
	if _, err := runGit(ctx, token, ws, "checkout", "-B", "main"); err != nil {
		return fmt.Errorf("bootstrap checkout main: %w", err)
	}
	if _, err := runGit(ctx, token, ws, "-c", "user.name="+identityName, "-c", "user.email="+identityEmail,
		"commit", "--allow-empty", "-m", "chore: bootstrap empty repository"); err != nil {
		return fmt.Errorf("bootstrap initial commit: %w", err)
	}
	if _, err := runGit(ctx, token, ws, "push", "-u", "origin", "main"); err != nil {
		return fmt.Errorf("bootstrap push main: %w", err)
	}
	slog.Info("bootstrapped empty repository with initial commit on main", "dir", ws)
	return nil
}

func prepareWorkspace(ctx context.Context, cfg config, owner, repo string, index int64) (string, error) {
	ws := workspaceDir(cfg.WorkspacesDir, repo, index)
	branch := fmt.Sprintf("ai/issue-%d", index)

	cloneURL, err := cloneRepoURL(cfg, owner, repo)
	if err != nil {
		return "", err
	}

	if _, err := os.Stat(ws); os.IsNotExist(err) {
		if _, err := runGit(ctx, cfg.GiteaToken, cfg.WorkspacesDir, "clone", cloneURL, ws); err != nil {
			return "", fmt.Errorf("clone: %w", err)
		}
	} else {
		// Resume (e.g. after a human pause): fetch only — never reset --hard,
		// which would wipe the commits accumulated on the task branch.
		// Drop a stale index.lock first: a git process killed by a pause signal
		// can leave it behind and make every subsequent git command fail.
		_ = os.Remove(filepath.Join(ws, ".git", "index.lock"))
		if _, err := runGit(ctx, cfg.GiteaToken, ws, "fetch", "--prune", "origin"); err != nil {
			return "", fmt.Errorf("fetch: %w", err)
		}
	}

	// Empty-repo bootstrap: a freshly created Gitea repo has no commits, so
	// origin/main does not exist and every step below (task branch from
	// origin/main, merge, PR base) would fail. Seed one initial commit first.
	if err := bootstrapEmptyRepo(ctx, cfg.GiteaToken, ws); err != nil {
		return "", fmt.Errorf("bootstrap empty repo: %w", err)
	}

	// Check out the task branch without losing its accumulated commits: prefer
	// the remote state (origin/<branch>), fall back to a local-only branch, and
	// create it fresh from origin/main when neither exists.
	hasRemoteBranch := true
	if _, err := runGit(ctx, cfg.GiteaToken, ws, "rev-parse", "--verify", "origin/"+branch); err != nil {
		hasRemoteBranch = false
	}
	hasLocalBranch := true
	if _, err := runGit(ctx, cfg.GiteaToken, ws, "rev-parse", "--verify", branch); err != nil {
		hasLocalBranch = false
	}

	switch {
	case hasRemoteBranch:
		if _, err := runGit(ctx, cfg.GiteaToken, ws, "checkout", "-B", branch, "origin/"+branch); err != nil {
			return "", fmt.Errorf("checkout task branch from origin: %w", err)
		}
	case hasLocalBranch:
		if _, err := runGit(ctx, cfg.GiteaToken, ws, "checkout", branch); err != nil {
			return "", fmt.Errorf("checkout task branch: %w", err)
		}
	default:
		if _, err := runGit(ctx, cfg.GiteaToken, ws, "checkout", "-B", branch, "origin/main"); err != nil {
			return "", fmt.Errorf("create task branch from origin/main: %w", err)
		}
	}

	// Merge the freshly fetched main into the task branch so resumed work builds
	// on the latest main. On a merge conflict, abort and recreate the branch
	// cleanly from origin/main (accumulated branch progress is lost — warn).
	if _, err := runGit(ctx, cfg.GiteaToken, ws, "merge", "--no-edit", "origin/main"); err != nil {
		slog.Warn("merge origin/main into task branch failed; recreating branch from origin/main", "branch", branch, "error", err)
		if _, aerr := runGit(ctx, cfg.GiteaToken, ws, "merge", "--abort"); aerr != nil {
			slog.Warn("git merge --abort failed", "error", aerr)
		}
		if _, err := runGit(ctx, cfg.GiteaToken, ws, "checkout", "-B", branch, "origin/main"); err != nil {
			return "", fmt.Errorf("recreate task branch from origin/main: %w", err)
		}
	}
	if _, err := runGit(ctx, cfg.GiteaToken, ws, "config", "user.name", identityName); err != nil {
		return "", fmt.Errorf("git config user.name: %w", err)
	}
	if _, err := runGit(ctx, cfg.GiteaToken, ws, "config", "user.email", identityEmail); err != nil {
		return "", fmt.Errorf("git config user.email: %w", err)
	}
	if err := ensureLocalExcludes(ctx, cfg.GiteaToken, ws, repo); err != nil {
		return "", fmt.Errorf("local excludes: %w", err)
	}
	return ws, nil
}

// ensureLocalExcludes adds local-only git excludes so build artifacts never show
// up in `git status` or `git add -A`. It writes to .git/info/exclude and never
// touches the repository's tracked .gitignore.
func ensureLocalExcludes(ctx context.Context, token, ws, repo string) error {
	p, err := runGit(ctx, token, ws, "rev-parse", "--git-path", "info/exclude")
	if err != nil {
		return fmt.Errorf("resolve exclude path: %w", err)
	}
	if !filepath.IsAbs(p) {
		p = filepath.Join(ws, p)
	}

	var existing string
	if data, err := os.ReadFile(p); err == nil {
		existing = string(data)
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("read exclude file: %w", err)
	}

	patterns := []string{
		"/" + repo,
		"*.test",
		"*.out",
		"*.exe",
		"bin/",
		"dist/",
		"coverage.out",
		"coverage.html",
	}
	updated := appendMissingLines(existing, patterns)
	if updated == existing {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return fmt.Errorf("create exclude directory: %w", err)
	}
	if err := os.WriteFile(p, []byte(updated), 0o644); err != nil {
		return fmt.Errorf("write exclude file: %w", err)
	}
	return nil
}

// appendMissingLines appends lines that are not already present (ignoring
// surrounding whitespace on each line), preserving existing content/comments.
func appendMissingLines(existing string, lines []string) string {
	seen := make(map[string]bool)
	for _, line := range strings.Split(existing, "\n") {
		seen[strings.TrimSpace(line)] = true
	}
	var b strings.Builder
	b.WriteString(existing)
	if existing != "" && !strings.HasSuffix(existing, "\n") {
		b.WriteString("\n")
	}
	for _, line := range lines {
		if !seen[strings.TrimSpace(line)] {
			b.WriteString(line)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// runGit runs a git command in dir and returns its trimmed stdout. The token is
// used only to mask secrets from the returned error, which may surface git's own
// stderr (which includes the credential-bearing URL on auth failures).
func runGit(ctx context.Context, token, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = dir
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		// exec reports a context-cancelled kill as "signal: killed"; when the
		// kill came from cancellation (a human paused the task via ai-paused),
		// surface context.Canceled so callers can tell a pause apart from a
		// genuine git failure.
		if cerr := ctx.Err(); errors.Is(cerr, context.Canceled) {
			err = cerr
		}
		return strings.TrimSpace(out.String()), fmt.Errorf("git %s: %w: %s",
			maskSecret(strings.Join(args, " "), token), err, maskSecret(strings.TrimSpace(errOut.String()), token))
	}
	return strings.TrimSpace(out.String()), nil
}

// maskSecret replaces the Gitea token in s with "***" so it never reaches logs.
func maskSecret(s, token string) string {
	if token == "" {
		return s
	}
	return strings.ReplaceAll(s, token, "***")
}

// syncBranchWithMain fetches origin and, when origin/main carries commits that
// HEAD does not have, rebases the current branch onto it. It reports whether a
// rebase happened and — when the rebase stopped on conflicts — the conflicting
// files, with the rebase state cleanly aborted so the workspace stays usable.
// A rebase failure that is not a conflict (e.g. a dirty tree) is returned as
// err; behind==0 short-circuits without touching the branch.
func syncBranchWithMain(ctx context.Context, token, ws, branch string) (rebased bool, conflictFiles []string, err error) {
	// Safety abort: a previous iteration may have left an unfinished
	// merge --no-commit (MERGE_HEAD) in the workspace for the coder to resolve;
	// git rebase refuses to run while MERGE_HEAD exists. The error is ignored
	// when no merge is in progress.
	_, _ = runGit(ctx, token, ws, "merge", "--abort")
	if _, ferr := runGit(ctx, token, ws, "fetch", "--prune", "origin"); ferr != nil {
		return false, nil, fmt.Errorf("git fetch: %w", ferr)
	}
	behindStr, err := runGit(ctx, token, ws, "rev-list", "--count", "HEAD..origin/main")
	if err != nil {
		return false, nil, fmt.Errorf("git rev-list HEAD..origin/main: %w", err)
	}
	if strings.TrimSpace(behindStr) == "0" {
		return false, nil, nil
	}
	if _, rebaseErr := runGit(ctx, token, ws, "rebase", "origin/main"); rebaseErr != nil {
		unmerged, _ := runGit(ctx, token, ws, "diff", "--name-only", "--diff-filter=U")
		for line := range strings.SplitSeq(unmerged, "\n") {
			if f := strings.TrimSpace(line); f != "" {
				conflictFiles = append(conflictFiles, f)
			}
		}
		if _, aerr := runGit(ctx, token, ws, "rebase", "--abort"); aerr != nil {
			slog.Warn("git rebase --abort failed", "branch", branch, "error", aerr)
		}
		if len(conflictFiles) > 0 {
			return false, conflictFiles, nil
		}
		return false, nil, rebaseErr
	}
	return true, nil, nil
}

// resolveCoderResult inspects the working tree after a coder run and reports
// whether the coder changed the repository. It commits any uncommitted changes
// (the orchestrator owns that commit), resolves the resulting HEAD tree and HEAD
// commit, and compares the tree against `baseTree` (captured before the coder
// run). It returns whether the trees differ and the current HEAD commit SHA for
// CI polling.
//
// The decision is on tree content, so an empty commit — or a commit that reverts
// the tree back to the base — leaves the trees equal and reports false, which
// keeps the orchestrator from pushing and starting a no-op CI run.
func resolveCoderResult(ctx context.Context, cfg config, ws string, index int64, baseTree string) (changed bool, headSHA string, err error) {
	status, err := runGit(ctx, cfg.GiteaToken, ws, "status", "--porcelain")
	if err != nil {
		return false, "", fmt.Errorf("git status: %w", err)
	}
	if strings.TrimSpace(status) != "" {
		// Dirty tree: the coder left uncommitted changes. Stage, commit and take
		// ownership of the commit.
		if _, err := runGit(ctx, cfg.GiteaToken, ws, "add", "-A"); err != nil {
			return false, "", fmt.Errorf("git add: %w", err)
		}
		if _, err := runGit(ctx, cfg.GiteaToken, ws, "commit", "-m", fmt.Sprintf("feat: implement #%d", index)); err != nil {
			return false, "", fmt.Errorf("git commit: %w", err)
		}
	}

	afterTree, err := runGit(ctx, cfg.GiteaToken, ws, "rev-parse", "HEAD^{tree}")
	if err != nil {
		return false, "", fmt.Errorf("git rev-parse HEAD^{tree} (after coder): %w", err)
	}
	headSHA, err = runGit(ctx, cfg.GiteaToken, ws, "rev-parse", "HEAD")
	if err != nil {
		return false, "", fmt.Errorf("git rev-parse HEAD (after coder): %w", err)
	}
	return coderProducedChanges(baseTree, afterTree), headSHA, nil
}

// coderProducedChanges reports whether the repository tree changed between two
// commits. It returns true when `afterTree` differs from `beforeTree`. The
// comparison is on tree content (the output of `git rev-parse HEAD^{tree}`), so a
// move of HEAD that leaves the tree identical to the base — an empty commit or a
// commit that reverts the tree back to the base — counts as no change. This is the
// orchestrator's guard against pushing (and starting CI for) a no-op.
func coderProducedChanges(beforeTree, afterTree string) bool {
	return strings.TrimSpace(beforeTree) != strings.TrimSpace(afterTree)
}

// stalledOnEarlierChanges reports whether a coder iteration that produced no
// diff is merely stalled on top of changes committed by earlier iterations.
// When the branch already differs from the tree the task started from, a
// no-diff iteration means the coder did not address the CI/review feedback;
// it must not be reported as an ai-no-changes outcome.
func stalledOnEarlierChanges(initialTree, iterationBaseTree string) bool {
	return coderProducedChanges(initialTree, iterationBaseTree)
}

func runIndexer(ctx context.Context, bin, repo, dir string) error {
	// Lower CPU and I/O priority so background re-indexing after a merge does
	// not starve the orchestrator or freeze the host.
	cmd := exec.CommandContext(ctx, "nice", "-n", "15", "ionice", "-c", "3", bin, "--repo", repo, "--dir", dir)
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("indexer: %w: %s", err, strings.TrimSpace(out.String()))
	}
	return nil
}

// runAgent runs a pipeline role, retrying once with the configured fallback
// role when the primary run fails. A canceled or expired parent context is
// never retried because it means a human paused the task or the task ran out
// of time. If both attempts fail, the primary output is returned together with
// both errors wrapped in errAgentsFailed: callers must treat that output as
// unusable and fail the stage explicitly instead of parsing it.
// runAgent runs the primary agent, retrying once with the fallback agent on
// failure. When the run moves to an agent on a different node (e.g. architect
// on Mac falling back to RTX), onNodeSwitch — when non-nil — is called with
// the primary and fallback agent names at the moment of the switch, so the
// caller can push a notification.
func (o *orchestrator) runAgent(ctx context.Context, dir, primary, fallback, brief string, onNodeSwitch func(primary, fallbackAgent string)) (string, error) {
	return runAgentWithFallback(ctx, primary, fallback, func(agent string) (string, error) {
		if agent != primary && onNodeSwitch != nil && nodeForRole(primary) != nodeForRole(agent) {
			onNodeSwitch(primary, agent)
		}
		return runOpencode(ctx, o.cfg.OpenCodeBin, dir, agent, brief, o.cfg.AgentTimeout)
	})
}

// Sentinel errors describing how an agent stage failed. They let callers tell a
// timeout apart from any other failure and detect that every configured attempt
// (primary and fallback) was exhausted.
var (
	// errAgentTimeout marks a single agent run killed by its own time budget
	// (AGENT_TIMEOUT_MINUTES), as opposed to cancellation or another failure.
	errAgentTimeout = errors.New("agent timeout")
	// errAgentsFailed marks that every configured attempt for a stage failed, so
	// the returned output is partial and must not be used as a stage result.
	errAgentsFailed = errors.New("all agent attempts failed")
	// errAgentsTimedOut marks that every attempt failed and each one hit the time
	// budget — the case where both models ran out of time.
	errAgentsTimedOut = errors.New("all agent attempts timed out")
)

func runAgentWithFallback(ctx context.Context, primary, fallback string, run func(agent string) (string, error)) (string, error) {
	out, err := run(primary)
	if err == nil || fallback == "" || fallback == primary || ctx.Err() != nil {
		return out, err
	}
	slog.Warn("agent failed, trying fallback", "agent", primary, "fallback", fallback, "error", err)
	fallbackOut, fallbackErr := run(fallback)
	if fallbackErr != nil {
		joined := errors.Join(errAgentsFailed,
			fmt.Errorf("agent %s: %w", primary, err),
			fmt.Errorf("fallback agent %s: %w", fallback, fallbackErr),
		)
		if errors.Is(err, errAgentTimeout) && errors.Is(fallbackErr, errAgentTimeout) {
			joined = errors.Join(joined, errAgentsTimedOut)
		}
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
	case errors.Is(err, errAgentsTimedOut):
		return fmt.Sprintf("этап «%s»: основная модель и fallback упёрлись в таймаут (%d мин, AGENT_TIMEOUT_MINUTES). Результат не получен, частичный вывод отброшен. Увеличьте AGENT_TIMEOUT_MINUTES или разбейте задачу на части.", stage, timeoutMin)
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

// ---- fast gate ----

// fastGateVetTimeout bounds a single `go vet ./...` run inside the fast gate.
const fastGateVetTimeout = 30 * time.Second

// runFastGate is a read-only pre-push check: it finds every Go module in ws
// (directories containing go.mod, skipping .git and vendor — so both single- and
// multi-module repositories are covered) and runs `gofmt -l` plus `go vet ./...`
// in each. It never modifies files; fixing them is the coder's job. It returns a
// combined report and false when any module fails formatting or vetting, and
// ("", true) when everything is clean or no go.mod exists at all.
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
		if vetErr != nil {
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

// ---- failure handling ----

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

// pauseIssue records a human pause (ai-paused): it takes ai-in-progress off the
// issue, puts ai-paused on and comments. The workspace and task branch are
// deliberately preserved on disk so a later ai-ready resumes where the pipeline
// stopped. cfg is part of the failIssue/markFailed signature family; pauseIssue
// needs no config because it never removes the workspace.
func pauseIssue(ctx context.Context, client *codegitea.Client, cfg config, owner, repo string, index int64) {
	removeInProgressLabel(ctx, client, owner, repo, index)

	pausedID, err := ensureLabel(ctx, client, owner, repo, labelAIPaused, colorAIPaused, descAIPaused)
	if err != nil {
		slog.Warn("ensure ai-paused label", "error", err)
	} else if err := addIssueLabel(ctx, client, owner, repo, index, pausedID); err != nil {
		slog.Warn("add ai-paused label", "error", err)
	}

	commentIssue(client, owner, repo, index, "⏸️ Задача поставлена на паузу. Воркспейс и ветка сохранены; для продолжения верните исходную триггер-метку (ai-ready / ai-simple / ai-auto / ai-simple-auto).")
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
Use the code-search MCP tool (search_codebase) to locate the relevant code, then open the files you find and verify them: modules, symbols, types, call sites, configs, tests and conventions.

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
	b := `You are the software architect. Use the code-search MCP tool (search_codebase) to verify the provided context and find anything missing in the repository.
Produce a design and a step-by-step implementation plan for this task. Write your response in English — all agents communicate with each other only in English, so never switch to another language even if the task text is in another language.

Response budget:
- target 300-600 words; hard maximum 1000 words;
- simple task (1-2 files, no new interfaces or migrations): 300-400 words;
- do not restate the issue or existing code;
- do not paste whole files, full diffs, or long code blocks; code is allowed only as fragments of 5-10 lines and only when absolutely necessary.

Response structure: a short solution description, files and functions to change, a numbered plan, risks, and verification criteria.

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
	b := `You are a code inspector, not a test runner. A CI runner already runs the test suite. Do NOT run tests, builds, benchmarks, stress tests or linters. Use read-only read / search_codebase sparingly — at most 3-4 calls — only to check the direct call sites of changed functions and layer boundaries; do not walk the whole repository.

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

func prHTMLURL(giteaURL, owner, repo string, index int64, fallback string) string {
	if strings.TrimSpace(fallback) != "" {
		return fallback
	}
	base := strings.TrimRight(giteaURL, "/")
	return fmt.Sprintf("%s/%s/%s/pull/%d", base, owner, repo, index)
}
