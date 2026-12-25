package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// writeUpstreamsFile writes an upstreams.json payload and returns its path.
func writeUpstreamsFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "upstreams.json")
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write upstreams file: %v", err)
	}
	return path
}

func TestLoadUpstreamReposFile(t *testing.T) {
	// A missing file (and an empty path) is inert: no entries, no error.
	repos, err := loadUpstreamReposFile(filepath.Join(t.TempDir(), "nope.json"))
	if err != nil || len(repos) != 0 {
		t.Fatalf("missing file: got (%v, %v), want (empty, nil)", repos, err)
	}
	repos, err = loadUpstreamReposFile("")
	if err != nil || len(repos) != 0 {
		t.Fatalf("empty path: got (%v, %v), want (empty, nil)", repos, err)
	}

	// Malformed JSON is an error.
	if _, err := loadUpstreamReposFile(writeUpstreamsFile(t, "{not json")); err == nil {
		t.Fatal("malformed JSON must fail")
	}

	// Partial entries get defaults; unknown providers and broken entries are
	// skipped without disabling the good ones.
	path := writeUpstreamsFile(t, `{
		"a/b": {"provider": "github", "url": "https://github.com/a/b.git", "token_env": "GH_TOKEN"},
		"c/d": {"provider": "gitlab", "url": "https://gitlab.com/c/d.git", "base_branch": "dev", "default_export": "push_main"},
		"e/f": {"provider": "gitea", "url": "https://example.com/e/f.git"},
		"g/h": "not-an-object",
		"i/j": {"provider": "github", "url": "https://github.com/i/j.git", "default_export": "bogus"}
	}`)
	repos, err = loadUpstreamReposFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(repos) != 3 {
		t.Fatalf("entry count = %d, want 3 (e/f and g/h skipped)", len(repos))
	}
	ab := repos["a/b"]
	if ab.Provider != "github" || ab.URL != "https://github.com/a/b.git" || ab.TokenEnv != "GH_TOKEN" {
		t.Errorf("a/b parsed wrong: %+v", ab)
	}
	if ab.BaseBranch != "main" || ab.DefaultExport != "none" {
		t.Errorf("a/b defaults: base_branch=%q default_export=%q, want main/none", ab.BaseBranch, ab.DefaultExport)
	}
	cd := repos["c/d"]
	if cd.BaseBranch != "dev" || cd.DefaultExport != exportPushMain {
		t.Errorf("c/d explicit fields: %+v", cd)
	}
	if ij := repos["i/j"]; ij.DefaultExport != exportNone {
		t.Errorf("i/j bogus default_export = %q, want none", ij.DefaultExport)
	}
}

func TestResolveExportMode(t *testing.T) {
	cases := []struct {
		name                             string
		repoDefault                      string
		hasLocalOnly, hasPushMain, hasPR bool
		want                             string
	}{
		{"no labels, no default", "", false, false, false, exportNone},
		{"no labels, default push_main", exportPushMain, false, false, false, exportPushMain},
		{"no labels, default pr", exportPR, false, false, false, exportPR},
		{"push-main label beats default none", "", false, true, false, exportPushMain},
		{"pr label beats push-main label", exportNone, false, true, true, exportPR},
		{"local-only beats everything", exportPR, true, true, true, exportNone},
	}
	for _, tc := range cases {
		if got := resolveExportMode(tc.repoDefault, tc.hasLocalOnly, tc.hasPushMain, tc.hasPR); got != tc.want {
			t.Errorf("%s: resolveExportMode(%q, %v, %v, %v) = %q, want %q",
				tc.name, tc.repoDefault, tc.hasLocalOnly, tc.hasPushMain, tc.hasPR, got, tc.want)
		}
	}
}

func TestResolveTaskExportNoEntry(t *testing.T) {
	// A repo without an upstreams.json entry behaves exactly as before: no
	// delivery, whatever the labels say.
	target := resolveTaskExport(writeUpstreamsFile(t, `{}`), "o/r", true, true, true)
	if target.delivers() {
		t.Fatalf("unconfigured repo must not deliver: %+v", target)
	}
	if target.mode != exportNone {
		t.Errorf("mode = %q, want none", target.mode)
	}
	// With an entry and the push-main label, delivery resolves.
	target = resolveTaskExport(
		writeUpstreamsFile(t, `{"o/r": {"provider": "github", "url": "https://github.com/o/r.git"}}`),
		"o/r", false, true, false)
	if !target.delivers() || target.mode != exportPushMain {
		t.Fatalf("configured repo: got (%q, delivers=%v), want push_main", target.mode, target.delivers())
	}
}

func TestGitURLTokenInjection(t *testing.T) {
	s := upstreamRepoSettings{URL: "https://github.com/o/r.git"}
	if got := s.gitURL("secret"); got != "https://secret@github.com/o/r.git" {
		t.Errorf("https URL: got %q", got)
	}
	if got := s.gitURL(""); got != s.URL {
		t.Errorf("empty token must leave URL untouched: got %q", got)
	}
	// file:// and bare local paths never carry a token.
	local := upstreamRepoSettings{URL: "/srv/repos/r.git"}
	if got := local.gitURL("secret"); got != local.URL {
		t.Errorf("local path must not get a token: got %q", got)
	}
	fileURL := upstreamRepoSettings{URL: "file:///srv/repos/r.git"}
	if got := fileURL.gitURL("secret"); got != fileURL.URL {
		t.Errorf("file:// URL must not get a token: got %q", got)
	}
}

// newDeliveryWorkspace creates a bare upstream repo seeded on main, plus a
// workspace clone (the pipeline layout <workspacesDir>/<repo>-issue-<N>) with a
// task branch carrying one new commit. It returns the workspace dir and the
// task branch name.
func newDeliveryWorkspace(t *testing.T, root, repo string, index int64) (ws, branch string) {
	t.Helper()
	upstream := filepath.Join(root, "upstream.git")
	runTestGit(t, root, "init", "--bare", "-b", "main", upstream)

	seed := filepath.Join(root, "seed")
	runTestGit(t, root, "clone", upstream, seed)
	runTestGit(t, seed, "commit", "--allow-empty", "-m", "initial")
	runTestGit(t, seed, "push", "origin", "main")

	ws = workspaceDir(root, repo, index)
	if err := os.MkdirAll(filepath.Dir(ws), 0o755); err != nil {
		t.Fatalf("mkdir workspaces: %v", err)
	}
	runTestGit(t, root, "clone", upstream, ws)
	// deliverToUpstream overrides the identity with -c flags on its squash
	// commit; pin a decoy identity here so tests can assert the override wins.
	runTestGit(t, ws, "config", "user.name", "Test")
	runTestGit(t, ws, "config", "user.email", "test@example.com")
	runTestGit(t, ws, "config", "commit.gpgsign", "false")

	branch = "ai/issue-42"
	runTestGit(t, ws, "checkout", "-b", branch)
	if err := os.WriteFile(filepath.Join(ws, "feature.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatalf("write feature file: %v", err)
	}
	runTestGit(t, ws, "add", "feature.txt")
	runTestGit(t, ws, "commit", "-m", "work")
	return ws, branch
}

func TestDeliverToUpstreamPushMain(t *testing.T) {
	root := t.TempDir()
	ws, branch := newDeliveryWorkspace(t, root, "r", 42)
	export := exportTarget{
		mode: exportPushMain,
		settings: upstreamRepoSettings{
			Provider: "github",
			URL:      filepath.Join(root, "upstream.git"),
		},
	}
	o := &orchestrator{cfg: config{WorkspacesDir: root}}

	link, pushed, err := o.deliverToUpstream(context.Background(), export, "o", "r", 42, branch, "Title", "body")
	if err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if link != "" || !pushed {
		t.Fatalf("push_main: got (%q, %v), want (\"\", true)", link, pushed)
	}

	upstream := filepath.Join(root, "upstream.git")
	if n := gitCount(t, upstream, "rev-list", "--count", "refs/heads/main"); n != 2 {
		t.Errorf("upstream main commits = %d, want 2 (initial + squash)", n)
	}
	subject := strings.TrimSpace(runTestGitOut(t, upstream, "log", "-1", "--format=%s", "refs/heads/main"))
	if subject != "feat: Title (#42)" {
		t.Errorf("squash commit subject = %q, want %q", subject, "feat: Title (#42)")
	}
	// Squash keeps a single parent: no merge history on the upstream.
	if parents := strings.TrimSpace(runTestGitOut(t, upstream, "log", "-1", "--format=%p", "refs/heads/main")); len(strings.Fields(parents)) != 1 {
		t.Errorf("squash commit parents = %q, want exactly 1", parents)
	}
	// The workspace is left on the task branch, and the local origin/main ref
	// (pointing at the upstream clone origin) is untouched.
	if cur := strings.TrimSpace(runTestGitOut(t, ws, "rev-parse", "--abbrev-ref", "HEAD")); cur != branch {
		t.Errorf("workspace branch = %q, want %q", cur, branch)
	}
}

// TestDeliverToUpstreamPinsCommitIdentity asserts the squash commit uses the
// orchestrator's pinned identity even though the workspace's local config
// carries a different one.
func TestDeliverToUpstreamPinsCommitIdentity(t *testing.T) {
	root := t.TempDir()
	_, branch := newDeliveryWorkspace(t, root, "r", 42)
	export := exportTarget{
		mode: exportPushMain,
		settings: upstreamRepoSettings{
			Provider: "github",
			URL:      filepath.Join(root, "upstream.git"),
		},
	}
	o := &orchestrator{cfg: config{WorkspacesDir: root}}
	if _, pushed, err := o.deliverToUpstream(context.Background(), export, "o", "r", 42, branch, "Title", "body"); err != nil {
		t.Fatalf("deliver: %v", err)
	} else if !pushed {
		t.Fatal("deliver: pushed = false, want true")
	}
	got := strings.TrimSpace(runTestGitOut(t, filepath.Join(root, "upstream.git"), "log", "-1", "--format=%an <%ae>", "refs/heads/main"))
	if want := identityName + " <" + identityEmail + ">"; got != want {
		t.Errorf("squash commit author = %q, want %q", got, want)
	}
}

func TestDeliverToUpstreamPRGitHub(t *testing.T) {
	root := t.TempDir()
	ws, branch := newDeliveryWorkspace(t, root, "r", 42)
	t.Setenv("UPSTREAM_TEST_TOKEN", "gh-secret-token")

	var creates atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer gh-secret-token" {
			t.Errorf("Authorization header = %q, want Bearer gh-secret-token", got)
		}
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls"):
			// Run 2 sees the PR opened by run 1 and must reuse it.
			if creates.Load() > 0 {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`[{"number": 7, "html_url": "https://github.com/o/r/pull/7",
					"head": {"ref": "export/issue-42"}, "base": {"ref": "main"}}]`))
				return
			}
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
			creates.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"number": 7, "html_url": "https://github.com/o/r/pull/7"}`))
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	export := exportTarget{
		mode: exportPR,
		settings: upstreamRepoSettings{
			Provider: "github",
			URL:      filepath.Join(root, "upstream.git"),
			APIBase:  srv.URL,
			TokenEnv: "UPSTREAM_TEST_TOKEN",
		},
	}
	o := &orchestrator{cfg: config{WorkspacesDir: root}}
	ctx := context.Background()

	// Run 1: open the PR.
	link, pushed, err := o.deliverToUpstream(ctx, export, "o", "r", 42, branch, "Title", "body")
	if err != nil {
		t.Fatalf("deliver run 1: %v", err)
	}
	if link != "https://github.com/o/r/pull/7" || !pushed {
		t.Fatalf("run 1: got (%q, %v)", link, pushed)
	}
	upstream := filepath.Join(root, "upstream.git")
	// The upstream main is untouched; the export branch carries the squash.
	if n := gitCount(t, upstream, "rev-list", "--count", "refs/heads/main"); n != 1 {
		t.Errorf("upstream main commits = %d, want 1 (PR mode must not push main)", n)
	}
	if n := gitCount(t, upstream, "rev-list", "--count", "refs/heads/export/issue-42"); n != 2 {
		t.Errorf("export branch commits = %d, want 2", n)
	}
	if cur := strings.TrimSpace(runTestGitOut(t, ws, "rev-parse", "--abbrev-ref", "HEAD")); cur != branch {
		t.Errorf("workspace branch = %q, want %q", cur, branch)
	}

	// Run 2 (revision): re-deliver with force-with-lease and reuse the PR.
	link, pushed, err = o.deliverToUpstream(ctx, export, "o", "r", 42, branch, "Title", "body v2")
	if err != nil {
		t.Fatalf("deliver run 2: %v", err)
	}
	if link != "https://github.com/o/r/pull/7" || !pushed {
		t.Fatalf("run 2: got (%q, %v)", link, pushed)
	}
	if n := creates.Load(); n != 1 {
		t.Errorf("PR creations = %d, want 1 (run 2 must reuse)", n)
	}
}

// TestFindGitHubPullRequestPaginates asserts the lookup is server-filtered
// (state/head/base/per_page) and walks pages: a full first page of non-matching
// PRs must not hide the match on page two.
func TestFindGitHubPullRequestPaginates(t *testing.T) {
	var requests atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("state") != "open" || q.Get("head") != "o:export/issue-42" || q.Get("base") != "main" || q.Get("per_page") != "100" {
			t.Errorf("query = %v, want state=open head=o:export/issue-42 base=main per_page=100", q)
		}
		w.Header().Set("Content-Type", "application/json")
		if requests.Add(1) == 1 {
			if got := q.Get("page"); got != "1" {
				t.Errorf("first request page = %q, want 1", got)
			}
			pulls := make([]string, 100)
			for i := range 100 {
				pulls[i] = fmt.Sprintf(`{"number": %d, "html_url": "https://github.com/o/r/pull/%d", "head": {"ref": "other/branch-%d"}, "base": {"ref": "main"}}`, i, i, i)
			}
			_, _ = w.Write([]byte("[" + strings.Join(pulls, ",") + "]"))
			return
		}
		if got := q.Get("page"); got != "2" {
			t.Errorf("second request page = %q, want 2", got)
		}
		_, _ = w.Write([]byte(`[{"number": 7, "html_url": "https://github.com/o/r/pull/7", "head": {"ref": "export/issue-42"}, "base": {"ref": "main"}}]`))
	}))
	defer srv.Close()

	s := upstreamRepoSettings{Provider: "github", APIBase: srv.URL}
	link, err := findGitHubPullRequest(context.Background(), srv.Client(), s, "o", "r", "export/issue-42", "main")
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if link != "https://github.com/o/r/pull/7" {
		t.Errorf("link = %q, want the page-2 PR", link)
	}
}

// TestGithubAPIRepo covers deriving the API repository path from the upstream
// clone URL, including the fallbacks that keep local-path test setups working.
func TestGithubAPIRepo(t *testing.T) {
	tests := []struct {
		url        string
		wantOwner  string
		wantRepo   string
	}{
		{"https://github.com/upstream-owner/repo.git", "upstream-owner", "repo"},
		{"https://github.com/upstream-owner/repo", "upstream-owner", "repo"},
		{"ssh://git@github.com/upstream-owner/repo.git", "upstream-owner", "repo"},
		{"git@github.com:upstream-owner/repo.git", "upstream-owner", "repo"},
		// Nested paths take the last two segments.
		{"https://github.com/group/sub/repo.git", "sub", "repo"},
		// No derivable path: fall back to the Gitea owner/repo.
		{"/srv/repos/r.git", "o", "r"},
		{"file:///srv/repos/r.git", "o", "r"},
		{"https://github.com", "o", "r"},
		{"", "o", "r"},
	}
	for _, tc := range tests {
		gotOwner, gotRepo := githubAPIRepo(upstreamRepoSettings{URL: tc.url}, "o", "r")
		if gotOwner != tc.wantOwner || gotRepo != tc.wantRepo {
			t.Errorf("githubAPIRepo(%q) = %q/%q, want %q/%q", tc.url, gotOwner, gotRepo, tc.wantOwner, tc.wantRepo)
		}
	}
}

// TestCreateOrFindUpstreamPullRequestUsesURLRepoPath asserts the GitHub API
// calls target the repository from the upstream URL, not the Gitea owner/repo
// key (issue: fraq/ai-factory delivering to fraqtop/ai-factory 404'd on PR
// creation because the API path used the Gitea owner).
func TestCreateOrFindUpstreamPullRequestUsesURLRepoPath(t *testing.T) {
	var requests []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests = append(requests, r.Method+" "+r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodPost {
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"number": 7, "html_url": "https://github.com/upstream-owner/repo/pull/7"}`))
			return
		}
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	s := upstreamRepoSettings{
		Provider: "github",
		URL:      "https://github.com/upstream-owner/repo.git",
		APIBase:  srv.URL,
	}
	link, err := createOrFindUpstreamPullRequest(context.Background(), s, "gitea-owner", "repo", "export/issue-42", "main", "Title", "body")
	if err != nil {
		t.Fatalf("createOrFind: %v", err)
	}
	if link != "https://github.com/upstream-owner/repo/pull/7" {
		t.Errorf("link = %q, want the upstream-owner PR", link)
	}
	want := "GET /repos/upstream-owner/repo/pulls|POST /repos/upstream-owner/repo/pulls"
	if got := strings.Join(requests, "|"); got != want {
		t.Errorf("requests = %q, want %q", got, want)
	}
}

// TestDeliverToUpstreamDeliveryTimeout asserts the whole delivery is bounded by
// upstreamDeliveryTimeout: a hung upstream API surfaces as a deadline error
// instead of stalling the pipeline past the per-command git timeouts.
func TestDeliverToUpstreamDeliveryTimeout(t *testing.T) {
	root := t.TempDir()
	_, branch := newDeliveryWorkspace(t, root, "r", 42)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done() // hang until the client cancels at the deadline
	}))
	defer srv.Close()

	prev := upstreamDeliveryTimeout
	upstreamDeliveryTimeout = 5 * time.Second
	t.Cleanup(func() { upstreamDeliveryTimeout = prev })

	export := exportTarget{
		mode: exportPR,
		settings: upstreamRepoSettings{
			Provider: "github",
			URL:      filepath.Join(root, "upstream.git"),
			APIBase:  srv.URL,
		},
	}
	o := &orchestrator{cfg: config{WorkspacesDir: root}}
	if _, _, err := o.deliverToUpstream(context.Background(), export, "o", "r", 42, branch, "Title", "body"); err == nil {
		t.Fatal("hung upstream must fail at the delivery deadline")
	} else if !strings.Contains(err.Error(), "context deadline exceeded") {
		t.Errorf("error = %v, want a context deadline error", err)
	}
}

// TestLoadUpstreamReposFileNormalizesDefaultExport asserts default_export is
// trimmed and normalized at load time: "pr " resolves to the pr mode, an
// omitted field means none WITHOUT an "unknown default_export" warning, and a
// truly unknown value falls back to none with exactly one warning.
func TestLoadUpstreamReposFileNormalizesDefaultExport(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	path := writeUpstreamsFile(t, `{
		"a/b": {"provider": "github", "url": "https://github.com/a/b.git", "default_export": "pr "},
		"c/d": {"provider": "github", "url": "https://github.com/c/d.git"},
		"e/f": {"provider": "github", "url": "https://github.com/e/f.git", "default_export": "bogus"}
	}`)
	repos, err := loadUpstreamReposFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if got := repos["a/b"].DefaultExport; got != exportPR {
		t.Errorf("a/b default_export = %q, want %q (trimmed)", got, exportPR)
	}
	if got := repos["c/d"].DefaultExport; got != exportNone {
		t.Errorf("c/d default_export = %q, want %q (omitted means none)", got, exportNone)
	}
	if got := repos["e/f"].DefaultExport; got != exportNone {
		t.Errorf("e/f default_export = %q, want %q (unknown falls back to none)", got, exportNone)
	}
	// Only the genuinely unknown value warns; the omitted field must stay quiet.
	if n := strings.Count(buf.String(), "unknown default_export"); n != 1 {
		t.Errorf("unknown default_export warnings = %d, want 1 (omitted field must not warn): %s", n, buf.String())
	}
}

// TestLoadUpstreamReposFileNormalizesCase asserts provider and default_export
// are matched case-insensitively and trimmed: "GitHub"/"GitLab" resolve to the
// known providers and "Push_Main"/"PR" to their modes, without warnings.
func TestLoadUpstreamReposFileNormalizesCase(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	path := writeUpstreamsFile(t, `{
		"a/b": {"provider": " GitHub ", "url": "https://github.com/a/b.git", "default_export": " Push_Main "},
		"c/d": {"provider": "GitLab", "url": "https://gitlab.com/c/d.git", "default_export": "PR"}
	}`)
	repos, err := loadUpstreamReposFile(path)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	if len(repos) != 2 {
		t.Fatalf("entry count = %d, want 2 (both entries must resolve)", len(repos))
	}
	if ab := repos["a/b"]; ab.Provider != "github" || ab.DefaultExport != exportPushMain {
		t.Errorf("a/b: provider=%q default_export=%q, want github/%q", ab.Provider, ab.DefaultExport, exportPushMain)
	}
	if cd := repos["c/d"]; cd.Provider != "gitlab" || cd.DefaultExport != exportPR {
		t.Errorf("c/d: provider=%q default_export=%q, want gitlab/%q", cd.Provider, cd.DefaultExport, exportPR)
	}
	if s := buf.String(); strings.Contains(s, "unknown") {
		t.Errorf("case normalization must not warn: %s", s)
	}
}

// TestDeliverToUpstreamRestoresBranchOnPRCreateFailure asserts a failing
// upstream PR creation still restores the workspace to the task branch: the
// defer-based restore must cover every post-checkout exit path.
func TestDeliverToUpstreamRestoresBranchOnPRCreateFailure(t *testing.T) {
	root := t.TempDir()
	ws, branch := newDeliveryWorkspace(t, root, "r", 42)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls"):
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"message": "boom"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	export := exportTarget{
		mode: exportPR,
		settings: upstreamRepoSettings{
			Provider: "github",
			URL:      filepath.Join(root, "upstream.git"),
			APIBase:  srv.URL,
		},
	}
	o := &orchestrator{cfg: config{WorkspacesDir: root}}
	if _, _, err := o.deliverToUpstream(context.Background(), export, "o", "r", 42, branch, "Title", "body"); err == nil {
		t.Fatal("PR create failure must surface as an error")
	}
	if cur := strings.TrimSpace(runTestGitOut(t, ws, "rev-parse", "--abbrev-ref", "HEAD")); cur != branch {
		t.Errorf("workspace branch = %q, want %q (restored after PR-create failure)", cur, branch)
	}
}

// TestDeliverToUpstreamLeasePinsFullRefspec asserts the re-delivery lease pins
// the full ref (--force-with-lease=refs/heads/<export-branch>:<sha>), so a
// same-named tag can never make the lease ambiguous, and the pinned sha is the
// current remote tip.
func TestDeliverToUpstreamLeasePinsFullRefspec(t *testing.T) {
	root := t.TempDir()
	_, branch := newDeliveryWorkspace(t, root, "r", 42)

	var creates atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls"):
			if creates.Load() > 0 {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`[{"number": 7, "html_url": "https://github.com/o/r/pull/7",
					"head": {"ref": "export/issue-42"}, "base": {"ref": "main"}}]`))
				return
			}
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
			creates.Add(1)
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"number": 7, "html_url": "https://github.com/o/r/pull/7"}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	export := exportTarget{
		mode: exportPR,
		settings: upstreamRepoSettings{
			Provider: "github",
			URL:      filepath.Join(root, "upstream.git"),
			APIBase:  srv.URL,
		},
	}
	o := &orchestrator{cfg: config{WorkspacesDir: root}}
	ctx := context.Background()
	if _, _, err := o.deliverToUpstream(ctx, export, "o", "r", 42, branch, "Title", "body"); err != nil {
		t.Fatalf("deliver run 1: %v", err)
	}

	// The remote tip the second push must lease against.
	upstream := filepath.Join(root, "upstream.git")
	tip := strings.TrimSpace(runTestGitOut(t, upstream, "rev-parse", "refs/heads/export/issue-42"))

	// Shadow git with an arg-logging wrapper delegating to the real binary, so
	// runGit (which invokes git via PATH) records the second delivery's args.
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("look up git: %v", err)
	}
	logPath := filepath.Join(root, "git-args.log")
	shimDir := t.TempDir()
	shim := filepath.Join(shimDir, "git")
	script := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> '" + logPath + "'\nexec " + realGit + " \"$@\"\n"
	if err := os.WriteFile(shim, []byte(script), 0o755); err != nil {
		t.Fatalf("write git shim: %v", err)
	}
	t.Setenv("PATH", shimDir+string(os.PathListSeparator)+os.Getenv("PATH"))

	if _, _, err := o.deliverToUpstream(ctx, export, "o", "r", 42, branch, "Title", "v2"); err != nil {
		t.Fatalf("deliver run 2: %v", err)
	}
	raw, rerr := os.ReadFile(logPath)
	if rerr != nil {
		t.Fatalf("read git args log: %v", rerr)
	}
	want := "--force-with-lease=refs/heads/export/issue-42:" + tip
	if !strings.Contains(string(raw), want) {
		t.Errorf("git args do not contain the full-refspec lease %q:\n%s", want, raw)
	}
}

func TestDeliverToUpstreamPRGitLab(t *testing.T) {
	root := t.TempDir()
	_, branch := newDeliveryWorkspace(t, root, "r", 42)
	t.Setenv("UPSTREAM_TEST_TOKEN", "gl-secret-token")

	var creates atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("PRIVATE-TOKEN"); got != "gl-secret-token" {
			t.Errorf("PRIVATE-TOKEN header = %q, want gl-secret-token", got)
		}
		if !strings.Contains(r.URL.Path, "/merge_requests") {
			t.Errorf("unexpected path: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		switch r.Method {
		case http.MethodGet:
			if creates.Load() > 0 {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`[{"iid": 3, "web_url": "https://gitlab.com/o/r/-/merge_requests/3",
					"source_branch": "export/issue-42", "target_branch": "main"}]`))
				return
			}
			_, _ = w.Write([]byte(`[]`))
		case http.MethodPost:
			creates.Add(1)
			var payload map[string]any
			if err := json.UnmarshalRead(r.Body, &payload); err != nil {
				t.Errorf("decode create payload: %v", err)
			}
			if payload["source_branch"] != "export/issue-42" || payload["target_branch"] != "main" {
				t.Errorf("create payload branches: %v", payload)
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"iid": 3, "web_url": "https://gitlab.com/o/r/-/merge_requests/3"}`))
		}
	}))
	defer srv.Close()

	export := exportTarget{
		mode: exportPR,
		settings: upstreamRepoSettings{
			Provider: "gitlab",
			URL:      filepath.Join(root, "upstream.git"),
			APIBase:  srv.URL,
			TokenEnv: "UPSTREAM_TEST_TOKEN",
		},
	}
	o := &orchestrator{cfg: config{WorkspacesDir: root}}
	link, pushed, err := o.deliverToUpstream(context.Background(), export, "o", "r", 42, branch, "Title", "body")
	if err != nil {
		t.Fatalf("deliver: %v", err)
	}
	if link != "https://gitlab.com/o/r/-/merge_requests/3" || !pushed {
		t.Fatalf("got (%q, %v)", link, pushed)
	}
	// Re-run reuses the MR instead of creating a second one.
	link, _, err = o.deliverToUpstream(context.Background(), export, "o", "r", 42, branch, "Title", "body v2")
	if err != nil {
		t.Fatalf("deliver re-run: %v", err)
	}
	if link != "https://gitlab.com/o/r/-/merge_requests/3" {
		t.Errorf("re-run link = %q", link)
	}
	if n := creates.Load(); n != 1 {
		t.Errorf("MR creations = %d, want 1", n)
	}
}

// TestFindGitLabMergeRequestPaginates asserts the lookup follows pagination
// until it finds the MR for the exact branch pair, passing server-side
// source/target filters and a 100-per-page size.
func TestFindGitLabMergeRequestPaginates(t *testing.T) {
	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if !strings.HasSuffix(r.URL.Path, "/merge_requests") {
			t.Errorf("unexpected path: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		q := r.URL.Query()
		if q.Get("source_branch") != "feat/x" || q.Get("target_branch") != "main" || q.Get("per_page") != "100" {
			t.Errorf("query = %v, want source/target filters and per_page=100", q)
		}
		w.Header().Set("Content-Type", "application/json")
		if q.Get("page") == "1" {
			// Full page of unrelated MRs: no match, the lookup must continue.
			var b strings.Builder
			b.WriteByte('[')
			for i := range 100 {
				if i > 0 {
					b.WriteByte(',')
				}
				fmt.Fprintf(&b, `{"iid": %d, "web_url": "https://gitlab.com/o/r/-/merge_requests/%d", "source_branch": "feat/filler", "target_branch": "release"}`, i, i)
			}
			b.WriteByte(']')
			_, _ = w.Write([]byte(b.String()))
			return
		}
		if q.Get("page") != "2" {
			t.Errorf("page = %q, want 2", q.Get("page"))
		}
		_, _ = w.Write([]byte(`[{"iid": 201, "web_url": "https://gitlab.com/o/r/-/merge_requests/201", "source_branch": "feat/x", "target_branch": "main"}]`))
	}))
	defer srv.Close()

	link, err := findGitLabMergeRequest(t.Context(), srv.Client(),
		upstreamRepoSettings{Provider: "gitlab", APIBase: srv.URL}, "o", "r", "feat/x", "main")
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if link != "https://gitlab.com/o/r/-/merge_requests/201" {
		t.Errorf("link = %q, want the page-2 MR", link)
	}
	if requests != 2 {
		t.Errorf("requests = %d, want 2", requests)
	}
}

// TestFindGitLabMergeRequestStopsAfterFullScan asserts a short page ends the
// pagination: 100 filler MRs on page 1 and 99 on page 2 give up after two
// requests, not a third.
func TestFindGitLabMergeRequestStopsAfterFullScan(t *testing.T) {
	var requests int
	filler := func(n int) string {
		var b strings.Builder
		b.WriteByte('[')
		for i := range n {
			if i > 0 {
				b.WriteByte(',')
			}
			fmt.Fprintf(&b, `{"iid": %d, "web_url": "https://gitlab.com/o/r/-/merge_requests/%d", "source_branch": "feat/filler", "target_branch": "release"}`, i, i)
		}
		b.WriteByte(']')
		return b.String()
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "1" {
			_, _ = w.Write([]byte(filler(100)))
			return
		}
		_, _ = w.Write([]byte(filler(99)))
	}))
	defer srv.Close()

	link, err := findGitLabMergeRequest(t.Context(), srv.Client(),
		upstreamRepoSettings{Provider: "gitlab", APIBase: srv.URL}, "o", "r", "feat/x", "main")
	if err != nil {
		t.Fatalf("find: %v", err)
	}
	if link != "" {
		t.Errorf("link = %q, want empty", link)
	}
	if requests != 2 {
		t.Errorf("requests = %d, want 2", requests)
	}
}

func TestDeliverToUpstreamNothingToDo(t *testing.T) {
	// Upstream main already carries the task branch content: nothing is pushed.
	root := t.TempDir()
	ws, branch := newDeliveryWorkspace(t, root, "r", 42)
	upstream := filepath.Join(root, "upstream.git")
	runTestGit(t, ws, "push", upstream, branch+":refs/heads/main")

	export := exportTarget{
		mode:     exportPR,
		settings: upstreamRepoSettings{Provider: "github", URL: upstream},
	}
	o := &orchestrator{cfg: config{WorkspacesDir: root}}
	link, pushed, err := o.deliverToUpstream(context.Background(), export, "o", "r", 42, branch, "Title", "body")
	if err != nil || pushed || link != "" {
		t.Fatalf("got (%q, %v, %v), want (\"\", false, nil)", link, pushed, err)
	}
}

func TestUpstreamAPICallMasksToken(t *testing.T) {
	t.Setenv("UPSTREAM_TEST_TOKEN", "s3cret-token")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte("boom s3cret-token leaked"))
	}))
	defer srv.Close()

	s := upstreamRepoSettings{Provider: "github", APIBase: srv.URL, TokenEnv: "UPSTREAM_TEST_TOKEN"}
	_, err := upstreamAPICall(context.Background(), srv.Client(), s, http.MethodGet, srv.URL+"/x", nil)
	if err == nil {
		t.Fatal("500 response must fail")
	}
	if strings.Contains(err.Error(), "s3cret-token") {
		t.Errorf("error leaks the token: %v", err)
	}
	if !strings.Contains(err.Error(), "***") {
		t.Errorf("error must carry the masked marker: %v", err)
	}
}

func TestSyncUpstreamBaseBranch(t *testing.T) {
	// Success: the upstream base is ahead — the tip lands in
	// refs/remotes/upstream/main and the Gitea origin/main ref is untouched.
	root := t.TempDir()
	upstream := filepath.Join(root, "upstream.git")
	runTestGit(t, root, "init", "--bare", "-b", "main", upstream)
	seed := filepath.Join(root, "seed")
	runTestGit(t, root, "clone", upstream, seed)
	runTestGit(t, seed, "commit", "--allow-empty", "-m", "local base")
	base1 := strings.TrimSpace(runTestGitOut(t, seed, "rev-parse", "HEAD"))
	runTestGit(t, seed, "push", "origin", "main")
	ws := filepath.Join(root, "ws")
	runTestGit(t, root, "clone", upstream, ws)
	// A second commit on the seed pushes the upstream ahead of ws's refs.
	runTestGit(t, seed, "commit", "--allow-empty", "-m", "upstream base")
	runTestGit(t, seed, "push", "origin", "main")

	s := upstreamRepoSettings{Provider: "github", URL: upstream}
	originBefore := strings.TrimSpace(runTestGitOut(t, ws, "rev-parse", "refs/remotes/origin/main"))
	if !syncUpstreamBaseBranch(context.Background(), ws, s) {
		t.Fatal("sync must report success")
	}
	up := strings.TrimSpace(runTestGitOut(t, seed, "rev-parse", "refs/remotes/origin/main"))
	if remote := strings.TrimSpace(runTestGitOut(t, ws, "rev-parse", "refs/remotes/upstream/main")); remote != up {
		t.Errorf("upstream/main = %s, want upstream tip %s", remote, up)
	}
	if after := strings.TrimSpace(runTestGitOut(t, ws, "rev-parse", "refs/remotes/origin/main")); after != originBefore {
		t.Errorf("origin/main moved: %q, want unchanged %q", after, originBefore)
	}

	// Divergence: the upstream rewinds below the fetched ref — the strict
	// (no --force) fetch must refuse, report failure and leave both refs
	// untouched.
	runTestGit(t, seed, "push", "origin", "+"+base1+":refs/heads/main")
	if syncUpstreamBaseBranch(context.Background(), ws, s) {
		t.Error("divergent sync must report failure")
	}
	if kept := strings.TrimSpace(runTestGitOut(t, ws, "rev-parse", "refs/remotes/upstream/main")); kept != up {
		t.Errorf("upstream/main moved on divergence: %q, want unchanged %q", kept, up)
	}
	if after := strings.TrimSpace(runTestGitOut(t, ws, "rev-parse", "refs/remotes/origin/main")); after != originBefore {
		t.Errorf("origin/main moved on divergence: %q, want unchanged %q", after, originBefore)
	}
}
