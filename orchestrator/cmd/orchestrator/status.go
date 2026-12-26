package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"time"
)

// runningTask describes a task a worker is currently processing. It backs
// GET /status (the aistatus shell command). Stage labels here are English and
// deliberately separate from the Russian stage strings used for Telegram
// notifications (nodeTracker.moveTo): the two audiences must not leak into
// each other's output.
type runningTask struct {
	Owner   string    `json:"owner"`
	Repo    string    `json:"repo"`
	Index   int64     `json:"index"`
	Title   string    `json:"title"`
	Stage   string    `json:"stage"`
	Node    string    `json:"node"`
	Started time.Time `json:"started"`
}

// statusResponse is the JSON body of GET /status: the tasks currently running
// (empty when the factory is idle), the queue depth and the draining flag.
type statusResponse struct {
	Idle     bool          `json:"idle"`
	Running  []runningTask `json:"running"`
	Queued   int           `json:"queued"`
	Draining bool          `json:"draining"`
}

// setRunning registers t as running at the given stage and node. Called once
// at the start of processIssue; the map is created lazily so test
// orchestrators built without it work unchanged.
func (o *orchestrator) setRunning(t task, stage, node string) {
	o.statusMu.Lock()
	defer o.statusMu.Unlock()
	if o.running == nil {
		o.running = map[string]runningTask{}
	}
	o.running[t.key] = runningTask{
		Owner:   t.owner,
		Repo:    t.repo,
		Index:   t.index,
		Title:   t.title,
		Stage:   stage,
		Node:    node,
		Started: time.Now(),
	}
}

// setRunningStage updates the stage and node of a running task. A no-op when
// the key is not registered (the task already finished), so late stage
// transitions can never resurrect an entry.
func (o *orchestrator) setRunningStage(key, stage, node string) {
	o.statusMu.Lock()
	defer o.statusMu.Unlock()
	rt, ok := o.running[key]
	if !ok {
		return
	}
	rt.Stage = stage
	rt.Node = node
	o.running[key] = rt
}

// setRunningNode updates only the node of a running task; used when a stage
// falls back to the other node's agent mid-stage. A no-op for unknown keys.
func (o *orchestrator) setRunningNode(key, node string) {
	o.statusMu.Lock()
	defer o.statusMu.Unlock()
	rt, ok := o.running[key]
	if !ok {
		return
	}
	rt.Node = node
	o.running[key] = rt
}

// clearRunning removes a task from the running set. processIssue defers it, so
// every exit path (success, failure, pause, panic-free unwind) clears the
// entry.
func (o *orchestrator) clearRunning(key string) {
	o.statusMu.Lock()
	defer o.statusMu.Unlock()
	delete(o.running, key)
}

// isRunning reports whether the task owner/repo#index is currently registered
// as running. cleanupClosedPR uses it to leave a running task's workspace
// intact: Gitea delivers the pull_request closed webhook right after the
// auto-merge call returns, racing finalize's upstream delivery, which runs git
// inside that workspace. The pipeline owns workspace removal on its exit paths.
func (o *orchestrator) isRunning(owner, repo string, index int64) bool {
	o.statusMu.Lock()
	defer o.statusMu.Unlock()
	_, ok := o.running[fmt.Sprintf("%s/%s#%d", owner, repo, index)]
	return ok
}

// handleStatus reports the factory state as JSON: which tasks are running and
// at which stage/node, how many tasks are queued and whether the orchestrator
// is draining (shutting down). Sorted by owner/repo/index so repeated calls
// are deterministic.
func (o *orchestrator) handleStatus(w http.ResponseWriter, _ *http.Request) {
	o.statusMu.Lock()
	running := make([]runningTask, 0, len(o.running))
	for _, rt := range o.running {
		running = append(running, rt)
	}
	o.statusMu.Unlock()
	sort.Slice(running, func(i, j int) bool {
		if running[i].Owner != running[j].Owner {
			return running[i].Owner < running[j].Owner
		}
		if running[i].Repo != running[j].Repo {
			return running[i].Repo < running[j].Repo
		}
		return running[i].Index < running[j].Index
	})
	resp := statusResponse{
		Idle:     len(running) == 0,
		Running:  running,
		Queued:   len(o.taskQueue),
		Draining: o.draining.Load(),
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	_ = json.NewEncoder(w).Encode(resp)
}
