package main

import (
	"net/http"
	"net/http/httptest"
	"path"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// commentIndex extracts the issue number from a comment POST path of the form
// /repos/{owner}/{repo}/issues/{index}/comments.
func commentIndex(urlPath string) (int64, bool) {
	parts := strings.Split(urlPath, "/")
	if len(parts) < 1 || parts[len(parts)-1] != "comments" {
		return 0, false
	}
	idx, err := strconv.ParseInt(path.Base(parts[len(parts)-2]), 10, 64)
	if err != nil {
		return 0, false
	}
	return idx, true
}

// TestDropQueuedTasksPostsComments asserts that after shutdown, dropQueuedTasks
// posts a best-effort "dropped" comment for each queued task (the M1/notify path).
func TestDropQueuedTasksPostsComments(t *testing.T) {
	comments := make(chan int64, 4)
	fake := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/comments") {
			if idx, ok := commentIndex(r.URL.Path); ok {
				comments <- idx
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
	// Two tasks waiting in the queue at shutdown.
	o.taskQueue.tryEnqueue(task{key: "fraq/demo#8", owner: "fraq", repo: "demo", index: 8})
	o.taskQueue.tryEnqueue(task{key: "fraq/demo#9", owner: "fraq", repo: "demo", index: 9})

	var wg sync.WaitGroup
	done := make(chan struct{})
	go func() {
		o.dropQueuedTasks(&wg)
		close(done)
	}()

	// dropQueuedTasks must return promptly (notifications run in tracked
	// goroutines), then wg.Wait() lets the in-flight comments complete.
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("dropQueuedTasks did not return within deadline")
	}
	wg.Wait()

	if o.taskQueue.len() != 0 {
		t.Errorf("queue not drained: %d remaining", o.taskQueue.len())
	}
	got := map[int64]bool{}
	deadline := time.After(5 * time.Second)
	for len(got) < 2 {
		select {
		case idx := <-comments:
			got[idx] = true
		case <-deadline:
			t.Fatal("timed out waiting for drop comments")
		}
	}
	if !got[8] || !got[9] {
		t.Errorf("drop comments captured for %v, want {8, 9}", got)
	}
}

// TestDropQueuedTasksBoundedWhenUnreachable asserts the notification path never
// hangs shutdown: with an unreachable Gitea, dropQueuedTasks still returns within
// the bounded deadline (the per-client timeout, not an unbounded block).
func TestDropQueuedTasksBoundedWhenUnreachable(t *testing.T) {
	o := newTestOrchestrator(t) // GiteaURL is unreachable on purpose
	o.taskQueue.tryEnqueue(task{key: "fraq/demo#8", owner: "fraq", repo: "demo", index: 8})
	o.taskQueue.tryEnqueue(task{key: "fraq/demo#9", owner: "fraq", repo: "demo", index: 9})

	var wg sync.WaitGroup
	done := make(chan struct{})
	start := time.Now()
	go func() {
		o.dropQueuedTasks(&wg)
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("dropQueuedTasks hung with unreachable Gitea (deadline not honored)")
	}
	wg.Wait()
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("dropQueuedTasks took %v; must be bounded well under the 10s shutdown deadline", elapsed)
	}
	if o.taskQueue.len() != 0 {
		t.Errorf("queue not drained: %d remaining", o.taskQueue.len())
	}
}
