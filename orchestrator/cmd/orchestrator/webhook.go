package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	codegitea "code.gitea.io/sdk/gitea"
)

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

// contains reports whether key is currently tracked (queued or running).
func (s *store) contains(key string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.inFlight[key]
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
// triggerLabel is the exact trigger-label name that launched the task (for
// revisions it is mapped to a new-issue trigger: ai-auto when autoMerge, else
// ai-ready, because decomposed subtasks are new issues, not PR revisions);
// isDecomposed is true when the issue already carries ai-decomposed, which
// blocks a second auto-decomposition after another coder timeout.
type task struct {
	key           string
	owner, repo   string
	index         int64
	title, body   string
	skipArchitect bool
	autoMerge     bool
	isRevision    bool
	prIndex       int64
	triggerLabel  string
	isDecomposed  bool
	// export is the resolved upstream delivery target (issue #16): mode +
	// upstream settings, resolved from the export override labels and the
	// hot-reloaded upstreams file when the webhook was received.
	export exportTarget
	// externalFeedback carries human comments collected from the upstream PR
	// by the sync loop (issue #37) straight into the revision task: the loop's
	// own summary comment on the local PR would be filtered out by
	// collectHumanFeedback's bot filter, so the feedback travels with the task.
	externalFeedback string
	// coderStartLevel is the explicit starting coder level from the
	// ai-coder-mid / ai-coder-heavy labels (coderStartMid / coderStartHeavy);
	// coderStartBase when neither label is present. The architect plan hint is
	// layered on top later in processIssue.
	coderStartLevel string
}

// priorityTaskQueue is the thread-safe two-lane task queue (issue #47).
// Revision tasks (t.isRevision) go into the high lane, new tasks into the low
// lane; pop always takes the high lane first so a revision beats any backlog
// of new issues. Each lane is strict FIFO and the combined depth is capped at
// cap (taskQueueBuffer). notify is a buffered-1 wakeup channel that is never
// closed — like the old channel-based queue, shutdown exits workers via
// ctx.Done() rather than closing notify (send-on-closed panic risk).
type priorityTaskQueue struct {
	mu     sync.Mutex
	high   []task
	low    []task
	cap    int
	notify chan struct{}
}

func newPriorityTaskQueue(capacity int) *priorityTaskQueue {
	return &priorityTaskQueue{cap: capacity, notify: make(chan struct{}, 1)}
}

// signal wakes one waiting worker without blocking; the buffered channel
// collapses concurrent signals into a single token.
func (q *priorityTaskQueue) signal() {
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

// tryEnqueue appends t to its lane (high for revisions, low otherwise) and
// reports false when the combined queue is at capacity.
func (q *priorityTaskQueue) tryEnqueue(t task) bool {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.high)+len(q.low) >= q.cap {
		return false
	}
	if t.isRevision {
		q.high = append(q.high, t)
	} else {
		q.low = append(q.low, t)
	}
	q.signal()
	return true
}

// pop returns the next task: head of the high lane first, else the low lane;
// (task{}, false) when both lanes are empty. When items remain after the
// extraction it signals again, so a wakeup token consumed by an earlier pop
// cannot leave the remaining tasks unattended.
func (q *priorityTaskQueue) pop() (task, bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if len(q.high) > 0 {
		t := q.high[0]
		q.high = q.high[1:]
		if len(q.high)+len(q.low) > 0 {
			q.signal()
		}
		return t, true
	}
	if len(q.low) > 0 {
		t := q.low[0]
		q.low = q.low[1:]
		if len(q.high)+len(q.low) > 0 {
			q.signal()
		}
		return t, true
	}
	return task{}, false
}

// drain atomically removes and returns all pending tasks in dequeue order
// (high lane first, then low). The queue is left empty, so no wakeup is needed.
func (q *priorityTaskQueue) drain() []task {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := append(append([]task{}, q.high...), q.low...)
	q.high, q.low = nil, nil
	return out
}

// len returns the combined queue depth of both lanes.
func (q *priorityTaskQueue) len() int {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.high) + len(q.low)
}

// notifyCh exposes the wakeup channel for workers to select on.
func (q *priorityTaskQueue) notifyCh() <-chan struct{} {
	return q.notify
}

// taskTriggerLabel maps the trigger labels present on an issue to the exact
// trigger-label name that launched it. ai-revise is a revision of an existing
// PR, so for subtask creation (new issues) it maps to ai-auto when autoMerge,
// else ai-ready.
func taskTriggerLabel(hasRevise, hasSimpleAuto, hasSimple, hasAuto bool) string {
	switch {
	case hasRevise:
		if hasAuto || hasSimpleAuto {
			return labelAIAuto
		}
		return labelAIReady
	case hasSimpleAuto:
		return labelAISimpleAuto
	case hasSimple:
		return labelAISimple
	case hasAuto:
		return labelAIAuto
	default:
		return labelAIReady
	}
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

	// Accept the "issues" (labeled) event that drives the pipeline, the
	// "pull_request" event used to clean up after an ai task branch is closed,
	// and the "repository" event that syncs labels for a newly created repo.
	// All are HMAC-verified above; anything else is ignored.
	event := r.Header.Get("X-Gitea-Event")
	if event == "pull_request" {
		o.handlePullRequest(r.Context(), w, body)
		return
	}
	if event == "push" {
		o.handlePush(w, body)
		return
	}
	if event == "repository" {
		o.handleRepository(w, body)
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
	hasAuto, hasSimpleAuto, hasRevise, hasDecomposed := false, false, false, false
	hasLocalOnly, hasPushMain, hasUpstreamPR := false, false, false
	hasCoderMid, hasCoderHeavy := false, false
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
		case labelAIDecomposed:
			hasDecomposed = true
		case labelAILocalOnly:
			hasLocalOnly = true
		case labelAIPushMain:
			hasPushMain = true
		case labelAIUpstreamPR:
			hasUpstreamPR = true
		case labelAICoderMid:
			hasCoderMid = true
		case labelAICoderHeavy:
			hasCoderHeavy = true
		}
	}
	hasTrigger := hasReady || hasSimple || hasAuto || hasSimpleAuto || hasRevise

	// Manual pause: ai-paused without ANY trigger label aborts the in-flight task
	// (its context is cancelled; runTask then marks the issue paused instead of
	// failed). ai-paused together with a trigger label is a resume only when no
	// task is tracked for the issue: a queued task still carries its trigger
	// label, so adding ai-paused to it yields both labels and must pause it
	// instead of being mistaken for a resume (the pipeline would otherwise start
	// and only abort after stripping the trigger label). Ack and return so the
	// task is not re-queued while ai-paused sits on it.
	if hasPaused && (!hasTrigger || o.store.contains(key)) {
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
	if hasTrigger {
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

	// Deferred upstream delivery (issue #49): ai-upstream-pr alone on the issue
	// (no trigger label, not in progress) approves the already-reviewed local
	// PR for external delivery. The open-PR lookup runs in the background — the
	// webhook never waits on Gitea; without an open PR this is a no-op and the
	// label still applies at task start.
	if !hasTrigger && !hasInProgress && hasUpstreamPR {
		exportKey, ok := o.beginDeferredExport(w, owner, repo, index)
		if !ok {
			return
		}
		slog.Info("deferred export queued (issue label)", "owner", owner, "repo", repo, "issue", index)
		w.WriteHeader(http.StatusAccepted)
		o.reindexWg.Go(func() {
			defer func() {
				o.store.release(exportKey)
				if rec := recover(); rec != nil {
					slog.Error("recovered panic in deferred export", "owner", owner, "repo", repo, "issue", index, "error", fmt.Errorf("panic: %v", rec))
				}
			}()
			client, cerr := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken(o.cfg.GiteaToken),
				codegitea.SetHTTPClient(&http.Client{Timeout: dependencyCheckTimeout}))
			if cerr != nil {
				slog.Warn("deferred export: gitea client", "owner", owner, "repo", repo, "issue", index, "error", cerr)
				return
			}
			prIndex, ferr := findOpenPullRequest(client, owner, repo, fmt.Sprintf("ai/issue-%d", index))
			if ferr != nil {
				slog.Warn("deferred export: find open PR", "owner", owner, "repo", repo, "issue", index, "error", ferr)
				return
			}
			if prIndex == 0 {
				slog.Info("deferred export: no open PR yet, label will apply at task start", "owner", owner, "repo", repo, "issue", index)
				return
			}
			o.deliverReadyPRToUpstream(o.reindexCtx, owner, repo, index, prIndex)
		})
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
	busy := o.activeWorkers.Load() >= int64(o.cfg.MaxConcurrentTasks) || o.taskQueue.len() > 0
	t := task{
		key:             key,
		owner:           owner,
		repo:            repo,
		index:           index,
		title:           payload.Issue.Title,
		body:            payload.Issue.Body,
		skipArchitect:   hasSimple || hasSimpleAuto || hasRevise,
		autoMerge:       hasAuto || hasSimpleAuto,
		isRevision:      hasRevise,
		triggerLabel:    taskTriggerLabel(hasRevise, hasSimpleAuto, hasSimple, hasAuto),
		isDecomposed:    hasDecomposed,
		export:          resolveTaskExport(o.cfg.UpstreamsFile, owner+"/"+repo, hasLocalOnly, hasPushMain, hasUpstreamPR),
		coderStartLevel: coderStartFromLabels(hasCoderMid, hasCoderHeavy),
	}
	if !o.taskQueue.tryEnqueue(t) {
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
// once ctx is done the worker stops taking new tasks. The queue is never
// closed, so the worker exits via ctx.Done(). The worker owns its slot
// accounting (activeWorkers) so that overriding processTask never desynchronizes
// the busy signal used by the webhook.
func (o *orchestrator) runWorker(ctx context.Context) {
	for {
		if ctx.Err() != nil {
			return
		}
		t, ok := o.taskQueue.pop()
		if !ok {
			select {
			case <-ctx.Done():
				return
			case <-o.taskQueue.notifyCh():
				continue
			}
		}
		// ctx may have been cancelled between the guard above and this pop;
		// drop the task instead of starting it post-signal. Release its dedup
		// key so a later webhook can pick it up, and let the ctx.Err() check
		// exit the worker on the next iteration.
		if ctx.Err() != nil {
			o.store.release(t.key)
			slog.Info("dropped task after shutdown signal", "key", t.key)
			continue
		}
		// A human may have paused this task while it was still queued: drop
		// it without starting the pipeline. runTask re-checks the marker
		// after registering its cancel function to close the start race.
		if o.takePaused(t.key) {
			slog.Info("dropped paused task", "key", t.key)
			// Normalize the issue before releasing the dedup key: removing
			// the preserved trigger label keeps a later unrelated label
			// update from looking like a resume, and the pause comment
			// matches the running-task pause path.
			if client, cerr := giteaNotifyClient(o); cerr == nil {
				pauseIssue(context.Background(), client, o.cfg, t.owner, t.repo, t.index)
			}
			o.store.release(t.key)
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
// the task was dropped. It drains the queue atomically and posts each comment
// in its own goroutine tracked by wg, so the whole set of notifications is
// bounded by the caller's deadline rather than by Gitea's latency.
func (o *orchestrator) dropQueuedTasks(wg *sync.WaitGroup) {
	for _, t := range o.taskQueue.drain() {
		o.store.release(t.key)
		slog.Info("dropped queued task at shutdown", "key", t.key, "owner", t.owner, "repo", t.repo, "number", t.index)
		wg.Go(func() { o.notifyDropped(t.owner, t.repo, t.index) })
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

// ---- repository sync ----

// repositoryPayload is the subset of the Gitea "repository" event we care about:
// a newly created or migrated repository. The owner may arrive as "login",
// "username" or "name", so all three are captured.
type repositoryPayload struct {
	Action     string `json:"action"`
	Repository struct {
		Name  string `json:"name"`
		Owner struct {
			Login    string `json:"login"`
			Username string `json:"username"`
			Name     string `json:"name"`
		} `json:"owner"`
	} `json:"repository"`
}

// handleRepository handles Gitea "repository" webhooks (created/migrated repo):
// it syncs the pipeline labels for that repo once, so by the time the first issue
// arrives every label is already visible in Gitea. The sync runs in a background
// goroutine tracked by reindexWg; the webhook itself never waits on Gitea API calls.
func (o *orchestrator) handleRepository(w http.ResponseWriter, body []byte) {
	var payload repositoryPayload
	if err := json.UnmarshalRead(bytes.NewReader(body), &payload); err != nil {
		slog.Warn("decode repository payload", "error", err)
		http.Error(w, "bad payload", http.StatusBadRequest)
		return
	}

	owner := resolveOwner(payload.Repository.Owner.Login, payload.Repository.Owner.Username, payload.Repository.Owner.Name)
	repo := payload.Repository.Name
	if owner == "" || repo == "" {
		slog.Warn("repository webhook missing repository/owner", "owner", owner, "repo", repo)
		w.WriteHeader(http.StatusOK)
		return
	}

	o.ensureRepoLabelsOnce(owner, repo)
	w.WriteHeader(http.StatusOK)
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
func (o *orchestrator) handlePullRequest(ctx context.Context, w http.ResponseWriter, body []byte) {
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
		o.handlePRLabelUpdated(ctx, w, payload, owner, repo)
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

// beginDeferredExport runs the shared gate for a deferred ai-upstream-pr
// delivery (issue #49) and, when it passes, takes the per-issue export dedup
// key. It writes the response itself when it rejects: missing owner/repo (400),
// orchestrator draining (503), an already-tracked task owner/repo#N (200 — the
// running task's refreshTaskExport picks the label up on its own), or a
// duplicate in-flight export (202). ok=true means the caller has answered
// nothing yet, owns exportKey and must release it when its background delivery
// finishes.
func (o *orchestrator) beginDeferredExport(w http.ResponseWriter, owner, repo string, issueIndex int64) (exportKey string, ok bool) {
	key := fmt.Sprintf("%s/%s#%d", owner, repo, issueIndex)
	if owner == "" || repo == "" {
		slog.Warn("deferred export missing repository/owner", "owner", owner, "repo", repo)
		http.Error(w, "missing repository", http.StatusBadRequest)
		return "", false
	}
	if o.draining.Load() {
		slog.Info("rejecting deferred export: orchestrator shutting down", "key", key)
		http.Error(w, "orchestrator shutting down", http.StatusServiceUnavailable)
		return "", false
	}
	if o.store.contains(key) {
		// A task for this issue is queued/running: its refreshTaskExport reads
		// the issue labels itself, so the ai-upstream-pr click needs no separate
		// delivery.
		slog.Info("deferred export skipped: task already tracked, label refresh will pick it up", "key", key)
		w.WriteHeader(http.StatusOK)
		return "", false
	}
	exportKey = fmt.Sprintf("export:%s/%s#%d", owner, repo, issueIndex)
	if !o.store.try(exportKey) {
		slog.Info("deferred export already running", "key", exportKey)
		w.WriteHeader(http.StatusAccepted)
		return "", false
	}
	return exportKey, true
}

// handlePRLabelUpdated queues a revision task when the ai-revise label lands on
// an open ai/issue-N pull request: a human left review comments and wants the PR
// sent back to the coder. The task keeps the existing branch (index parsed from
// the head ref), carries the PR number for finalize, skips scout/architect and
// auto-merges when ai-auto/ai-simple-auto sits on the PR alongside ai-revise.
// It also checks best-effort whether the source issue already carries
// ai-decomposed, so a coder timeout during the revision does not re-trigger
// auto-decomposition. A bare ai-upstream-pr (issue #49, no ai-revise) instead
// approves the reviewed local PR for deferred upstream delivery without any
// agent/CI re-run. Everything else is acknowledged with 200 and ignored.
func (o *orchestrator) handlePRLabelUpdated(ctx context.Context, w http.ResponseWriter, payload pullRequestPayload, owner, repo string) {
	issueIndex, ok, perr := parseAiIssueBranch(payload.PullRequest.Head.Ref)
	if perr != nil || !ok {
		slog.Info("pull_request label webhook ignored: not an ai task branch", "ref", payload.PullRequest.Head.Ref, "error", perr)
		w.WriteHeader(http.StatusOK)
		return
	}

	hasRevise, hasInProgress := false, false
	hasAuto, hasSimpleAuto := false, false
	hasLocalOnly, hasPushMain, hasUpstreamPR := false, false, false
	hasCoderMid, hasCoderHeavy := false, false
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
		case labelAILocalOnly:
			hasLocalOnly = true
		case labelAIPushMain:
			hasPushMain = true
		case labelAIUpstreamPR:
			hasUpstreamPR = true
		case labelAICoderMid:
			hasCoderMid = true
		case labelAICoderHeavy:
			hasCoderHeavy = true
		}
	}
	if !hasRevise && hasUpstreamPR && !hasInProgress {
		// Deferred upstream delivery (issue #49): ai-upstream-pr without
		// ai-revise on an open ai/issue-N PR — a human approved the reviewed
		// local branch for external delivery. Only an open PR (or a payload
		// without a state) can be delivered; the background job runs on
		// reindexWg so the webhook never waits on Gitea or git.
		if payload.PullRequest.State != "" && payload.PullRequest.State != "open" {
			slog.Info("pull_request label webhook ignored: PR not open", "pr", payload.PullRequest.Number, "state", payload.PullRequest.State)
			w.WriteHeader(http.StatusOK)
			return
		}
		exportKey, ok := o.beginDeferredExport(w, owner, repo, issueIndex)
		if !ok {
			return
		}
		slog.Info("deferred export queued", "owner", owner, "repo", repo, "issue", issueIndex, "pr", payload.PullRequest.Number)
		w.WriteHeader(http.StatusAccepted)
		o.reindexWg.Go(func() {
			defer func() {
				o.store.release(exportKey)
				if rec := recover(); rec != nil {
					slog.Error("recovered panic in deferred export", "owner", owner, "repo", repo, "issue", issueIndex, "error", fmt.Errorf("panic: %v", rec))
				}
			}()
			o.deliverReadyPRToUpstream(o.reindexCtx, owner, repo, issueIndex, int64(payload.PullRequest.Number))
		})
		return
	}
	if !hasRevise || hasInProgress {
		slog.Info("pull_request label webhook ignored: ai-revise/ai-upstream-pr not set (or PR in progress)", "pr", payload.PullRequest.Number, "ref", payload.PullRequest.Head.Ref)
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

	// Best-effort: detect ai-decomposed on the source issue (e.g. a subtask PR
	// sent back via ai-revise) so a coder timeout during this revision does not
	// re-trigger auto-decomposition. Also inherit the export labels
	// (ai-local-only, ai-push-main, ai-upstream-pr) and the coder-level labels
	// (ai-coder-mid, ai-coder-heavy) from the source issue: they live on the
	// issue, not the PR, so a revision must not silently fall back to the
	// repository default delivery or the base coder. Fail-open on any error — the
	// webhook must not hard-fail on transient Gitea errors; worst case the
	// revision decomposes once more, and every new subtask carries ai-decomposed,
	// so the chain stays bounded. Skipped entirely once the request context is
	// gone.
	isDecomposed := false
	issueTitle, issueBody := "", ""
	if ctx.Err() == nil {
		client, cerr := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken(o.cfg.GiteaToken),
			codegitea.SetHTTPClient(&http.Client{Timeout: dependencyCheckTimeout}))
		if cerr != nil {
			slog.Warn("revision label webhook: gitea client for ai-decomposed check", "error", cerr)
		} else {
			issue, _, gerr := client.GetIssue(owner, repo, issueIndex)
			if gerr != nil {
				slog.Warn("revision label webhook: fetch source issue for ai-decomposed check", "owner", owner, "repo", repo, "issue", issueIndex, "error", gerr)
			} else {
				// Carry the heading into the task: GET /status shows it right away
				// and processIssue skips a second GetIssue.
				issueTitle, issueBody = issue.Title, issue.Body
				for _, l := range issue.Labels {
					switch l.Name {
					case labelAIDecomposed:
						isDecomposed = true
					case labelAILocalOnly:
						hasLocalOnly = true
					case labelAIPushMain:
						hasPushMain = true
					case labelAIUpstreamPR:
						hasUpstreamPR = true
					case labelAICoderMid:
						hasCoderMid = true
					case labelAICoderHeavy:
						hasCoderHeavy = true
					}
				}
			}
		}
	}

	// Trigger for the re-queued revision: ai-revise alone falls back to ai-ready;
	// a PR also carrying ai-auto/ai-simple-auto gets ai-auto (full pipeline +
	// auto-merge). Deliberately NOT ai-simple-auto: if the coder times out during
	// this revision, its auto-decomposed subtasks inherit this trigger label and
	// must run the full cycle with the architect — a decomposed subtask is a new
	// issue that must not skip the design step.
	triggerLabel := labelAIReady
	if hasAuto || hasSimpleAuto {
		triggerLabel = labelAIAuto
	}
	// A manual ai-revise resets the upstream sync loop's auto-round budget for
	// this issue — the human just asked for another round explicitly. The
	// comment cursors are kept so old feedback is never re-sent.
	o.resetUpstreamAutoRounds(key)
	t := task{
		key:             key,
		owner:           owner,
		repo:            repo,
		index:           issueIndex,
		title:           issueTitle,
		body:            issueBody,
		skipArchitect:   true,
		isRevision:      true,
		autoMerge:       hasAuto || hasSimpleAuto,
		prIndex:         int64(payload.PullRequest.Number),
		triggerLabel:    triggerLabel,
		isDecomposed:    isDecomposed,
		export:          resolveTaskExport(o.cfg.UpstreamsFile, owner+"/"+repo, hasLocalOnly, hasPushMain, hasUpstreamPR),
		coderStartLevel: coderStartFromLabels(hasCoderMid, hasCoderHeavy),
	}
	if !o.taskQueue.tryEnqueue(t) {
		// Queue is full: release dedup so the task can be retried later and
		// signal backpressure with 503.
		o.store.release(key)
		http.Error(w, "queue full", http.StatusServiceUnavailable)
		return
	}
	slog.Info("queuing revision", "owner", owner, "repo", repo, "issue", issueIndex, "pr", payload.PullRequest.Number)
	w.WriteHeader(http.StatusAccepted)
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
