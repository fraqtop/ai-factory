package main

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// issueWebhookPayload builds a signed-friendly "issues" (labeled) payload that
// carries ai-ready (and optionally ai-simple) on owner/repo#index.
func issueWebhookPayload(owner, repo string, index int64, withSimple bool) string {
	labels := `[{"id": 1, "name": "ai-ready"}]`
	if withSimple {
		labels = `[{"id": 1, "name": "ai-ready"}, {"id": 2, "name": "ai-simple"}]`
	}
	return fmt.Sprintf(`{
		"action": "label_updated",
		"issue": {"number": %d, "title": "Issue %d", "body": "desc", "labels": %s},
		"label": {"id": 1, "name": "ai-ready"},
		"repository": {"name": %q, "owner": {"username": %q}}
	}`, index, index, labels, repo, owner)
}

// issueLabelsPayload builds a signed-friendly "label_updated" issues payload
// carrying an arbitrary label set (a raw JSON array literal) on owner/repo#index.
func issueLabelsPayload(owner, repo string, index int64, labels string) string {
	return fmt.Sprintf(`{
		"action": "label_updated",
		"issue": {"number": %d, "title": "Issue %d", "body": "desc", "labels": %s},
		"repository": {"name": %q, "owner": {"username": %q}}
	}`, index, index, labels, repo, owner)
}

// drainTask pops the single queued task from o.taskQueue, failing on timeout.
func drainTask(t *testing.T, o *orchestrator) task {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		if tk, ok := o.taskQueue.pop(); ok {
			return tk
		}
		select {
		case <-o.taskQueue.notifyCh():
		case <-deadline:
			t.Fatal("no task queued")
		}
	}
}

func postIssue(t *testing.T, o *orchestrator, owner, repo string, index int64, withSimple bool) int {
	t.Helper()
	body := issueWebhookPayload(owner, repo, index, withSimple)
	rec := postWebhook(o, "issues", signPayload([]byte(body)), body)
	return rec.Code
}

// startWorker launches a pipeline worker tracked by o.workersWg and returns a
// cancel func. Cancelling the context lets the worker exit once any in-flight
// task completes (mirroring main()'s shutdown), so workersWg.Wait() returns.
func startWorker(o *orchestrator) context.CancelFunc {
	ctx, cancel := context.WithCancel(context.Background())
	o.workersWg.Go(func() { o.runWorker(ctx) })
	return cancel
}

// TestLoadConfigMaxConcurrentTasks checks MAX_CONCURRENT_TASKS parsing and the
// clamp of invalid/zero/negative values back to the default of 1.
func TestLoadConfigMaxConcurrentTasks(t *testing.T) {
	cases := []struct {
		name string
		env  string
		want int
	}{
		{"unset defaults to 1", "", 1},
		{"valid", "4", 4},
		{"one", "1", 1},
		{"zero defaults", "0", 1},
		{"negative defaults", "-3", 1},
		{"garbage defaults", "abc", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Setenv("MAX_CONCURRENT_TASKS", c.env)
			if got := loadConfig().MaxConcurrentTasks; got != c.want {
				t.Errorf("MaxConcurrentTasks = %d, want %d", got, c.want)
			}
		})
	}
}

// TestQueueSerializesTasks is the PLAN-mandated check: at MAX_CONCURRENT_TASKS=1
// three concurrently-posted tasks run strictly one at a time in FIFO order.
func TestQueueSerializesTasks(t *testing.T) {
	o := newTestOrchestrator(t)
	o.cfg.MaxConcurrentTasks = 1

	var running, maxConcurrent atomic.Int64
	order := make(chan string, 3)
	o.processTask = func(t task) taskOutcome {
		r := running.Add(1)
		for {
			m := maxConcurrent.Load()
			if r <= m || maxConcurrent.CompareAndSwap(m, r) {
				break
			}
		}
		time.Sleep(20 * time.Millisecond)
		running.Add(-1)
		order <- t.key
		return outcomeNone
	}

	// Post 3 distinct issues; all must be accepted (202) and queued.
	for _, idx := range []int64{7, 8, 9} {
		if code := postIssue(t, o, "fraq", "demo", idx, false); code != http.StatusAccepted {
			t.Fatalf("issue #%d: got %d, want 202", idx, code)
		}
	}

	// Start a single worker; it must drain the queue strictly one at a time.
	cancel := startWorker(o)

	want := []string{"fraq/demo#7", "fraq/demo#8", "fraq/demo#9"}
	got := make([]string, 0, 3)
	for len(got) < len(want) {
		select {
		case k := <-order:
			got = append(got, k)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for tasks; got %d", len(got))
		}
	}
	cancel()
	o.workersWg.Wait()

	if maxConcurrent.Load() != 1 {
		t.Errorf("maxConcurrent = %d, want 1 (tasks must run strictly sequentially)", maxConcurrent.Load())
	}
	if !slices.Equal(got, want) {
		t.Errorf("FIFO order = %v, want %v", got, want)
	}
}

// TestQueueParallelUpToN asserts that with N workers up to N tasks run
// concurrently, and never more than N.
func TestQueueParallelUpToN(t *testing.T) {
	const n = 2
	o := newTestOrchestrator(t)
	o.cfg.MaxConcurrentTasks = n

	var running, maxConcurrent atomic.Int64
	release := make(chan struct{})
	o.processTask = func(t task) taskOutcome {
		running.Add(1)
		for {
			m := maxConcurrent.Load()
			if running.Load() <= m || maxConcurrent.CompareAndSwap(m, running.Load()) {
				break
			}
		}
		<-release // block so two workers stay concurrently in-flight
		running.Add(-1)
		return outcomeNone
	}

	const total = 4
	for idx := range total {
		if code := postIssue(t, o, "fraq", "demo", int64(100+idx), false); code != http.StatusAccepted {
			t.Fatalf("issue #%d: got %d, want 202", idx, code)
		}
	}
	var cancels []context.CancelFunc
	for range n {
		cancels = append(cancels, startWorker(o))
	}

	// Wait until both workers are in their task (blocked on the barrier), then
	// release them so the remaining tasks drain.
	deadline := time.After(5 * time.Second)
	for running.Load() < int64(n) {
		select {
		case <-deadline:
			t.Fatalf("only %d of %d workers started", running.Load(), n)
		case <-time.After(5 * time.Millisecond):
		}
	}
	close(release)
	for _, c := range cancels {
		c()
	}
	o.workersWg.Wait()

	if maxConcurrent.Load() != int64(n) {
		t.Errorf("maxConcurrent = %d, want %d", maxConcurrent.Load(), n)
	}
	if maxConcurrent.Load() > int64(n) {
		t.Errorf("maxConcurrent exceeded N: got %d, want <= %d", maxConcurrent.Load(), n)
	}
}

// TestDedupWhileQueued asserts dedup is marked at enqueue time: posting the same
// issue twice yields two 202s, a single queued task, and a held dedup key.
func TestDedupWhileQueued(t *testing.T) {
	o := newTestOrchestrator(t)
	o.cfg.MaxConcurrentTasks = 1

	if code := postIssue(t, o, "fraq", "demo", 7, false); code != http.StatusAccepted {
		t.Fatalf("first post: got %d, want 202", code)
	}
	if code := postIssue(t, o, "fraq", "demo", 7, false); code != http.StatusAccepted {
		t.Fatalf("second post (duplicate): got %d, want 202", code)
	}

	if n := o.taskQueue.len(); n != 1 {
		t.Errorf("len(taskQueue) = %d, want 1 (dedup while queued)", n)
	}
	if o.store.try("fraq/demo#7") {
		t.Error("store.try(fraq/demo#7) should still be false (key held by queued task)")
	}
}

// TestQueuedCommentPosted asserts a queued comment is posted for a task that
// finds the slot busy, and NOT for a task that finds a free slot.
func TestQueuedCommentPosted(t *testing.T) {
	commentIndex := func(path string) (int64, bool) {
		parts := strings.Split(path, "/")
		if len(parts) < 2 || parts[len(parts)-1] != "comments" {
			return 0, false
		}
		idx, err := strconv.ParseInt(parts[len(parts)-2], 10, 64)
		if err != nil {
			return 0, false
		}
		return idx, true
	}

	t.Run("second task while slot busy posts queued comment", func(t *testing.T) {
		var commentFor atomic.Int64
		fake := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/comments") {
				if idx, ok := commentIndex(r.URL.Path); ok {
					commentFor.Store(idx)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusCreated)
				_, _ = w.Write([]byte(`{"id": 1}`))
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer fake.Close()

		o := newTestOrchestratorWithGitea(t, fake.URL)
		o.cfg.MaxConcurrentTasks = 1

		started7 := make(chan struct{})
		release := make(chan struct{})
		o.processTask = func(t task) taskOutcome {
			if t.index == 7 {
				close(started7)
			}
			<-release
			return outcomeNone
		}

		cancel := startWorker(o)

		if code := postIssue(t, o, "fraq", "demo", 7, false); code != http.StatusAccepted {
			t.Fatalf("issue #7: got %d, want 202", code)
		}
		select {
		case <-started7:
		case <-time.After(5 * time.Second):
			t.Fatal("task #7 never started")
		}

		if code := postIssue(t, o, "fraq", "demo", 8, false); code != http.StatusAccepted {
			t.Fatalf("issue #8: got %d, want 202", code)
		}

		idx := waitComment(&commentFor, 5*time.Second)
		if idx == 0 {
			t.Fatal("no queued comment posted for issue #8")
		}
		if idx != 8 {
			t.Errorf("queued comment posted for issue %d, want 8", idx)
		}

		close(release)
		cancel()
		o.workersWg.Wait()
	})

	t.Run("first task with free slot posts no comment", func(t *testing.T) {
		var captured atomic.Int64
		fake := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && strings.Contains(r.URL.Path, "/comments") {
				captured.Add(1)
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer fake.Close()

		o := newTestOrchestratorWithGitea(t, fake.URL)
		o.cfg.MaxConcurrentTasks = 1
		o.processTask = func(t task) taskOutcome { return outcomeNone } // completes immediately, no block

		cancel := startWorker(o)

		if code := postIssue(t, o, "fraq", "demo", 7, false); code != http.StatusAccepted {
			t.Fatalf("issue #7: got %d, want 202", code)
		}
		cancel()
		o.workersWg.Wait()

		if captured.Load() != 0 {
			t.Errorf("queued comment posted for first task with a free slot: %d captures", captured.Load())
		}
	})
}

// waitComment polls v until it is non-zero or the deadline elapses, returning
// the first observed non-zero value.
func waitComment(v *atomic.Int64, timeout time.Duration) int64 {
	deadline := time.After(timeout)
	for v.Load() == 0 {
		select {
		case <-deadline:
			return 0
		case <-time.After(5 * time.Millisecond):
		}
	}
	return v.Load()
}

// TestQueueFullReturns503 asserts that once the buffer is full, the next distinct
// issue is rejected with 503 and its dedup key is released.
func TestQueueFullReturns503(t *testing.T) {
	o := newTestOrchestrator(t)
	o.cfg.MaxConcurrentTasks = 1

	for idx := range taskQueueBuffer {
		if code := postIssue(t, o, "fraq", "demo", int64(idx), false); code != http.StatusAccepted {
			t.Fatalf("issue #%d: got %d, want 202", idx, code)
		}
	}
	if n := o.taskQueue.len(); n != taskQueueBuffer {
		t.Fatalf("len(taskQueue) = %d, want %d", n, taskQueueBuffer)
	}

	// 101st distinct issue: queue is full -> 503 and dedup key released.
	if code := postIssue(t, o, "fraq", "demo", 9999, false); code != http.StatusServiceUnavailable {
		t.Fatalf("101st issue: got %d, want 503", code)
	}
	if !o.store.try("fraq/demo#9999") {
		t.Error("dedup key for 503'd task should have been released")
	}
}

// TestShutdownDrainsAndRejects mimics main(): an in-flight task runs to
// completion, queued tasks are dropped (not run), and new tasks are rejected
// with 503 once draining starts.
func TestShutdownDrainsAndRejects(t *testing.T) {
	o := newTestOrchestrator(t)
	o.cfg.MaxConcurrentTasks = 1

	var done atomic.Int64
	started7 := make(chan struct{})
	release := make(chan struct{})
	o.processTask = func(t task) taskOutcome {
		if t.index == 7 {
			close(started7)
		}
		<-release // block all tasks until released
		done.Add(1)
		return outcomeNone
	}

	ctx, cancel := context.WithCancel(context.Background())
	o.workersWg.Go(func() { o.runWorker(ctx) })

	if code := postIssue(t, o, "fraq", "demo", 7, false); code != http.StatusAccepted {
		t.Fatalf("issue #7: got %d, want 202", code)
	}
	select {
	case <-started7:
	case <-time.After(5 * time.Second):
		t.Fatal("task #7 never started")
	}

	// Post #8 and #9; they queue behind the busy slot.
	for _, idx := range []int64{8, 9} {
		if code := postIssue(t, o, "fraq", "demo", idx, false); code != http.StatusAccepted {
			t.Fatalf("issue #%d: got %d, want 202", idx, code)
		}
	}
	if n := o.taskQueue.len(); n != 2 {
		t.Fatalf("len(taskQueue) = %d, want 2 (tasks #8,#9 queued)", n)
	}

	// Mimic main: shutdown requested.
	cancel()
	o.draining.Store(true)

	// New issue task while draining -> 503 (and its dedup key must not be held).
	if code := postIssue(t, o, "fraq", "demo", 10, false); code != http.StatusServiceUnavailable {
		t.Fatalf("issue #10 while draining: got %d, want 503", code)
	}
	if !o.store.try("fraq/demo#10") {
		t.Error("dedup key for a 503'd draining task must not be held")
	}

	// Let the in-flight task #7 finish; the worker must not pick up #8/#9.
	close(release)
	o.workersWg.Wait()

	if done.Load() != 1 {
		t.Fatalf("done = %d, want 1 (only #7 should complete; #8/#9 dropped)", done.Load())
	}

	// Queue still holds #8/#9; drop them and release their dedup keys.
	if n := o.taskQueue.len(); n != 2 {
		t.Fatalf("len(taskQueue) before drop = %d, want 2", n)
	}
	var wg sync.WaitGroup
	o.dropQueuedTasks(&wg)
	wg.Wait() // let the notifyDropped goroutines finish before the test ends
	if n := o.taskQueue.len(); n != 0 {
		t.Errorf("len(taskQueue) after drop = %d, want 0", n)
	}
	if !o.store.try("fraq/demo#8") || !o.store.try("fraq/demo#9") {
		t.Error("dedup keys for dropped tasks should be released")
	}
}

// TestAiSimpleTriggersPipeline asserts an issue carrying ONLY ai-simple (no
// ai-ready) queues exactly one task with skipArchitect=true, routing it straight
// to the coder instead of being dropped.
func TestAiSimpleTriggersPipeline(t *testing.T) {
	o := newTestOrchestrator(t)
	body := issueLabelsPayload("fraq", "demo", 7, `[{"id": 2, "name": "ai-simple"}]`)
	rec := postWebhook(o, "issues", signPayload([]byte(body)), body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("ai-simple only: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
	}
	if n := o.taskQueue.len(); n != 1 {
		t.Fatalf("len(taskQueue) = %d, want 1", n)
	}
	// The dedup key must be held while the task sits in the queue.
	if o.store.try("fraq/demo#7") {
		t.Error("dedup key should be held while queued")
	}
	task := drainTask(t, o)
	if !task.skipArchitect {
		t.Error("task should have skipArchitect=true for ai-simple only")
	}
	if task.index != 7 {
		t.Errorf("task.index = %d, want 7", task.index)
	}
	if n := o.taskQueue.len(); n != 0 {
		t.Errorf("len(taskQueue) after drain = %d, want 0", n)
	}
}

// TestNoTriggerLabelDropped asserts an issue with no trigger label (neither
// ai-ready nor ai-simple) is dropped with 200, nothing is queued, and no dedup
// key is held.
func TestNoTriggerLabelDropped(t *testing.T) {
	o := newTestOrchestrator(t)
	body := issueLabelsPayload("fraq", "demo", 7, `[{"id": 3, "name": "bug"}]`)
	rec := postWebhook(o, "issues", signPayload([]byte(body)), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("no trigger label: got %d, want 200 (dropped)", rec.Code)
	}
	if n := o.taskQueue.len(); n != 0 {
		t.Errorf("len(taskQueue) = %d, want 0", n)
	}
	if !o.store.try("fraq/demo#7") {
		t.Error("dedup key must not be held for a dropped webhook")
	}
}

// TestAiSimpleWithInProgressDropped asserts ai-simple does not override the
// in-progress guard: an issue carrying both ai-simple and ai-in-progress is
// dropped with 200 and nothing is queued.
func TestAiSimpleWithInProgressDropped(t *testing.T) {
	o := newTestOrchestrator(t)
	body := issueLabelsPayload("fraq", "demo", 7, `[{"id": 2, "name": "ai-simple"}, {"id": 4, "name": "ai-in-progress"}]`)
	rec := postWebhook(o, "issues", signPayload([]byte(body)), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("ai-simple + ai-in-progress: got %d, want 200 (dropped)", rec.Code)
	}
	if n := o.taskQueue.len(); n != 0 {
		t.Errorf("len(taskQueue) = %d, want 0", n)
	}
	// The task was dropped before queuing, so no dedup key is held.
	if !o.store.try("fraq/demo#7") {
		t.Error("dedup key must not be held for a dropped webhook")
	}
}

// TestSkipArchitectFlag asserts skipArchitect tracks the ai-simple label: false
// for ai-ready alone, true when ai-simple is also present.
func TestSkipArchitectFlag(t *testing.T) {
	t.Run("ai-ready only", func(t *testing.T) {
		o := newTestOrchestrator(t)
		if code := postIssue(t, o, "fraq", "demo", 7, false); code != http.StatusAccepted {
			t.Fatalf("post: got %d, want 202", code)
		}
		if task := drainTask(t, o); task.skipArchitect {
			t.Error("skipArchitect should be false for ai-ready only")
		}
	})
	t.Run("ai-ready + ai-simple", func(t *testing.T) {
		o := newTestOrchestrator(t)
		if code := postIssue(t, o, "fraq", "demo", 7, true); code != http.StatusAccepted {
			t.Fatalf("post: got %d, want 202", code)
		}
		if task := drainTask(t, o); !task.skipArchitect {
			t.Error("skipArchitect should be true for ai-ready + ai-simple")
		}
	})
}

// TestPriorityRevisionsRunBeforeNewTasks asserts that with a single worker,
// revision tasks (isRevision) run ahead of any backlog of new tasks while each
// lane stays strict FIFO (issue #47).
func TestPriorityRevisionsRunBeforeNewTasks(t *testing.T) {
	o := newTestOrchestrator(t)
	o.cfg.MaxConcurrentTasks = 1

	// #1, #2 new; #3, #4 revisions; #5 new — enqueued in that order.
	for _, tk := range []task{
		{key: "fraq/demo#1", owner: "fraq", repo: "demo", index: 1},
		{key: "fraq/demo#2", owner: "fraq", repo: "demo", index: 2},
		{key: "fraq/demo#3", owner: "fraq", repo: "demo", index: 3, isRevision: true},
		{key: "fraq/demo#4", owner: "fraq", repo: "demo", index: 4, isRevision: true},
		{key: "fraq/demo#5", owner: "fraq", repo: "demo", index: 5},
	} {
		if !o.taskQueue.tryEnqueue(tk) {
			t.Fatalf("enqueue %s: queue rejected the task", tk.key)
		}
	}

	order := make(chan string, 5)
	o.processTask = func(tk task) taskOutcome {
		order <- tk.key
		return outcomeNone
	}
	cancel := startWorker(o)
	defer func() {
		cancel()
		o.workersWg.Wait()
	}()

	want := []string{"fraq/demo#3", "fraq/demo#4", "fraq/demo#1", "fraq/demo#2", "fraq/demo#5"}
	got := make([]string, 0, len(want))
	for len(got) < len(want) {
		select {
		case k := <-order:
			got = append(got, k)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for tasks; got %v, want %v", got, want)
		}
	}
	if !slices.Equal(got, want) {
		t.Errorf("priority order = %v, want %v", got, want)
	}
}

// TestPriorityQueueCapacityMixed asserts the taskQueueBuffer cap is shared
// across both lanes: a mixed fill of new tasks and revisions rejects the
// (taskQueueBuffer+1)-th task of either class, and the webhook path returns
// 503 while releasing the dedup key.
func TestPriorityQueueCapacityMixed(t *testing.T) {
	o := newTestOrchestrator(t)

	// Fill with an odd mix: even indices are revisions, odd ones are new tasks.
	for i := range taskQueueBuffer {
		tk := task{key: fmt.Sprintf("fraq/demo#%d", i), owner: "fraq", repo: "demo", index: int64(i), isRevision: i%2 == 0}
		if !o.taskQueue.tryEnqueue(tk) {
			t.Fatalf("fill task #%d rejected before capacity", i)
		}
	}
	if n := o.taskQueue.len(); n != taskQueueBuffer {
		t.Fatalf("len(taskQueue) = %d, want %d", n, taskQueueBuffer)
	}
	// One more task of either class must be rejected.
	if o.taskQueue.tryEnqueue(task{key: "fraq/demo#rev", isRevision: true}) {
		t.Error("revision accepted into a full queue")
	}
	if o.taskQueue.tryEnqueue(task{key: "fraq/demo#new"}) {
		t.Error("new task accepted into a full queue")
	}

	// Webhook path on the full queue: 503 and the dedup key released.
	if code := postIssue(t, o, "fraq", "demo", 9999, false); code != http.StatusServiceUnavailable {
		t.Fatalf("issue #9999 on full queue: got %d, want 503", code)
	}
	if !o.store.try("fraq/demo#9999") {
		t.Error("dedup key for 503'd task should have been released")
	}
}
