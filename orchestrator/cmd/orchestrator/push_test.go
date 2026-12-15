package main

import (
	"context"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// pushPayloadJSON builds a Gitea "push" event payload for ref/owner/repo.
func pushPayloadJSON(ref, owner, repo string) string {
	return fmt.Sprintf(`{
		"ref": %q,
		"repository": {"name": %q, "owner": {"login": %q}}
	}`, ref, repo, owner)
}

// postPush posts a signed "push" webhook through the full dispatch path.
func postPush(t *testing.T, o *orchestrator, ref, owner, repo string) int {
	t.Helper()
	body := pushPayloadJSON(ref, owner, repo)
	return postWebhook(o, "push", signPayload([]byte(body)), body).Code
}

// TestPushIgnoredNonMain asserts a push to a non-main ref is ignored (200) and
// never triggers a re-index.
func TestPushIgnoredNonMain(t *testing.T) {
	o := newTestOrchestrator(t)
	var calls atomic.Int64
	o.reindexFn = func(ctx context.Context, owner, repo string) { calls.Add(1) }

	if code := postPush(t, o, "refs/heads/feature/x", "fraq", "demo"); code != http.StatusOK {
		t.Fatalf("non-main push: got %d, want 200 (ignored)", code)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("reindexFn called %d times for a non-main push, want 0", n)
	}
}

// TestPushTriggersReindex asserts a push to refs/heads/main triggers a
// background re-index (202) exactly once.
func TestPushTriggersReindex(t *testing.T) {
	o := newTestOrchestrator(t)
	done := make(chan struct{})
	o.reindexFn = func(ctx context.Context, owner, repo string) { close(done) }

	if code := postPush(t, o, "refs/heads/main", "fraq", "demo"); code != http.StatusAccepted {
		t.Fatalf("main push: got %d, want 202", code)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("re-index was not triggered by a push to main")
	}
	// Wait for the background re-index goroutine (and its deferred dedup release)
	// to finish deterministically instead of sleeping.
	reindexDone := make(chan struct{})
	go func() { o.reindexWg.Wait(); close(reindexDone) }()
	select {
	case <-reindexDone:
	case <-time.After(5 * time.Second):
		t.Fatal("re-index goroutine did not complete")
	}
}

// TestPushDedupWhileReindexing asserts a second push to main while a re-index is
// already running is deduped (200) and does not start a second re-index.
func TestPushDedupWhileReindexing(t *testing.T) {
	o := newTestOrchestrator(t)
	var calls atomic.Int64
	o.reindexFn = func(ctx context.Context, owner, repo string) { calls.Add(1) }

	// Simulate an in-flight re-index by holding the dedup key.
	if !o.store.try("reindex:fraq/demo") {
		t.Fatal("failed to seed dedup key")
	}

	if code := postPush(t, o, "refs/heads/main", "fraq", "demo"); code != http.StatusOK {
		t.Fatalf("push while re-indexing: got %d, want 200 (deduped)", code)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("reindexFn called %d times while a re-index was running, want 0", n)
	}
}

// TestPushRejectedWhileDraining asserts a push to main is rejected with 503 once
// shutdown has started.
func TestPushRejectedWhileDraining(t *testing.T) {
	o := newTestOrchestrator(t)
	var calls atomic.Int64
	o.reindexFn = func(ctx context.Context, owner, repo string) { calls.Add(1) }
	o.draining.Store(true)

	if code := postPush(t, o, "refs/heads/main", "fraq", "demo"); code != http.StatusServiceUnavailable {
		t.Fatalf("push while draining: got %d, want 503", code)
	}
	if n := calls.Load(); n != 0 {
		t.Errorf("reindexFn called %d times while draining, want 0", n)
	}
}
