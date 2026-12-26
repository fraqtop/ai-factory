package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"

	codegitea "code.gitea.io/sdk/gitea"
)

// ---- queue stop/resume (aistop / airesume) ----
//
// handleQueueStop drains the task queue, pauses every drained issue on Gitea
// (pauseIssue: ai-paused on, trigger labels and ai-in-progress off), releases
// their dedup keys and remembers the full task structs in a stopped-tasks file.
// handleQueueResume reads that file back, clears the pause markers, takes
// ai-paused off each issue, puts its trigger label back on and re-enqueues the
// tasks with their original routing info (export target, coder level, revision
// flags) — none of which can be rebuilt from a webhook payload after
// pauseIssue has stripped the trigger labels.

// stoppedTask is the on-disk record of a task removed from the queue by
// handleQueueStop. It mirrors task with exported fields for JSON persistence;
// export is split into mode + settings because exportTarget's fields are
// unexported.
type stoppedTask struct {
	Key              string               `json:"key"`
	Owner            string               `json:"owner"`
	Repo             string               `json:"repo"`
	Index            int64                `json:"index"`
	Title            string               `json:"title"`
	Body             string               `json:"body"`
	ExternalFeedback string               `json:"externalFeedback,omitempty"`
	SkipArchitect    bool                 `json:"skipArchitect"`
	AutoMerge        bool                 `json:"autoMerge"`
	IsRevision       bool                 `json:"isRevision"`
	PrIndex          int64                `json:"prIndex"`
	TriggerLabel     string               `json:"triggerLabel"`
	IsDecomposed     bool                 `json:"isDecomposed"`
	ExportMode       string               `json:"exportMode"`
	ExportSettings   upstreamRepoSettings `json:"exportSettings"`
	CoderStartLevel  string               `json:"coderStartLevel"`
}

func toStoppedTask(t task) stoppedTask {
	return stoppedTask{
		Key:              t.key,
		Owner:            t.owner,
		Repo:             t.repo,
		Index:            t.index,
		Title:            t.title,
		Body:             t.body,
		ExternalFeedback: t.externalFeedback,
		SkipArchitect:    t.skipArchitect,
		AutoMerge:        t.autoMerge,
		IsRevision:       t.isRevision,
		PrIndex:          t.prIndex,
		TriggerLabel:     t.triggerLabel,
		IsDecomposed:     t.isDecomposed,
		ExportMode:       t.export.mode,
		ExportSettings:   t.export.settings,
		CoderStartLevel:  t.coderStartLevel,
	}
}

func (s stoppedTask) task() task {
	return task{
		key:              s.Key,
		owner:            s.Owner,
		repo:             s.Repo,
		index:            s.Index,
		title:            s.Title,
		body:             s.Body,
		externalFeedback: s.ExternalFeedback,
		skipArchitect:    s.SkipArchitect,
		autoMerge:        s.AutoMerge,
		isRevision:       s.IsRevision,
		prIndex:          s.PrIndex,
		triggerLabel:     s.TriggerLabel,
		isDecomposed:     s.IsDecomposed,
		export:           exportTarget{mode: s.ExportMode, settings: s.ExportSettings},
		coderStartLevel:  s.CoderStartLevel,
	}
}

// defaultStoppedTasksFilePath is the default stopped-tasks file location:
// ~/.local/share/ai-factory/stopped-tasks.json. An empty path disables
// persistence (tests that do not need it).
func defaultStoppedTasksFilePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "ai-factory", "stopped-tasks.json")
}

// loadStoppedTasks reads the stopped-tasks file. A missing file is inert
// (nil, nil); malformed JSON is an error so handleQueueResume can surface it
// instead of silently dropping the batch.
func loadStoppedTasks(path string) ([]task, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var recs []stoppedTask
	if err := json.Unmarshal(data, &recs); err != nil {
		return nil, fmt.Errorf("decode stopped tasks: %w", err)
	}
	out := make([]task, 0, len(recs))
	for _, r := range recs {
		out = append(out, r.task())
	}
	return out, nil
}

// saveStoppedTasks persists the batch as a JSON array, atomically: write to a
// temp file in the target directory and rename it over the path, so a crash
// mid-write never leaves a half-written batch behind. An empty path disables
// persistence.
func saveStoppedTasks(path string, tasks []task) error {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	recs := make([]stoppedTask, 0, len(tasks))
	for _, t := range tasks {
		recs = append(recs, toStoppedTask(t))
	}
	data, err := json.Marshal(recs)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".stopped-tasks-*.json")
	if err != nil {
		return fmt.Errorf("create temp stopped tasks: %w", err)
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return fmt.Errorf("write temp stopped tasks: %w", err)
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("close temp stopped tasks: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return fmt.Errorf("rename stopped tasks: %w", err)
	}
	return nil
}

// mergeStoppedTasks concatenates the prev and drained batches keyed by task
// key, keeping first-seen order with the drained batch winning duplicates: a
// second aistop before airesume must not lose the first batch.
func mergeStoppedTasks(prev, drained []task) []task {
	byKey := make(map[string]task, len(prev)+len(drained))
	order := make([]string, 0, len(prev)+len(drained))
	for _, t := range prev {
		if _, ok := byKey[t.key]; !ok {
			order = append(order, t.key)
		}
		byKey[t.key] = t
	}
	for _, t := range drained {
		if _, ok := byKey[t.key]; !ok {
			order = append(order, t.key)
		}
		byKey[t.key] = t
	}
	out := make([]task, 0, len(byKey))
	for _, k := range order {
		out = append(out, byKey[k])
	}
	return out
}

// drainTaskQueue empties the queue channel non-blockingly and returns the
// captured tasks (same receive pattern as dropQueuedTasks).
func drainTaskQueue(q chan task) []task {
	var out []task
	for {
		select {
		case t := <-q:
			out = append(out, t)
		default:
			return out
		}
	}
}

// handleQueueStop implements aistop (GET|POST /queue/stop): drain the queue,
// pause every drained issue on Gitea via pauseIssue (ai-paused on; trigger
// labels and ai-in-progress off), release their dedup keys and remember the
// full task structs for airesume. Pausing runs in parallel recover-guarded
// goroutines on the bounded notify client, so a slow Gitea cannot stretch the
// handler linearly with queue depth. Rejects with 503 while draining.
func (o *orchestrator) handleQueueStop(w http.ResponseWriter, _ *http.Request) {
	if o.draining.Load() {
		slog.Info("rejecting queue stop: orchestrator shutting down")
		http.Error(w, "orchestrator shutting down", http.StatusServiceUnavailable)
		return
	}
	drained := drainTaskQueue(o.taskQueue)

	var wg sync.WaitGroup
	if len(drained) > 0 {
		client, cerr := giteaNotifyClient(o)
		if cerr != nil {
			slog.Warn("queue stop: create gitea client", "error", cerr)
		}
		for _, t := range drained {
			wg.Go(func() {
				defer func() {
					if rec := recover(); rec != nil {
						slog.Error("recovered panic in queue stop", "key", t.key, "error", fmt.Errorf("panic: %v", rec))
					}
				}()
				if cerr == nil {
					pauseIssue(context.Background(), client, o.cfg, t.owner, t.repo, t.index)
				}
				o.store.release(t.key)
			})
		}
	}
	wg.Wait()

	o.stoppedTasksMu.Lock()
	prev, err := loadStoppedTasks(o.cfg.StoppedTasksFile)
	if err != nil {
		slog.Warn("load stopped tasks", "error", err)
	}
	merged := mergeStoppedTasks(prev, drained)
	if len(merged) == 0 {
		if err := os.Remove(o.cfg.StoppedTasksFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("remove stopped tasks file", "error", err)
		}
	} else if err := saveStoppedTasks(o.cfg.StoppedTasksFile, merged); err != nil {
		slog.Warn("save stopped tasks", "error", err)
	}
	o.stoppedTasksMu.Unlock()
	for _, t := range drained {
		slog.Info("queue stopped task", "key", t.key, "owner", t.owner, "repo", t.repo, "number", t.index)
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, "queue stopped: %d task(s) paused with ai-paused", len(drained))
}

// handleQueueResume implements airesume (GET|POST /queue/resume): for every
// remembered stopped task, clear its pause marker, take ai-paused off the
// issue, put its trigger label back on and re-enqueue the full task struct.
// The dedup key is claimed before any label change so the webhooks echoed by
// those changes are deduped instead of re-queuing a degraded payload-built
// task; a key already tracked (a human re-triggered the issue) is skipped and
// left to the normal flow. A task that does not fit into a full queue keeps no
// label change and stays in the stopped-tasks file for the next airesume; the
// file is removed only once every task has been re-queued. Every read and
// write of the stopped-tasks file runs under o.stoppedTasksMu, so a parallel
// handleQueueStop's batch is never clobbered by this handler's final merge.
func (o *orchestrator) handleQueueResume(w http.ResponseWriter, _ *http.Request) {
	if o.draining.Load() {
		slog.Info("rejecting queue resume: orchestrator shutting down")
		http.Error(w, "orchestrator shutting down", http.StatusServiceUnavailable)
		return
	}
	o.stoppedTasksMu.Lock()
	stopped, err := loadStoppedTasks(o.cfg.StoppedTasksFile)
	o.stoppedTasksMu.Unlock()
	if err != nil {
		slog.Warn("load stopped tasks", "error", err)
		http.Error(w, "stopped tasks file unreadable", http.StatusInternalServerError)
		return
	}
	if len(stopped) == 0 {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		fmt.Fprint(w, "queue resumed: nothing to resume")
		return
	}

	client, cerr := giteaNotifyClient(o)
	if cerr != nil {
		slog.Warn("queue resume: create gitea client", "error", cerr)
	}
	var wg sync.WaitGroup
	restoreLabels := func(t task, trigger string) {
		if cerr == nil {
			wg.Go(func() { resumeIssueLabels(context.Background(), client, t.owner, t.repo, t.index, trigger) })
		}
	}

	resumed, skipped := 0, 0
	var remaining, consumed []task
	for _, t := range stopped {
		o.clearPaused(t.key)
		if !o.store.try(t.key) {
			// Already tracked (e.g. a human re-triggered it): leave the normal
			// flow in charge, just take ai-paused off so it cannot pause the run.
			skipped++
			consumed = append(consumed, t)
			restoreLabels(t, "")
			continue
		}
		select {
		case o.taskQueue <- t:
			resumed++
			consumed = append(consumed, t)
			// Only after the task is safely queued: posting the trigger label
			// while the dedup key is already released would let an echo webhook
			// re-queue a degraded payload-built task.
			restoreLabels(t, t.triggerLabel)
			slog.Info("queue resumed task", "key", t.key, "owner", t.owner, "repo", t.repo, "number", t.index)
		default:
			o.store.release(t.key)
			skipped++
			remaining = append(remaining, t)
			slog.Warn("queue full during resume", "key", t.key)
		}
	}
	// Drop the consumed tasks from the file before wg.Wait(): a parallel
	// handleQueueStop must merge its drained batch into the updated file, not
	// resurrect tasks this resume already re-queued or skipped.
	o.dropStoppedTasks(consumed)
	wg.Wait()

	// Merge what is left with the actual file contents: a parallel stop may
	// have persisted new tasks during wg.Wait(). The file goes away only once
	// the final list is empty.
	o.stoppedTasksMu.Lock()
	disk, err := loadStoppedTasks(o.cfg.StoppedTasksFile)
	if err != nil {
		slog.Warn("load stopped tasks", "error", err)
	}
	final := mergeStoppedTasks(disk, remaining)
	if len(final) == 0 {
		if err := os.Remove(o.cfg.StoppedTasksFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("remove stopped tasks file", "error", err)
		}
	} else if err := saveStoppedTasks(o.cfg.StoppedTasksFile, final); err != nil {
		slog.Warn("save stopped tasks", "error", err)
	}
	o.stoppedTasksMu.Unlock()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprintf(w, "queue resumed: %d task(s) re-queued, %d skipped", resumed, skipped)
}

// dropStoppedTasks removes the given tasks from the stopped-tasks file under
// stoppedTasksMu. Best-effort: read/write failures are logged, never fatal —
// handleQueueResume's final merge reconciles whatever remains on disk.
func (o *orchestrator) dropStoppedTasks(tasks []task) {
	if len(tasks) == 0 {
		return
	}
	o.stoppedTasksMu.Lock()
	defer o.stoppedTasksMu.Unlock()
	disk, err := loadStoppedTasks(o.cfg.StoppedTasksFile)
	if err != nil {
		slog.Warn("load stopped tasks", "error", err)
		return
	}
	drop := make(map[string]bool, len(tasks))
	for _, t := range tasks {
		drop[t.key] = true
	}
	out := make([]task, 0, len(disk))
	for _, t := range disk {
		if !drop[t.key] {
			out = append(out, t)
		}
	}
	if len(out) == 0 {
		if err := os.Remove(o.cfg.StoppedTasksFile); err != nil && !errors.Is(err, fs.ErrNotExist) {
			slog.Warn("remove stopped tasks file", "error", err)
		}
	} else if err := saveStoppedTasks(o.cfg.StoppedTasksFile, out); err != nil {
		slog.Warn("save stopped tasks", "error", err)
	}
}

// resumeIssueLabels is the inverse of pauseIssue's label transition: it takes
// ai-paused off the issue and puts its trigger label back on, so a resumed
// issue looks ready again and later unrelated label updates cannot be mistaken
// for a resume. Best-effort: failures are logged, never fatal. An empty
// triggerLabel only removes ai-paused (the issue is already tracked).
func resumeIssueLabels(ctx context.Context, client *codegitea.Client, owner, repo string, index int64, triggerLabel string) {
	defer func() {
		if rec := recover(); rec != nil {
			slog.Error("recovered panic in resumeIssueLabels", "owner", owner, "repo", repo, "issue", index, "error", fmt.Errorf("panic: %v", rec))
		}
	}()
	pausedID, err := ensureLabel(ctx, client, owner, repo, labelAIPaused, colorAIPaused, descAIPaused)
	if err != nil {
		slog.Warn("resume: ensure ai-paused label", "error", err)
	} else if err := removeIssueLabel(ctx, client, owner, repo, index, pausedID); err != nil {
		slog.Warn("resume: remove ai-paused label", "error", err)
	}
	if triggerLabel != "" {
		color, desc := triggerLabelStyle(triggerLabel)
		triggerID, err := ensureLabel(ctx, client, owner, repo, triggerLabel, color, desc)
		if err != nil {
			slog.Warn("resume: ensure trigger label", "label", triggerLabel, "error", err)
		} else if err := addIssueLabel(ctx, client, owner, repo, index, triggerID); err != nil {
			slog.Warn("resume: add trigger label", "label", triggerLabel, "error", err)
		}
	}
	commentIssue(client, owner, repo, index, "▶️ Задача снята с паузы и возвращена в очередь AI-фабрики.")
}

// triggerLabelStyle returns the catalogue colour/description of a pipeline
// label by name; unknown names resolve to empty (ensureLabel then creates the
// label unstyled).
func triggerLabelStyle(name string) (color, desc string) {
	for _, l := range pipelineLabels {
		if l.name == name {
			return l.color, l.desc
		}
	}
	return "", ""
}
