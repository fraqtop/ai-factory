package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
)

// decodeStatus reads a handleStatus response body into a statusResponse.
func decodeStatus(t *testing.T, rec *httptest.ResponseRecorder) statusResponse {
	t.Helper()
	var resp statusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode status response %q: %v", rec.Body.String(), err)
	}
	return resp
}

func getStatus(o *orchestrator) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	o.handleStatus(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	return rec
}

// TestHandleStatusIdle asserts a fresh orchestrator reports idle with no
// running tasks, no queue and no draining.
func TestHandleStatusIdle(t *testing.T) {
	o := newTestOrchestrator(t)
	resp := decodeStatus(t, getStatus(o))
	if !resp.Idle {
		t.Errorf("idle = false, want true")
	}
	if len(resp.Running) != 0 {
		t.Errorf("running = %v, want empty", resp.Running)
	}
	if resp.Queued != 0 {
		t.Errorf("queued = %d, want 0", resp.Queued)
	}
	if resp.Draining {
		t.Errorf("draining = true, want false")
	}
}

// TestHandleStatusRunningTask asserts setRunning/setRunningStage/setRunningNode
// are reflected in the endpoint and clearRunning removes the entry.
func TestHandleStatusRunningTask(t *testing.T) {
	o := newTestOrchestrator(t)
	tk := task{key: "fraq/demo#7", owner: "fraq", repo: "demo", index: 7, title: "Add feature", body: "b"}

	o.setRunning(tk, "preparing workspace", "")
	resp := decodeStatus(t, getStatus(o))
	if resp.Idle {
		t.Fatal("idle = true with a running task")
	}
	if len(resp.Running) != 1 {
		t.Fatalf("running = %d entries, want 1", len(resp.Running))
	}
	rt := resp.Running[0]
	if rt.Owner != "fraq" || rt.Repo != "demo" || rt.Index != 7 || rt.Title != "Add feature" {
		t.Errorf("running task = %+v, want fraq/demo#7", rt)
	}
	if rt.Stage != "preparing workspace" || rt.Node != "" {
		t.Errorf("stage/node = %q/%q, want %q/empty", rt.Stage, rt.Node, "preparing workspace")
	}
	if rt.Started.IsZero() {
		t.Error("started is zero, want a timestamp")
	}

	o.setRunningStage(tk.key, "coder (iteration 2, coder-mid)", nodeRTX)
	resp = decodeStatus(t, getStatus(o))
	if got := resp.Running[0]; got.Stage != "coder (iteration 2, coder-mid)" || got.Node != nodeRTX {
		t.Errorf("after setRunningStage = %+v, want coder stage on %s", got, nodeRTX)
	}

	o.setRunningNode(tk.key, nodeMac)
	resp = decodeStatus(t, getStatus(o))
	if got := resp.Running[0]; got.Node != nodeMac || got.Stage != "coder (iteration 2, coder-mid)" {
		t.Errorf("after setRunningNode = %+v, want node %s with stage kept", got, nodeMac)
	}

	o.clearRunning(tk.key)
	resp = decodeStatus(t, getStatus(o))
	if !resp.Idle || len(resp.Running) != 0 {
		t.Errorf("after clearRunning = %+v, want idle", resp)
	}
}

// TestSetRunningStageUnknownKey asserts stage/node updates for an unregistered
// key are no-ops (a finished task can never be resurrected).
func TestSetRunningStageUnknownKey(t *testing.T) {
	o := newTestOrchestrator(t)
	o.setRunningStage("no/such#1", "scout", nodeRTX)
	o.setRunningNode("no/such#1", nodeMac)
	resp := decodeStatus(t, getStatus(o))
	if !resp.Idle {
		t.Errorf("idle = false after updates to unknown key: %+v", resp.Running)
	}
}

// TestHandleStatusSorted asserts multiple running tasks come back ordered by
// owner, repo, index so repeated calls are deterministic.
func TestHandleStatusSorted(t *testing.T) {
	o := newTestOrchestrator(t)
	o.setRunning(task{key: "b/r#1", owner: "b", repo: "r", index: 1}, "scout", nodeRTX)
	o.setRunning(task{key: "a/z#9", owner: "a", repo: "z", index: 9}, "scout", nodeRTX)
	o.setRunning(task{key: "a/r#2", owner: "a", repo: "r", index: 2}, "coder", nodeRTX)
	o.setRunning(task{key: "a/r#10", owner: "a", repo: "r", index: 10}, "reviewer", nodeMac)

	resp := decodeStatus(t, getStatus(o))
	want := []string{"a/r#2", "a/r#10", "a/z#9", "b/r#1"}
	if len(resp.Running) != len(want) {
		t.Fatalf("running = %d entries, want %d", len(resp.Running), len(want))
	}
	for i, key := range want {
		rt := resp.Running[i]
		gotKey := rt.Owner + "/" + rt.Repo + "#" + strconv.FormatInt(rt.Index, 10)
		if gotKey != key {
			t.Errorf("running[%d] = %s, want %s", i, gotKey, key)
		}
	}
}

// TestHandleStatusQueuedAndDraining asserts the queue depth and the draining
// flag surface in the response.
func TestHandleStatusQueuedAndDraining(t *testing.T) {
	o := newTestOrchestrator(t)
	o.taskQueue <- task{key: "f/r#1", owner: "f", repo: "r", index: 1}
	o.taskQueue <- task{key: "f/r#2", owner: "f", repo: "r", index: 2}
	o.draining.Store(true)

	resp := decodeStatus(t, getStatus(o))
	if resp.Queued != 2 {
		t.Errorf("queued = %d, want 2", resp.Queued)
	}
	if !resp.Draining {
		t.Error("draining = false, want true")
	}
	if !resp.Idle {
		t.Error("idle = false with no running tasks")
	}
}

// TestProcessIssueClearsRunningOnBlockedExit asserts the deferred clearRunning
// fires even on processIssue's early-return paths: a task blocked by open
// dependencies must not linger in the running set.
func TestProcessIssueClearsRunningOnBlockedExit(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	fg.depsJSON[7] = `[{"number":12,"state":"open"}]`
	srv := httptest.NewServer(fg.handler())
	defer srv.Close()

	o := newDepTestOrchestrator(t, srv.URL)
	if _, err := o.processIssue(context.Background(), task{key: "f/r#7", owner: "f", repo: "r", index: 7, title: "title", body: "body"}); err != nil {
		t.Fatalf("processIssue: %v", err)
	}

	o.statusMu.Lock()
	n := len(o.running)
	o.statusMu.Unlock()
	if n != 0 {
		t.Errorf("running map has %d entries after blocked exit, want 0", n)
	}
}
