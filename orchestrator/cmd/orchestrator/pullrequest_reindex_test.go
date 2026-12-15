package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

// TestMergeReindexDedup asserts the merge-path re-index goes through the
// o.reindexFn seam (L5) and is deduplicated per repo: seeding the
// "reindex:<repo>" key makes a merged-PR webhook skip the re-index, while a free
// key lets the re-index run exactly once against the resolved owner/repo.
func TestMergeReindexDedup(t *testing.T) {
	const mergedPR = `{
		"action": "closed",
		"pull_request": {"merged": true, "head": {"ref": "ai/issue-9"}},
		"repository": {"name": "demo", "owner": {"login": "fraq"}}
	}`

	// Fake Gitea so cleanupClosedPR's DeleteRepoBranch call has something to hit.
	fake := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer fake.Close()

	t.Run("deduped when key already held", func(t *testing.T) {
		o := newTestOrchestratorWithGitea(t, fake.URL)
		var calls atomic.Int64
		o.reindexFn = func(ctx context.Context, owner, repo string) { calls.Add(1) }

		// Seed the repo re-index dedup key as if a re-index is already running.
		if !o.store.try("reindex:fraq/demo") {
			t.Fatal("failed to seed reindex dedup key")
		}

		if rec := postWebhook(o, "pull_request", signPayload([]byte(mergedPR)), mergedPR); rec.Code != http.StatusAccepted {
			t.Fatalf("merged PR webhook: got %d, want 202", rec.Code)
		}
		o.reindexWg.Wait()

		if calls.Load() != 0 {
			t.Errorf("reindexFn called %d times when dedup key held, want 0", calls.Load())
		}
	})

	t.Run("triggered when key free", func(t *testing.T) {
		o := newTestOrchestratorWithGitea(t, fake.URL)
		var calls atomic.Int64
		var gotOwner, gotRepo string
		o.reindexFn = func(ctx context.Context, owner, repo string) {
			calls.Add(1)
			gotOwner, gotRepo = owner, repo
		}

		if rec := postWebhook(o, "pull_request", signPayload([]byte(mergedPR)), mergedPR); rec.Code != http.StatusAccepted {
			t.Fatalf("merged PR webhook: got %d, want 202", rec.Code)
		}
		o.reindexWg.Wait()

		if calls.Load() != 1 {
			t.Errorf("reindexFn called %d times when key free, want 1", calls.Load())
		}
		if gotOwner != "fraq" || gotRepo != "demo" {
			t.Errorf("reindexFn owner/repo = %q/%q, want fraq/demo", gotOwner, gotRepo)
		}
	})
}
