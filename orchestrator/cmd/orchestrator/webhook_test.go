package main

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const testWebhookSecret = "test-webhook-secret"

// signPayload mirrors what Gitea sends: X-Gitea-Signature: sha256=<hex hmac>.
func signPayload(payload []byte) string {
	mac := hmac.New(sha256.New, []byte(testWebhookSecret))
	mac.Write(payload)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

const labeledPayload = `{
	"action": "label_updated",
	"issue": {"number": 7, "title": "Test issue", "body": "desc", "labels": [{"id": 1, "name": "ai-ready"}]},
	"label": {"id": 1, "name": "ai-ready"},
	"repository": {"name": "demo", "owner": {"username": "fraq"}}
}`

func newTestOrchestrator(t *testing.T) *orchestrator {
	t.Helper()
	o := &orchestrator{cfg: config{
		GiteaWebhookSecret: testWebhookSecret,
		GiteaURL:           "http://127.0.0.1:1", // unreachable on purpose
		GiteaToken:         "dummy-token",
		WorkspacesDir:      t.TempDir(),
	}}
	// Tests override processTask to observe queue behavior without a live Gitea.
	o.taskQueue = newPriorityTaskQueue(taskQueueBuffer)
	o.processTask = o.runTask
	// No-op re-index seam: the merge-path re-index must run cleanly rather than
	// call a nil func (which would panic and be recovered by the goroutine guard).
	o.reindexFn = func(context.Context, string, string) {}
	// Live reindexCtx: background re-index and notification goroutines select on it.
	o.reindexCtx, o.reindexCancel = context.WithCancel(context.Background())
	t.Cleanup(o.reindexCancel)
	return o
}

// newTestOrchestratorWithGitea builds an orchestrator pointed at a real (test)
// Gitea server, so cleanupClosedPR's HTTP calls reach it.
func newTestOrchestratorWithGitea(t *testing.T, giteaURL string) *orchestrator {
	t.Helper()
	o := &orchestrator{cfg: config{
		GiteaWebhookSecret: testWebhookSecret,
		GiteaURL:           giteaURL,
		GiteaToken:         "dummy-token",
		WorkspacesDir:      t.TempDir(),
	}}
	o.taskQueue = newPriorityTaskQueue(taskQueueBuffer)
	o.processTask = o.runTask
	// No-op re-index seam so the merge-path re-index runs cleanly instead of
	// calling a nil func (which would panic and be recovered by the guard).
	o.reindexFn = func(context.Context, string, string) {}
	// Live reindexCtx: background re-index and notification goroutines select on it.
	o.reindexCtx, o.reindexCancel = context.WithCancel(context.Background())
	t.Cleanup(o.reindexCancel)
	return o
}

func postWebhook(o *orchestrator, event, signature, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/webhook/gitea", strings.NewReader(body))
	req.Header.Set("X-Gitea-Event", event)
	if signature != "" {
		req.Header.Set("X-Gitea-Signature", signature)
	}
	rec := httptest.NewRecorder()
	o.handleWebhook(rec, req)
	return rec
}

func TestWebhookValidSignatureAccepted(t *testing.T) {
	o := newTestOrchestrator(t)
	rec := postWebhook(o, "issues", signPayload([]byte(labeledPayload)), labeledPayload)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("valid signed ai-ready webhook: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
	}
}

func TestWebhookValidSignatureIgnoredAction(t *testing.T) {
	o := newTestOrchestrator(t)
	body := strings.Replace(labeledPayload, `"label_updated"`, `"opened"`, 1)
	rec := postWebhook(o, "issues", signPayload([]byte(body)), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid signature with non-labeled action: got %d, want 200 (ignored)", rec.Code)
	}
}

func TestWebhookInvalidSignature(t *testing.T) {
	o := newTestOrchestrator(t)
	rec := postWebhook(o, "issues", "sha256=deadbeefdeadbeef", labeledPayload)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("invalid signature: got %d, want 401", rec.Code)
	}
}

func TestWebhookMissingSignature(t *testing.T) {
	o := newTestOrchestrator(t)
	rec := postWebhook(o, "issues", "", labeledPayload)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing signature: got %d, want 401", rec.Code)
	}
}

func TestWebhookUnknownEventIgnored(t *testing.T) {
	o := newTestOrchestrator(t)
	rec := postWebhook(o, "release", signPayload([]byte(labeledPayload)), labeledPayload)
	if rec.Code != http.StatusOK {
		t.Fatalf("unknown event: got %d, want 200 (ignored)", rec.Code)
	}
}

func TestWebhookAlreadyInProgress(t *testing.T) {
	o := newTestOrchestrator(t)
	body := strings.Replace(labeledPayload,
		`"labels": [{"id": 1, "name": "ai-ready"}]`,
		`"labels": [{"id": 1, "name": "ai-ready"}, {"id": 2, "name": "ai-in-progress"}]`, 1)
	rec := postWebhook(o, "issues", signPayload([]byte(body)), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("issue already in progress: got %d, want 200 (ignored)", rec.Code)
	}
}

func TestStoreDedup(t *testing.T) {
	s := &store{inFlight: make(map[string]bool)}
	if !s.try("fraq/demo#7") {
		t.Fatal("first try must succeed")
	}
	if s.try("fraq/demo#7") {
		t.Fatal("second concurrent try must be rejected")
	}
	s.release("fraq/demo#7")
	if !s.try("fraq/demo#7") {
		t.Fatal("try after release must succeed")
	}
}

func TestStripSignaturePrefix(t *testing.T) {
	if got := stripSignaturePrefix("sha256=abc123"); got != "abc123" {
		t.Errorf("got %q, want abc123", got)
	}
	if got := stripSignaturePrefix("abc123"); got != "abc123" {
		t.Errorf("got %q, want abc123 (no prefix)", got)
	}
}

// pull_request payloads. Gitea carries no typed webhook payload, so these mirror
// the real JSON shape the handler decodes.
const prClosedPayload = `{
	"action": "closed",
	"pull_request": {"merged": false, "head": {"ref": "ai/issue-7"}},
	"repository": {"name": "demo", "owner": {"login": "fraq"}}
}`

const prClosedMergePayload = `{
	"action": "closed",
	"pull_request": {"merged": true, "head": {"ref": "ai/issue-9"}},
	"repository": {"name": "demo", "owner": {"login": "fraq"}}
}`

const prClosedNonAiPayload = `{
	"action": "closed",
	"pull_request": {"merged": false, "head": {"ref": "feature/x"}},
	"repository": {"name": "demo", "owner": {"login": "fraq"}}
}`

const prOpenedPayload = `{
	"action": "opened",
	"pull_request": {"merged": false, "head": {"ref": "ai/issue-7"}},
	"repository": {"name": "demo", "owner": {"login": "fraq"}}
}`

func TestPullRequestClosedAccepted(t *testing.T) {
	o := newTestOrchestrator(t)
	rec := postWebhook(o, "pull_request", signPayload([]byte(prClosedPayload)), prClosedPayload)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("signed pull_request closed ai webhook: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
	}
}

func TestPullRequestClosedMergeAccepted(t *testing.T) {
	o := newTestOrchestrator(t)
	var calls atomic.Int64
	o.reindexFn = func(ctx context.Context, owner, repo string) { calls.Add(1) }

	rec := postWebhook(o, "pull_request", signPayload([]byte(prClosedMergePayload)), prClosedMergePayload)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("signed pull_request merged ai webhook: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
	}

	// Wait for the background re-index goroutine (and its deferred dedup release)
	// to finish deterministically, so this exercises the real merge path rather
	// than a nil-func panic recovered by the goroutine guard.
	done := make(chan struct{})
	go func() { o.reindexWg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("re-index goroutine did not complete")
	}
	if calls.Load() != 1 {
		t.Errorf("reindexFn called %d times for a merged PR, want 1", calls.Load())
	}
}

func TestPullRequestNonAiBranchIgnored(t *testing.T) {
	o := newTestOrchestrator(t)
	rec := postWebhook(o, "pull_request", signPayload([]byte(prClosedNonAiPayload)), prClosedNonAiPayload)
	if rec.Code != http.StatusOK {
		t.Fatalf("pull_request closed non-ai branch: got %d, want 200 (ignored)", rec.Code)
	}
}

func TestPullRequestNonClosedIgnored(t *testing.T) {
	o := newTestOrchestrator(t)
	rec := postWebhook(o, "pull_request", signPayload([]byte(prOpenedPayload)), prOpenedPayload)
	if rec.Code != http.StatusOK {
		t.Fatalf("pull_request non-closed event: got %d, want 200 (ignored)", rec.Code)
	}
}

func TestResolveOwner(t *testing.T) {
	cases := []struct {
		name     string
		login    string
		username string
		repoName string
		want     string
	}{
		{"login wins over username and name", "fraq", "alice", "Alice", "fraq"},
		{"login wins over name only", "fraq", "", "Alice", "fraq"},
		{"username over name (issue-style owner)", "", "alice", "Alice", "alice"},
		{"name fallback only", "", "", "Alice", "Alice"},
		{"empty", "", "", "", ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := resolveOwner(c.login, c.username, c.repoName); got != c.want {
				t.Errorf("resolveOwner(%q,%q,%q) = %q, want %q", c.login, c.username, c.repoName, got, c.want)
			}
		})
	}
}

func TestParseAiIssueBranch(t *testing.T) {
	cases := []struct {
		ref     string
		wantN   int64
		wantOK  bool
		wantErr bool
	}{
		{"ai/issue-7", 7, true, false},
		{"ai/issue-0", 0, true, false},
		{"ai/issue-99999", 99999, true, false},
		{"feature/x", 0, false, false},
		{"main", 0, false, false},
		{"ai/issue-", 0, false, true},
		{"ai/issue-abc", 0, false, true},
	}
	for _, c := range cases {
		t.Run(c.ref, func(t *testing.T) {
			n, ok, err := parseAiIssueBranch(c.ref)
			if ok != c.wantOK || (err != nil) != c.wantErr || (ok && n != c.wantN) {
				t.Errorf("parseAiIssueBranch(%q) = (%d, %v, err=%v), want (%d, %v, err=%v)",
					c.ref, n, ok, err != nil, c.wantN, c.wantOK, c.wantErr)
			}
		})
	}
}

func TestPrWebhookClassify(t *testing.T) {
	cases := []struct {
		action  string
		ref     string
		wantN   int64
		wantOK  bool
		wantErr bool
	}{
		{"closed", "ai/issue-7", 7, true, false},
		{"closed", "feature/x", 0, false, false},
		{"closed", "ai/issue-abc", 0, false, true},
		{"opened", "ai/issue-7", 0, false, false},
		{"reopened", "ai/issue-7", 0, false, false},
		{"", "ai/issue-7", 0, false, false},
	}
	for _, c := range cases {
		t.Run(c.action+"/"+c.ref, func(t *testing.T) {
			n, ok, err := prWebhookClassify(c.action, c.ref)
			if ok != c.wantOK || (err != nil) != c.wantErr || (ok && n != c.wantN) {
				t.Errorf("prWebhookClassify(%q,%q) = (%d, %v, err=%v), want (%d, %v, err=%v)",
					c.action, c.ref, n, ok, err != nil, c.wantN, c.wantOK, c.wantErr)
			}
		})
	}
}

// giteaVersionHandler answers the SDK's GET /api/v1/version probe (required
// before DeleteRepoBranch) with a recent-enough version, then delegates the
// rest to handle.
func giteaVersionHandler(handle http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/version" {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"version":"1.23.0"}`))
			return
		}
		handle(w, r)
	}
}

// TestPullRequestOwnerResolutionViaUsername drives handlePullRequest with an
// owner that has username+name but NO login (Gitea issue-style payload). The
// branch delete must target the resolved owner ("alice"), which guards against
// the login/name argument-order bug in resolveOwner.
func TestPullRequestOwnerResolutionViaUsername(t *testing.T) {
	const payload = `{
		"action": "closed",
		"pull_request": {"merged": false, "head": {"ref": "ai/issue-7"}},
		"repository": {"name": "demo", "owner": {"username": "alice", "name": "Alice Example"}}
	}`

	captured := make(chan string, 1)
	fake := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "branches/ai") {
			select {
			case captured <- r.URL.Path:
			default:
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer fake.Close()

	o := newTestOrchestratorWithGitea(t, fake.URL)
	rec := postWebhook(o, "pull_request", signPayload([]byte(payload)), payload)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("signed pull_request closed ai webhook: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
	}

	select {
	case path := <-captured:
		if !strings.Contains(path, "/repos/alice/demo") {
			t.Errorf("branch delete targeted wrong owner: %q", path)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for branch delete")
	}
}

// TestCleanupClosedPRSideEffects asserts cleanupClosedPR removes the workspace
// dir and issues a DELETE for the branch, and that a 404 is tolerated.
func TestCleanupClosedPRSideEffects(t *testing.T) {
	t.Run("deleted", func(t *testing.T) {
		var deleted atomic.Int32
		fake := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "branches/ai") {
				deleted.Add(1)
				w.WriteHeader(http.StatusNoContent) // 204 = success
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer fake.Close()

		o := newTestOrchestratorWithGitea(t, fake.URL)
		wsDir := workspaceDir(o.cfg.WorkspacesDir, "demo", 7)
		if err := os.MkdirAll(wsDir, 0o755); err != nil {
			t.Fatal(err)
		}

		o.cleanupClosedPR(context.Background(), "fraq", "demo", 7, "ai/issue-7", false)

		if _, err := os.Stat(wsDir); !os.IsNotExist(err) {
			t.Errorf("workspace dir %q was not removed", wsDir)
		}
		if deleted.Load() != 1 {
			t.Errorf("expected exactly one branch DELETE, got %d", deleted.Load())
		}
	})

	t.Run("already gone 404", func(t *testing.T) {
		var got404 atomic.Bool
		fake := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "branches/ai") {
				got404.Store(true)
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.WriteHeader(http.StatusOK)
		}))
		defer fake.Close()

		o := newTestOrchestratorWithGitea(t, fake.URL)
		// No workspace dir present; must not panic and must tolerate the 404.
		o.cleanupClosedPR(context.Background(), "fraq", "demo", 7, "ai/issue-7", false)

		if !got404.Load() {
			t.Error("expected a DELETE to the branch endpoint (404 path)")
		}
	})
}

// TestCleanupClosedPRKeepsRunningWorkspace asserts cleanupClosedPR must not
// remove the workspace while its task is still registered as running: the
// auto-merge pull_request closed webhook races finalize's upstream delivery,
// which runs git in that same workspace (removing it early failed #28's
// delivery with "chdir ...: no such file or directory"). Once the task is
// cleared from the running set, cleanup removes the workspace as before.
func TestCleanupClosedPRKeepsRunningWorkspace(t *testing.T) {
	fake := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "branches/ai") {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer fake.Close()

	o := newTestOrchestratorWithGitea(t, fake.URL)
	wsDir := workspaceDir(o.cfg.WorkspacesDir, "demo", 7)
	if err := os.MkdirAll(wsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	o.setRunning(task{key: "fraq/demo#7", owner: "fraq", repo: "demo", index: 7}, "finalizing", "")

	o.cleanupClosedPR(context.Background(), "fraq", "demo", 7, "ai/issue-7", false)
	if _, err := os.Stat(wsDir); err != nil {
		t.Fatalf("workspace dir %q removed while the task is still running: %v", wsDir, err)
	}

	// After processIssue clears the running entry (deferred clearRunning), the
	// fallback cleanup removes the leftover workspace.
	o.clearRunning("fraq/demo#7")
	o.cleanupClosedPR(context.Background(), "fraq", "demo", 7, "ai/issue-7", false)
	if _, err := os.Stat(wsDir); !os.IsNotExist(err) {
		t.Errorf("workspace dir %q not removed after the task stopped running (err=%v)", wsDir, err)
	}
}

// TestPullRequestMalformedPayload asserts an unparseable pull_request payload is
// rejected with 400.
func TestPullRequestMalformedPayload(t *testing.T) {
	o := newTestOrchestrator(t)
	rec := postWebhook(o, "pull_request", signPayload([]byte("{ not json")), "{ not json")
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("malformed pull_request payload: got %d, want 400", rec.Code)
	}
}

// TestPullRequestMissingRepoOwner asserts a parseable payload lacking repo/owner
// is rejected with 400.
func TestPullRequestMissingRepoOwner(t *testing.T) {
	const payload = `{
		"action": "closed",
		"pull_request": {"merged": false, "head": {"ref": "ai/issue-7"}},
		"repository": {"name": "", "owner": {"login": ""}}
	}`
	o := newTestOrchestrator(t)
	rec := postWebhook(o, "pull_request", signPayload([]byte(payload)), payload)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("missing repo/owner: got %d, want 400", rec.Code)
	}
}

// TestWebhookIgnoresBlockedIssue asserts a label_updated webhook for an issue
// carrying ai-blocked is acked with 200 without queueing: the dependency gate
// keeps the issue's original trigger label (here ai-simple) alongside
// ai-blocked, and re-queueing on that re-add would loop block → webhook →
// block forever. unblockDependents removes ai-blocked first, so the webhook
// that re-queues an unblocked issue never carries this label.
func TestWebhookIgnoresBlockedIssue(t *testing.T) {
	o := newTestOrchestrator(t)
	body := issueLabelsPayload("fraq", "demo", 7, `[{"id": 8, "name": "ai-blocked"}, {"id": 5, "name": "ai-simple"}]`)
	rec := postWebhook(o, "issues", signPayload([]byte(body)), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("blocked issue: got %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	if n := o.taskQueue.len(); n != 0 {
		t.Errorf("len(taskQueue) = %d, want 0", n)
	}
}

// TestWebhookIgnoresBlockedIssueWithAuto asserts the same ai-blocked guard
// covers issues whose preserved trigger is ai-auto: the re-add webhook must not
// re-queue the task while it is blocked.
func TestWebhookIgnoresBlockedIssueWithAuto(t *testing.T) {
	o := newTestOrchestrator(t)
	body := issueLabelsPayload("fraq", "demo", 7, `[{"id": 8, "name": "ai-blocked"}, {"id": 9, "name": "ai-auto"}]`)
	rec := postWebhook(o, "issues", signPayload([]byte(body)), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("blocked ai-auto issue: got %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	if n := o.taskQueue.len(); n != 0 {
		t.Errorf("len(taskQueue) = %d, want 0", n)
	}
}

// TestWebhookTriggerLabelsMapToTaskFlags asserts each of the four trigger labels
// queues a task with the right routing flags: ai-ready (full pipeline, human
// review), ai-simple (coder-only), ai-auto (full pipeline + auto-merge) and
// ai-simple-auto (coder-only + auto-merge).
func TestWebhookTriggerLabelsMapToTaskFlags(t *testing.T) {
	for _, tc := range []struct {
		name          string
		labels        string
		wantSkip      bool
		wantAutoMerge bool
	}{
		{"ai-ready", `[{"id": 1, "name": "ai-ready"}]`, false, false},
		{"ai-simple", `[{"id": 5, "name": "ai-simple"}]`, true, false},
		{"ai-auto", `[{"id": 9, "name": "ai-auto"}]`, false, true},
		{"ai-simple-auto", `[{"id": 10, "name": "ai-simple-auto"}]`, true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := newTestOrchestrator(t)
			body := issueLabelsPayload("fraq", "demo", 7, tc.labels)
			rec := postWebhook(o, "issues", signPayload([]byte(body)), body)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("got %d, want 202 (body %q)", rec.Code, rec.Body.String())
			}
			task := drainTask(t, o)
			if task.skipArchitect != tc.wantSkip || task.autoMerge != tc.wantAutoMerge {
				t.Errorf("task flags = (skipArchitect=%v, autoMerge=%v), want (%v, %v)",
					task.skipArchitect, task.autoMerge, tc.wantSkip, tc.wantAutoMerge)
			}
		})
	}
}

// TestWebhookPausedWithAutoLabelResumes asserts ai-paused together with a
// trigger label (ai-auto here) is a resume: the task is queued with its auto
// flags instead of being treated as a pause.
func TestWebhookPausedWithAutoLabelResumes(t *testing.T) {
	o := newTestOrchestrator(t)
	body := issueLabelsPayload("fraq", "demo", 7, `[{"id": 7, "name": "ai-paused"}, {"id": 9, "name": "ai-auto"}]`)
	rec := postWebhook(o, "issues", signPayload([]byte(body)), body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("paused+ai-auto resume: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
	}
	task := drainTask(t, o)
	if !task.autoMerge || task.skipArchitect {
		t.Errorf("resumed task flags = (skipArchitect=%v, autoMerge=%v), want (false, true)",
			task.skipArchitect, task.autoMerge)
	}
}

// TestWebhookPausedWithoutTriggerAborts asserts ai-paused with none of the four
// trigger labels is a pause: acked 200 and nothing queued.
func TestWebhookPausedWithoutTriggerAborts(t *testing.T) {
	o := newTestOrchestrator(t)
	body := issueLabelsPayload("fraq", "demo", 7, `[{"id": 7, "name": "ai-paused"}]`)
	rec := postWebhook(o, "issues", signPayload([]byte(body)), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("pause without trigger: got %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	if n := o.taskQueue.len(); n != 0 {
		t.Errorf("len(taskQueue) = %d, want 0", n)
	}
}

// TestWebhookPauseQueuedTaskIsDropped asserts a pause that lands while the task
// is still queued is honoured when a worker dequeues it: the pipeline never
// starts and the dedup key is released for a later resume.
func TestWebhookPauseQueuedTaskIsDropped(t *testing.T) {
	o := newTestOrchestrator(t)
	body := issueLabelsPayload("fraq", "demo", 7, `[{"id": 1, "name": "ai-ready"}]`)
	if rec := postWebhook(o, "issues", signPayload([]byte(body)), body); rec.Code != http.StatusAccepted {
		t.Fatalf("queue task: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
	}
	pauseBody := issueLabelsPayload("fraq", "demo", 7, `[{"id": 7, "name": "ai-paused"}]`)
	if rec := postWebhook(o, "issues", signPayload([]byte(pauseBody)), pauseBody); rec.Code != http.StatusOK {
		t.Fatalf("pause queued task: got %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}

	ran := make(chan struct{})
	o.processTask = func(task) taskOutcome {
		close(ran)
		return outcomeNone
	}
	cancel := startWorker(o)
	defer func() {
		cancel()
		o.workersWg.Wait()
	}()

	deadline := time.Now().Add(5 * time.Second)
	for o.taskQueue.len() > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if n := o.taskQueue.len(); n != 0 {
		t.Fatalf("len(taskQueue) = %d, want 0 (worker must drain the paused task)", n)
	}
	select {
	case <-ran:
		t.Error("paused queued task was processed")
	case <-time.After(100 * time.Millisecond):
	}
	if !o.store.try("fraq/demo#7") {
		t.Error("dedup key for the paused task was not released")
	}
}

// TestWebhookPauseQueuedTaskWithTriggerIsDropped asserts the real Gitea label
// set for pausing a queued issue — ai-paused still alongside the preserved
// trigger label (ai-ready here) — is treated as a pause while the task is
// tracked, not as a resume. The worker must drop it without running the
// pipeline and release the dedup key for a later resume.
func TestWebhookPauseQueuedTaskWithTriggerIsDropped(t *testing.T) {
	o := newTestOrchestrator(t)
	body := issueLabelsPayload("fraq", "demo", 7, `[{"id": 1, "name": "ai-ready"}]`)
	if rec := postWebhook(o, "issues", signPayload([]byte(body)), body); rec.Code != http.StatusAccepted {
		t.Fatalf("queue task: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
	}
	pauseBody := issueLabelsPayload("fraq", "demo", 7, `[{"id": 1, "name": "ai-ready"}, {"id": 7, "name": "ai-paused"}]`)
	if rec := postWebhook(o, "issues", signPayload([]byte(pauseBody)), pauseBody); rec.Code != http.StatusOK {
		t.Fatalf("pause queued task with trigger: got %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}

	ran := make(chan struct{})
	o.processTask = func(task) taskOutcome {
		close(ran)
		return outcomeNone
	}
	cancel := startWorker(o)
	defer func() {
		cancel()
		o.workersWg.Wait()
	}()

	deadline := time.Now().Add(5 * time.Second)
	for o.taskQueue.len() > 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if n := o.taskQueue.len(); n != 0 {
		t.Fatalf("len(taskQueue) = %d, want 0 (worker must drain the paused task)", n)
	}
	select {
	case <-ran:
		t.Error("paused queued task was processed")
	case <-time.After(100 * time.Millisecond):
	}
	if !o.store.try("fraq/demo#7") {
		t.Error("dedup key for the paused task was not released")
	}
}

// TestWebhookResumeClearsPauseMarker asserts a trigger label next to ai-paused
// clears a stale pause marker, so a resumed task is not paused again when it
// starts.
func TestWebhookResumeClearsPauseMarker(t *testing.T) {
	o := newTestOrchestrator(t)
	const key = "fraq/demo#7"
	o.markPaused(key)
	body := issueLabelsPayload("fraq", "demo", 7, `[{"id": 7, "name": "ai-paused"}, {"id": 9, "name": "ai-auto"}]`)
	if rec := postWebhook(o, "issues", signPayload([]byte(body)), body); rec.Code != http.StatusAccepted {
		t.Fatalf("resume: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
	}
	if o.takePaused(key) {
		t.Error("pause marker survived a resume")
	}
	_ = drainTask(t, o)
}

// TestRunTaskPausedBeforeStart asserts runTask honours a pause marker that
// landed after the worker checked it but before the pipeline started: it
// consumes the marker, cancels its context and returns a pause outcome.
func TestRunTaskPausedBeforeStart(t *testing.T) {
	o := newTestOrchestrator(t)
	const key = "fraq/demo#7"
	o.markPaused(key)
	outcome := o.runTask(task{key: key, owner: "fraq", repo: "demo", index: 7})
	if outcome != outcomeNone {
		t.Errorf("outcome = %v, want outcomeNone (pause, not failure)", outcome)
	}
	if o.takePaused(key) {
		t.Error("pause marker was not consumed")
	}
	o.cancelsMu.Lock()
	n := len(o.cancels)
	o.cancelsMu.Unlock()
	if n != 0 {
		t.Errorf("len(cancels) = %d, want 0 after runTask returned", n)
	}
}

// prLabelUpdatedPayload builds a signed-friendly "label_updated" pull_request
// payload carrying an arbitrary label set on PR #prNumber of branch headRef.
func prLabelUpdatedPayload(prNumber int, headRef string, labels string) string {
	return fmt.Sprintf(`{
		"action": "label_updated",
		"pull_request": {"number": %d, "state": "open", "labels": %s, "head": {"ref": %q}},
		"repository": {"name": "demo", "owner": {"login": "fraq"}}
	}`, prNumber, labels, headRef)
}

// TestPRLabelUpdatedQueuesRevision asserts ai-revise on an open ai/issue-N PR
// queues a revision task: issue index parsed from the head ref, PR number kept
// for finalize, scout/architect skipped.
func TestPRLabelUpdatedQueuesRevision(t *testing.T) {
	o := newTestOrchestrator(t)
	body := prLabelUpdatedPayload(42, "ai/issue-7", `[{"id": 11, "name": "ai-revise"}]`)
	rec := postWebhook(o, "pull_request", signPayload([]byte(body)), body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("ai-revise on open PR: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
	}
	task := drainTask(t, o)
	if task.key != "fraq/demo#7" || task.index != 7 || task.prIndex != 42 {
		t.Errorf("task identity = (key=%q, index=%d, prIndex=%d), want (fraq/demo#7, 7, 42)", task.key, task.index, task.prIndex)
	}
	if !task.isRevision || !task.skipArchitect || task.autoMerge {
		t.Errorf("task flags = (isRevision=%v, skipArchitect=%v, autoMerge=%v), want (true, true, false)",
			task.isRevision, task.skipArchitect, task.autoMerge)
	}
}

// TestPRLabelUpdatedReviseWithAuto asserts ai-revise alongside ai-auto on the
// PR keeps the auto-merge routing for the revision run.
func TestPRLabelUpdatedReviseWithAuto(t *testing.T) {
	o := newTestOrchestrator(t)
	body := prLabelUpdatedPayload(42, "ai/issue-7", `[{"id": 11, "name": "ai-revise"}, {"id": 9, "name": "ai-auto"}]`)
	rec := postWebhook(o, "pull_request", signPayload([]byte(body)), body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("ai-revise+ai-auto on open PR: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
	}
	task := drainTask(t, o)
	if !task.isRevision || !task.autoMerge {
		t.Errorf("task flags = (isRevision=%v, autoMerge=%v), want (true, true)", task.isRevision, task.autoMerge)
	}
}

// TestPRLabelUpdatedDetectsDecomposedIssue asserts ai-revise on an open PR whose
// source issue already carries ai-decomposed queues the revision with
// isDecomposed=true, so a coder timeout during the revision does not
// re-trigger auto-decomposition.
func TestPRLabelUpdatedDetectsDecomposedIssue(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	fg.issueJSON[7] = `{"number":7,"labels":[{"id":12,"name":"ai-decomposed"}]}`
	srv := httptest.NewServer(fg.handler())
	t.Cleanup(srv.Close)

	o := newTestOrchestratorWithGitea(t, srv.URL)
	body := `{
		"action": "label_updated",
		"pull_request": {"number": 42, "state": "open", "labels": [{"id": 11, "name": "ai-revise"}], "head": {"ref": "ai/issue-7"}},
		"repository": {"name": "r", "owner": {"login": "f"}}
	}`
	rec := postWebhook(o, "pull_request", signPayload([]byte(body)), body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("ai-revise on open PR: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
	}
	task := drainTask(t, o)
	if !task.isDecomposed {
		t.Error("isDecomposed = false, want true (source issue carries ai-decomposed)")
	}
	if task.triggerLabel != labelAIReady {
		t.Errorf("triggerLabel = %q, want %q", task.triggerLabel, labelAIReady)
	}
}

// TestPRLabelUpdatedCarriesIssueTitleBody asserts the revision task carries the
// source issue's title/body when GetIssue succeeds, so GET /status shows the
// heading immediately and processIssue skips a second fetch.
func TestPRLabelUpdatedCarriesIssueTitleBody(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	fg.issueJSON[7] = `{"number":7,"title":"feat: the thing","body":"issue body text","labels":[]}`
	srv := httptest.NewServer(fg.handler())
	t.Cleanup(srv.Close)

	o := newTestOrchestratorWithGitea(t, srv.URL)
	body := `{
		"action": "label_updated",
		"pull_request": {"number": 42, "state": "open", "labels": [{"id": 11, "name": "ai-revise"}], "head": {"ref": "ai/issue-7"}},
		"repository": {"name": "r", "owner": {"login": "f"}}
	}`
	rec := postWebhook(o, "pull_request", signPayload([]byte(body)), body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("ai-revise on open PR: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
	}
	task := drainTask(t, o)
	if task.title != "feat: the thing" || task.body != "issue body text" {
		t.Errorf("task title/body = (%q, %q), want the source issue's heading", task.title, task.body)
	}
}

// TestPRLabelUpdatedInheritsExportLabels asserts ai-revise on an open PR
// inherits the export override labels from the source issue (they live on the
// issue, not the PR), so a revision does not silently fall back to the
// repository default delivery.
func TestPRLabelUpdatedInheritsExportLabels(t *testing.T) {
	for _, tc := range []struct {
		name  string
		label string
		want  string
	}{
		{"push-main inherited", labelAIPushMain, exportPushMain},
		{"upstream-pr inherited", labelAIUpstreamPR, exportPR},
		{"local-only inherited", labelAILocalOnly, exportNone},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fg := newFakeGitea()
			fg.labelsJSON = allLabelsJSON
			fg.issueJSON[7] = `{"number":7,"labels":[{"id":12,"name":"` + tc.label + `"}]}`
			srv := httptest.NewServer(fg.handler())
			t.Cleanup(srv.Close)

			o := newTestOrchestratorWithGitea(t, srv.URL)
			// Repo default is push_main: only the inherited labels can change
			// the resolved mode away from it (pr, none).
			o.cfg.UpstreamsFile = writeUpstreamsFile(t, `{
				"f/r": {"provider": "github", "url": "https://github.com/f/r.git", "default_export": "push_main"}
			}`)

			body := `{
	"action": "label_updated",
	"pull_request": {"number": 42, "state": "open", "labels": [{"id": 11, "name": "ai-revise"}], "head": {"ref": "ai/issue-7"}},
	"repository": {"name": "r", "owner": {"login": "f"}}
}`
			rec := postWebhook(o, "pull_request", signPayload([]byte(body)), body)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("ai-revise on open PR: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
			}
			task := drainTask(t, o)
			if task.export.mode != tc.want {
				t.Errorf("export mode = %q, want %q (inherited %s from source issue over default %q)",
					task.export.mode, tc.want, tc.label, exportPushMain)
			}
		})
	}
}

// TestPRLabelUpdatedDecomposedCheckFailOpen asserts a failing source-issue fetch
// (unreachable Gitea) leaves isDecomposed=false and still queues the revision:
// the webhook must not hard-fail on transient Gitea errors.
func TestPRLabelUpdatedDecomposedCheckFailOpen(t *testing.T) {
	o := newTestOrchestrator(t) // Gitea at 127.0.0.1:1 is unreachable on purpose
	body := prLabelUpdatedPayload(42, "ai/issue-7", `[{"id": 11, "name": "ai-revise"}]`)
	rec := postWebhook(o, "pull_request", signPayload([]byte(body)), body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("ai-revise on open PR: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
	}
	task := drainTask(t, o)
	if task.isDecomposed {
		t.Error("isDecomposed = true, want false (fail-open on fetch error)")
	}
}

// TestIssueLabelUpdatedCoderLevel asserts the ai-coder-mid / ai-coder-heavy
// labels on a trigger issue set the explicit starting coder level, and heavy
// wins when both are present regardless of payload order.
func TestIssueLabelUpdatedCoderLevel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		labels string
		want   string
	}{
		{
			"mid only",
			`[{"id":1,"name":"ai-ready"},{"id":13,"name":"ai-coder-mid"}]`,
			coderStartMid,
		},
		{
			"heavy only",
			`[{"id":1,"name":"ai-ready"},{"id":14,"name":"ai-coder-heavy"}]`,
			coderStartHeavy,
		},
		{
			"both, mid first — heavy wins",
			`[{"id":1,"name":"ai-ready"},{"id":13,"name":"ai-coder-mid"},{"id":14,"name":"ai-coder-heavy"}]`,
			coderStartHeavy,
		},
		{
			"both, heavy first — heavy wins",
			`[{"id":1,"name":"ai-ready"},{"id":14,"name":"ai-coder-heavy"},{"id":13,"name":"ai-coder-mid"}]`,
			coderStartHeavy,
		},
		{
			"no coder label — base",
			`[{"id":1,"name":"ai-ready"}]`,
			coderStartBase,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := newTestOrchestrator(t)
			body := issueLabelsPayload("fraq", "demo", 7, tc.labels)
			rec := postWebhook(o, "issues", signPayload([]byte(body)), body)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("trigger issue: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
			}
			task := drainTask(t, o)
			if task.coderStartLevel != tc.want {
				t.Errorf("coderStartLevel = %q, want %q", task.coderStartLevel, tc.want)
			}
		})
	}
}

// TestPRLabelUpdatedInheritsCoderLevel asserts ai-revise on an open PR inherits
// the ai-coder-mid / ai-coder-heavy labels from the source issue, so a revision
// keeps the explicitly requested starting level.
func TestPRLabelUpdatedInheritsCoderLevel(t *testing.T) {
	for _, tc := range []struct {
		name  string
		label string
		want  string
	}{
		{"mid inherited", "ai-coder-mid", coderStartMid},
		{"heavy inherited", "ai-coder-heavy", coderStartHeavy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fg := newFakeGitea()
			fg.labelsJSON = allLabelsJSON
			fg.issueJSON[7] = `{"number":7,"labels":[{"id":12,"name":"` + tc.label + `"}]}`
			srv := httptest.NewServer(fg.handler())
			t.Cleanup(srv.Close)

			o := newTestOrchestratorWithGitea(t, srv.URL)
			body := `{
	"action": "label_updated",
	"pull_request": {"number": 42, "state": "open", "labels": [{"id": 11, "name": "ai-revise"}], "head": {"ref": "ai/issue-7"}},
	"repository": {"name": "r", "owner": {"login": "f"}}
}`
			rec := postWebhook(o, "pull_request", signPayload([]byte(body)), body)
			if rec.Code != http.StatusAccepted {
				t.Fatalf("ai-revise on open PR: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
			}
			task := drainTask(t, o)
			if task.coderStartLevel != tc.want {
				t.Errorf("coderStartLevel = %q, want %q (inherited %s from source issue)",
					task.coderStartLevel, tc.want, tc.label)
			}
		})
	}
}

// TestPRLabelUpdatedCoderLevelFailOpen asserts a failing source-issue fetch
// (unreachable Gitea) leaves the coder level at base and still queues the
// revision with 202: the webhook must not hard-fail on transient Gitea errors.
func TestPRLabelUpdatedCoderLevelFailOpen(t *testing.T) {
	o := newTestOrchestrator(t) // Gitea at 127.0.0.1:1 is unreachable on purpose
	body := prLabelUpdatedPayload(42, "ai/issue-7", `[{"id": 11, "name": "ai-revise"}]`)
	rec := postWebhook(o, "pull_request", signPayload([]byte(body)), body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("ai-revise on open PR: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
	}
	task := drainTask(t, o)
	if task.coderStartLevel != coderStartBase {
		t.Errorf("coderStartLevel = %q, want %q (fail-open on fetch error)", task.coderStartLevel, coderStartBase)
	}
}

// TestPRLabelUpdatedIgnored asserts label_updated events without ai-revise (or
// with it guarded off) are acked 200 and never queue: no revise label, PR still
// in progress, closed PR, non-ai branch.
func TestPRLabelUpdatedIgnored(t *testing.T) {
	for _, tc := range []struct {
		name   string
		number int
		ref    string
		labels string
	}{
		{"no revise label", 42, "ai/issue-7", `[{"id": 3, "name": "ready-for-human"}]`},
		{"in progress", 42, "ai/issue-7", `[{"id": 11, "name": "ai-revise"}, {"id": 2, "name": "ai-in-progress"}]`},
		{"non-ai branch", 42, "feature/x", `[{"id": 11, "name": "ai-revise"}]`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := newTestOrchestrator(t)
			body := prLabelUpdatedPayload(tc.number, tc.ref, tc.labels)
			rec := postWebhook(o, "pull_request", signPayload([]byte(body)), body)
			if rec.Code != http.StatusOK {
				t.Fatalf("got %d, want 200 (ignored)", rec.Code)
			}
			if n := o.taskQueue.len(); n != 0 {
				t.Errorf("len(taskQueue) = %d, want 0", n)
			}
		})
	}
}

// TestPRLabelUpdatedClosedIgnored asserts ai-revise on a closed PR is acked 200
// without queueing: there is nothing to update.
func TestPRLabelUpdatedClosedIgnored(t *testing.T) {
	o := newTestOrchestrator(t)
	body := strings.Replace(prLabelUpdatedPayload(42, "ai/issue-7", `[{"id": 11, "name": "ai-revise"}]`), `"state": "open"`, `"state": "closed"`, 1)
	rec := postWebhook(o, "pull_request", signPayload([]byte(body)), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("ai-revise on closed PR: got %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	if n := o.taskQueue.len(); n != 0 {
		t.Errorf("len(taskQueue) = %d, want 0", n)
	}
}

// TestPRLabelUpdatedUpstreamPRTriggersDeferredDelivery asserts the deferred
// upstream delivery gate (issue #49): a bare ai-upstream-pr on an open
// ai/issue-N PR returns 202 without queueing a task (agents must not re-run),
// runs one deduplicated background delivery keyed export:owner/repo#N and
// releases the key; a duplicate webhook while the key is held is a no-op 202;
// a webhook while the task itself is tracked is a 200 (the running task's
// refreshTaskExport picks the label up). Boundaries: ai-revise alongside
// ai-upstream-pr still queues a revision, a closed PR and a missing owner are
// rejected without delivery.
func TestPRLabelUpdatedUpstreamPRTriggersDeferredDelivery(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	fg.issueJSON[7] = `{"number":7,"title":"feat: the thing","body":"body","labels":[{"id":13,"name":"ai-upstream-pr"}]}`
	var issueFetches atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/repos/f/r/issues/7" {
			issueFetches.Add(1)
		}
		fg.handler().ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)

	// No UpstreamsFile: resolveTaskExport finds no entry, delivery stops at the
	// "no PR delivery configured" check — enough to observe one issue fetch.
	o := newTestOrchestratorWithGitea(t, srv.URL)
	body := `{
		"action": "label_updated",
		"pull_request": {"number": 42, "state": "open", "labels": [{"id": 13, "name": "ai-upstream-pr"}], "head": {"ref": "ai/issue-7"}},
		"repository": {"name": "r", "owner": {"login": "f"}}
	}`
	rec := postWebhook(o, "pull_request", signPayload([]byte(body)), body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("ai-upstream-pr on open PR: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
	}
	if n := o.taskQueue.len(); n != 0 {
		t.Errorf("len(taskQueue) = %d, want 0 (agents must not re-run)", n)
	}
	o.reindexWg.Wait()
	if n := issueFetches.Load(); n != 1 {
		t.Errorf("issue fetches = %d, want 1 (delivery ran once)", n)
	}
	if o.store.contains("export:f/r#7") {
		t.Error("export dedup key not released after delivery")
	}

	// Duplicate webhook while the export key is held: 202, no second delivery.
	if !o.store.try("export:f/r#7") {
		t.Fatal("pre-seeding export key failed")
	}
	rec = postWebhook(o, "pull_request", signPayload([]byte(body)), body)
	if rec.Code != http.StatusAccepted {
		t.Errorf("duplicate deferred export: got %d, want 202", rec.Code)
	}
	o.reindexWg.Wait()
	if n := issueFetches.Load(); n != 1 {
		t.Errorf("issue fetches = %d, want 1 (duplicate must not deliver again)", n)
	}
	o.store.release("export:f/r#7")

	// Task already tracked for owner/repo#7: refreshTaskExport picks the label
	// up — 200, no export key taken, no delivery.
	if !o.store.try("f/r#7") {
		t.Fatal("pre-seeding task key failed")
	}
	rec = postWebhook(o, "pull_request", signPayload([]byte(body)), body)
	if rec.Code != http.StatusOK {
		t.Errorf("deferred export during tracked task: got %d, want 200", rec.Code)
	}
	if o.store.contains("export:f/r#7") {
		t.Error("export key must not be taken while a task is tracked")
	}
	o.store.release("f/r#7")
	if n := issueFetches.Load(); n != 1 {
		t.Errorf("issue fetches = %d, want 1 (tracked task must not trigger delivery)", n)
	}

	// Boundaries.
	t.Run("revise plus upstream still queues revision", func(t *testing.T) {
		revBody := prLabelUpdatedPayload(42, "ai/issue-7", `[{"id": 11, "name": "ai-revise"}, {"id": 13, "name": "ai-upstream-pr"}]`)
		rec := postWebhook(o, "pull_request", signPayload([]byte(revBody)), revBody)
		if rec.Code != http.StatusAccepted {
			t.Fatalf("ai-revise+ai-upstream-pr: got %d, want 202", rec.Code)
		}
		task := drainTask(t, o)
		if !task.isRevision {
			t.Error("isRevision = false, want true (ai-revise wins over deferred delivery)")
		}
	})
	t.Run("closed PR ignored", func(t *testing.T) {
		closed := strings.Replace(body, `"state": "open"`, `"state": "closed"`, 1)
		rec := postWebhook(o, "pull_request", signPayload([]byte(closed)), closed)
		if rec.Code != http.StatusOK {
			t.Errorf("ai-upstream-pr on closed PR: got %d, want 200 (ignored)", rec.Code)
		}
		if n := o.taskQueue.len(); n != 0 {
			t.Errorf("len(taskQueue) = %d, want 0", n)
		}
	})
	t.Run("missing owner rejected", func(t *testing.T) {
		noOwner := strings.Replace(body, `"owner": {"login": "f"}`, `"owner": {"login": ""}`, 1)
		rec := postWebhook(o, "pull_request", signPayload([]byte(noOwner)), noOwner)
		if rec.Code != http.StatusBadRequest {
			t.Errorf("ai-upstream-pr without owner: got %d, want 400", rec.Code)
		}
	})
	if n := issueFetches.Load(); n != 1 {
		t.Errorf("issue fetches = %d, want 1 (boundaries must not deliver)", n)
	}
}

// TestWebhookRepositoryEventSyncsLabels asserts a signed "repository" webhook
// (created/migrated repo) syncs the pipeline labels for that repo once, and that
// a repeat webhook hits the per-repo cache and issues no further label requests.
func TestWebhookRepositoryEventSyncsLabels(t *testing.T) {
	repos := func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `[]`) }
	srv, snapshot := newLabelSyncGitea(t, repos)

	o := newDepTestOrchestrator(t, srv.URL)
	body := `{"action":"created","repository":{"name":"new-repo","owner":{"login":"fraq"}}}`
	rec := postWebhook(o, "repository", signPayload([]byte(body)), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("repository webhook: got %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	o.reindexWg.Wait()

	got := snapshot()
	if len(got["fraq/new-repo"]) != len(pipelineLabels) {
		t.Fatalf("repository webhook: created %d labels, want %d (%v)", len(got["fraq/new-repo"]), len(pipelineLabels), got["fraq/new-repo"])
	}

	rec = postWebhook(o, "repository", signPayload([]byte(body)), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("repeat repository webhook: got %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	o.reindexWg.Wait()

	if after := snapshot(); len(after["fraq/new-repo"]) != len(got["fraq/new-repo"]) {
		t.Errorf("repeat repository webhook re-synced: %d creations, want %d", len(after["fraq/new-repo"]), len(got["fraq/new-repo"]))
	}
}
