package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	codegitea "code.gitea.io/sdk/gitea"
)

// prHasLabel reports whether a PR carries the named label.
func prHasLabel(labels []*codegitea.Label, name string) bool {
	for _, l := range labels {
		if l != nil && l.Name == name {
			return true
		}
	}
	return false
}

// cleanupClosedPR removes the workspace and remote branch for a closed ai task
// branch, and re-indexes main when the branch was merged.
func (o *orchestrator) cleanupClosedPR(ctx context.Context, owner, repo string, index int64, headRef string, merged bool) {
	// 1. Remove the local workspace directory (best-effort; missing is fine),
	// unless its task is still running: the pull_request closed webhook of an
	// auto-merge arrives while finalize is still delivering to the upstream,
	// and deleting the workspace under it fails that delivery with "chdir ...
	// no such file or directory". finalize/failIssue/markNoChanges drop the
	// workspace themselves once the pipeline is done.
	if !o.isRunning(owner, repo, index) {
		removeWorkspace(o.cfg, repo, index)
	}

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

// findOpenPullRequest returns the index of the open pull request whose head ref
// is branch, or 0 when none exists. Pages through all open PRs (50 per page) so
// a match beyond the first page is still found. A list failure is returned as an
// error so callers can decide between failing and proceeding.
func findOpenPullRequest(client *codegitea.Client, owner, repo, branch string) (int64, error) {
	for page := 1; ; page++ {
		prs, _, err := client.ListRepoPullRequests(owner, repo, codegitea.ListPullRequestsOptions{
			State:       codegitea.StateOpen,
			ListOptions: codegitea.ListOptions{Page: page, PageSize: 50},
		})
		if err != nil {
			return 0, fmt.Errorf("list open pull requests: %w", err)
		}
		for _, pr := range prs {
			if pr != nil && pr.Head != nil && pr.Head.Ref == branch {
				return pr.Index, nil
			}
		}
		if len(prs) < 50 {
			return 0, nil
		}
	}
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

// blockedIssuePageSize is the Gitea page size used to walk the open-issue list.
const blockedIssuePageSize = 50

// openIssueLite is the slice of issue fields the dependency gate needs.
type openIssueLite struct {
	Number int64 `json:"number"`
	Labels []struct {
		Name string `json:"name"`
	} `json:"labels"`
}

// listBlockedIssues returns the open issues in the repo carrying the ai-blocked
// label, with their surviving trigger labels. Gitea's server-side labels= filter
// proved unreliable (it ignores or misparses it), so the open-issue list is
// filtered client-side by label name; the issue list response carries each
// issue's labels. Pages are followed (page=1,2,... until a short page) so a repo
// with more than one page of open issues is covered; the whole walk is bounded
// by dependencyCheckTimeout.
func listBlockedIssues(ctx context.Context, cfg config, owner, repo string) ([]blockedIssue, error) {
	ctx, cancel := context.WithTimeout(ctx, dependencyCheckTimeout)
	defer cancel()
	out := make([]blockedIssue, 0)
	for page := 1; ; page++ {
		issues, err := listOpenIssuePage(ctx, cfg, owner, repo, page)
		if err != nil {
			return nil, err
		}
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
		if len(issues) < blockedIssuePageSize {
			return out, nil
		}
	}
}

// listOpenIssuePage fetches one page (1-based, blockedIssuePageSize per page) of
// open issues in the repo.
func listOpenIssuePage(ctx context.Context, cfg config, owner, repo string, page int) ([]openIssueLite, error) {
	url := fmt.Sprintf("%s/api/v1/repos/%s/%s/issues?state=open&limit=%d&page=%d&type=issues",
		strings.TrimRight(cfg.GiteaURL, "/"), owner, repo, blockedIssuePageSize, page)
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
	var issues []openIssueLite
	if err := json.UnmarshalRead(resp.Body, &issues); err != nil {
		return nil, fmt.Errorf("decode issues: %w", err)
	}
	return issues, nil
}

// formatIssueRefs renders issue numbers as "#12, #15" for comments.
func formatIssueRefs(nums []int64) string {
	parts := make([]string, 0, len(nums))
	for _, n := range nums {
		parts = append(parts, fmt.Sprintf("#%d", n))
	}
	return strings.Join(parts, ", ")
}

// createIssueDependency makes issue index depend on depIndex (depIndex blocks
// index). Gitea's dependency endpoint needs the owner/repo in the body even
// though they are in the URL path (same as bin/gitea-issue); 201/204 are the
// success statuses.
func createIssueDependency(ctx context.Context, cfg config, owner, repo string, index, depIndex int64) error {
	url := fmt.Sprintf("%s/api/v1/repos/%s/%s/issues/%d/dependencies", strings.TrimRight(cfg.GiteaURL, "/"), owner, repo, index)
	ctx, cancel := context.WithTimeout(ctx, dependencyCheckTimeout)
	defer cancel()
	body, err := json.Marshal(struct {
		Index int64  `json:"index"`
		Owner string `json:"owner"`
		Repo  string `json:"repo"`
	}{Index: depIndex, Owner: owner, Repo: repo})
	if err != nil {
		return fmt.Errorf("encode dependency body: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("build dependency request: %w", err)
	}
	req.Header.Set("Authorization", "token "+cfg.GiteaToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return fmt.Errorf("create dependency: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated && resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("create dependency: unexpected status %d", resp.StatusCode)
	}
	return nil
}

// dependencyRetryPause is the short wait between createIssueDependency attempts;
// a transient Gitea hiccup usually clears within it.
const dependencyRetryPause = 300 * time.Millisecond

// linkSubtaskDependency wires issue index to depend on blocker, retrying up to
// two times with dependencyRetryPause between attempts (cancellation-aware).
// A dependency that never lands is NOT optional: the caller must leave its
// subtask without the trigger label so it cannot start ahead of its blocker.
func linkSubtaskDependency(ctx context.Context, cfg config, owner, repo string, index, blocker int64) error {
	const attempts = 3 // initial attempt + 2 retries
	var err error
	for attempt := range attempts {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(dependencyRetryPause):
			}
		}
		if err = createIssueDependency(ctx, cfg, owner, repo, index, blocker); err == nil {
			return nil
		}
		slog.Warn("create subtask dependency failed, retrying", "issue", index, "blocker", blocker, "attempt", attempt+1, "error", err)
	}
	return err
}

// createDecomposedSubtasks creates the architect's subtasks as new issues in
// owner/repo. The ordering is deliberate to close a race with the issues
// webhook: step 1 creates every subtask with ONLY ai-decomposed (no trigger
// label), so an early "issues" webhook cannot enqueue a subtask before its
// blockers exist; step 2 wires all depends_on links (with retries); step 3 adds
// the resolved trigger label (ai-ready fallback when the original label cannot
// be resolved) via addIssueLabel to exactly those subtasks whose dependencies
// were all wired — only they may enter the pipeline. A dependency that still
// fails after its retries leaves its subtask untriggered (it must not start
// ahead of its blocker), and the failure propagates transitively: subtasks
// downstream of an unwired blocker stay untriggered too. The returned error
// names the offending subtask and blocker so the caller can fail the parent
// issue.
func (o *orchestrator) createDecomposedSubtasks(ctx context.Context, client *codegitea.Client, owner, repo string, parentIndex int64, subs []decomposedSubtask, triggerLabel string) ([]int64, error) {
	labelIDs := o.ensureRepoLabels(ctx, client, owner, repo)
	triggerID := labelIDs[triggerLabel]
	if triggerID <= 0 {
		triggerID = labelIDs[labelAIReady]
	}
	decomposedID := labelIDs[labelAIDecomposed]

	// Step 1: create every subtask with ai-decomposed only (so a coder timeout
	// on it goes to ai-failed instead of decomposing again); the body links back
	// to the parent issue. No trigger label yet.
	created := make([]int64, 0, len(subs))
	for _, st := range subs {
		labels := make([]int64, 0, 1)
		if decomposedID > 0 {
			labels = append(labels, decomposedID)
		}
		issue, _, err := client.CreateIssue(owner, repo, codegitea.CreateIssueOption{
			Title:  st.Title,
			Body:   fmt.Sprintf("Parent issue: #%d\n\n%s", parentIndex, st.Body),
			Labels: labels,
		})
		if err != nil {
			return nil, fmt.Errorf("create subtask %q: %w", st.Title, err)
		}
		created = append(created, issue.Index)
	}

	// Step 2: wire every dependency before any subtask can be triggered. Track
	// the first failure so the error names the problematic subtask and blocker.
	// A failed link propagates down the chain: a subtask whose blocker is itself
	// not fully wired is marked unwired too (its own trigger would let it start
	// ahead of an unfinished blocker), and the pointless network call is skipped.
	var depErr error
	wired := make([]bool, len(subs)) // all dependencies wired for this subtask
	for i, st := range subs {
		wired[i] = true
		for _, dep := range st.DependsOn {
			if dep < 0 || dep >= i {
				slog.Warn("subtask dependency out of range, skipped", "issue", created[i], "dep", dep)
				continue
			}
			if !wired[dep] {
				wired[i] = false
				if depErr == nil {
					depErr = fmt.Errorf("subtask %q (#%d) depends on blocker #%d whose own dependency failed to wire", st.Title, created[i], created[dep])
				}
				continue
			}
			blocker := created[dep]
			if err := linkSubtaskDependency(ctx, o.cfg, owner, repo, created[i], blocker); err != nil {
				wired[i] = false
				if depErr == nil {
					depErr = fmt.Errorf("subtask %q (#%d) depends on blocker #%d: %w", st.Title, created[i], blocker, err)
				}
			}
		}
	}

	// Step 3: trigger only the fully-wired subtasks; a subtask with an unwired
	// dependency stays without the trigger label so it cannot start ahead of its
	// blocker.
	for i := range subs {
		if !wired[i] || triggerID <= 0 {
			continue
		}
		if err := addIssueLabel(ctx, client, owner, repo, created[i], triggerID); err != nil {
			slog.Warn("add trigger label to subtask", "issue", created[i], "error", err)
		}
	}
	return created, depErr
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
			preinitializeRepoMetrics(r.Name)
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

func runIndexer(ctx context.Context, bin, repo, dir string) error {
	// Lower CPU and I/O priority so background re-indexing after a merge does
	// not starve the orchestrator or freeze the host.
	cmd := exec.CommandContext(ctx, "nice", "-n", "15", "ionice", "-c", "3", bin, "--repo", repo, "--dir", dir)
	// Private process group + group kill on cancellation: the indexer may spawn
	// children (git subprocesses); killing only the parent would orphan them.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process != nil {
			return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		}
		return nil
	}
	cmd.WaitDelay = 3 * time.Second
	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("indexer: %w: %s", err, strings.TrimSpace(out.String()))
	}
	return nil
}

func prHTMLURL(giteaURL, owner, repo string, index int64, fallback string) string {
	if strings.TrimSpace(fallback) != "" {
		return fallback
	}
	base := strings.TrimRight(giteaURL, "/")
	return fmt.Sprintf("%s/%s/%s/pull/%d", base, owner, repo, index)
}
