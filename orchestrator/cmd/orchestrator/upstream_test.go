package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	codegitea "code.gitea.io/sdk/gitea"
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

// TestRefreshTaskExport: delivery labels clicked after the webhook captured the
// export must win on re-resolve; a failed fetch keeps the fallback untouched.
func TestRefreshTaskExport(t *testing.T) {
	var (
		labelsJSON string
		fail       bool
	)
	srv := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
		if fail {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"number":7,"labels":`+labelsJSON+`}`)
	}))
	t.Cleanup(srv.Close)

	o := newDepTestOrchestrator(t, srv.URL)
	o.cfg.UpstreamsFile = writeUpstreamsFile(t, `{"f/r": {"provider": "github", "url": "https://github.com/f/r.git"}}`)
	client, err := codegitea.NewClient(srv.URL, codegitea.SetToken("dummy-token"))
	if err != nil {
		t.Fatalf("client: %v", err)
	}

	// ai-upstream-pr added after the trigger webhook: the stale exportNone
	// fallback must be replaced by a delivering PR mode.
	labelsJSON = `[{"id":13,"name":"ai-upstream-pr"}]`
	if got := o.refreshTaskExport(client, "f", "r", 7, exportTarget{mode: exportNone}); got.mode != exportPR || !got.delivers() {
		t.Errorf("ai-upstream-pr label: got (%q, delivers=%v), want pr", got.mode, got.delivers())
	}

	// ai-local-only clicked over an already-resolved PR fallback wins.
	labelsJSON = `[{"id":14,"name":"ai-local-only"}]`
	if got := o.refreshTaskExport(client, "f", "r", 7, exportTarget{mode: exportPR}); got.mode != exportNone {
		t.Errorf("ai-local-only label: got %q, want none", got.mode)
	}

	// A failed fetch is fail-open: the fallback survives untouched.
	fail = true
	fallback := exportTarget{mode: exportPushMain, settings: upstreamRepoSettings{URL: "https://github.com/f/r.git"}}
	if got := o.refreshTaskExport(client, "f", "r", 7, fallback); got != fallback {
		t.Errorf("fetch error: got %+v, want fallback %+v", got, fallback)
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

// TestDeliverReadyPRToUpstream covers the deferred delivery scenario (issue
// #49): the repo default is "none", a human clicked ai-upstream-pr on the open
// local PR, and the ready branch ai/issue-42 must land in the external bare
// repo as a single squash commit over the fresh upstream base, with a clean PR
// body (no agent sections), the PR link commented on the Gitea issue and the
// temporary workspace removed. An issue-level ai-local-only blocks delivery.
// Issue #61: when the upstream base already carries the work the click must
// still leave an explanatory comment (no PR, no failure warning), and a failed
// delivery must not post the "already contains" comment.
func TestDeliverReadyPRToUpstream(t *testing.T) {
	for _, tc := range []struct {
		name            string
		issueLabels     string
		wantDelivery    bool
		noBranch        bool // the ai/issue-42 branch was deleted on origin
		upstreamHasWork bool // the upstream base already carries the task commit
		apiDown         bool // api_base points at an unreachable server
	}{
		{"delivers", `[{"id":13,"name":"ai-upstream-pr"}]`, true, false, false, false},
		{"ai-local-only blocks", `[{"id":14,"name":"ai-local-only"}]`, false, false, false, false},
		{"missing branch blocks", `[{"id":13,"name":"ai-upstream-pr"}]`, false, true, false, false},
		{"already in upstream base", `[{"id":13,"name":"ai-upstream-pr"}]`, false, false, true, false},
		{"api down", `[{"id":13,"name":"ai-upstream-pr"}]`, false, false, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()

			// Gitea origin: main plus the pushed ai/issue-42 branch with one
			// feature commit.
			ownerDir := filepath.Join(root, "f")
			if err := os.MkdirAll(ownerDir, 0o755); err != nil {
				t.Fatalf("mkdir owner dir: %v", err)
			}
			bare := filepath.Join(ownerDir, "r.git")
			runTestGit(t, root, "init", "--bare", "-b", "main", bare)
			seed := filepath.Join(root, "seed")
			runTestGit(t, root, "clone", bare, seed)
			runTestGit(t, seed, "config", "user.name", "Test")
			runTestGit(t, seed, "config", "user.email", "test@example.com")
			if err := os.WriteFile(filepath.Join(seed, "a.txt"), []byte("base\n"), 0o644); err != nil {
				t.Fatalf("write a.txt: %v", err)
			}
			runTestGit(t, seed, "add", ".")
			runTestGit(t, seed, "commit", "-m", "base")
			runTestGit(t, seed, "push", "origin", "main")
			runTestGit(t, seed, "checkout", "-b", "ai/issue-42")
			if err := os.WriteFile(filepath.Join(seed, "feature.txt"), []byte("work\n"), 0o644); err != nil {
				t.Fatalf("write feature.txt: %v", err)
			}
			runTestGit(t, seed, "add", ".")
			runTestGit(t, seed, "commit", "-m", "work")
			runTestGit(t, seed, "push", "origin", "ai/issue-42")
			if tc.noBranch {
				// The human deleted the task branch on origin: prepareWorkspace
				// would silently seed a fresh one from the upstream base.
				runTestGit(t, bare, "branch", "-D", "ai/issue-42")
			}
			runTestGit(t, bare, "update-server-info")

			// External upstream: the same base commit, nothing else.
			upstream := filepath.Join(root, "upstream.git")
			runTestGit(t, root, "init", "--bare", "-b", "main", upstream)
			useed := filepath.Join(root, "seed-upstream")
			runTestGit(t, root, "clone", "--single-branch", "-b", "main", bare, useed)
			runTestGit(t, useed, "push", upstream, "refs/heads/main:refs/heads/main")
			if tc.upstreamHasWork {
				// Fast-forward the upstream base onto the task commit: the
				// deferred delivery must find nothing left to push.
				runTestGit(t, seed, "push", upstream, "ai/issue-42:refs/heads/main")
			}

			t.Setenv("UPSTREAM_TEST_TOKEN", "gh-secret-token")
			var prBodies []string
			gh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/pulls"):
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`[]`))
				case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/pulls"):
					var po struct {
						Body string `json:"body"`
					}
					_ = json.UnmarshalRead(r.Body, &po)
					prBodies = append(prBodies, po.Body)
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"number": 7, "html_url": "https://github.com/o/r/pull/7"}`))
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer gh.Close()

			apiBase := gh.URL
			if tc.apiDown {
				// A closed test server: connections are refused, so PR creation
				// fails deterministically after the export branch was pushed.
				dead := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
				apiBase = dead.URL
				dead.Close()
			}

			// Fake Gitea API and the git dumb protocol on one server: /api/v1/*
			// is the fake, everything else serves the file tree.
			fg := newFakeGitea()
			fg.labelsJSON = allLabelsJSON
			fg.issueJSON[42] = `{"number":42,"title":"the thing","body":"plain body text","labels":` + tc.issueLabels + `}`
			mux := http.NewServeMux()
			mux.Handle("/api/v1/", fg.handler())
			mux.Handle("/", http.FileServer(http.Dir(root)))
			srv := httptest.NewServer(mux)
			t.Cleanup(srv.Close)

			workspaces := filepath.Join(root, "ws")
			if err := os.MkdirAll(workspaces, 0o755); err != nil {
				t.Fatalf("mkdir workspaces: %v", err)
			}
			o := &orchestrator{cfg: config{
				GiteaURL:      srv.URL,
				WorkspacesDir: workspaces,
				UpstreamsFile: writeUpstreamsFile(t, fmt.Sprintf(
					`{"f/r": {"provider": "github", "url": %q, "default_export": "none", "api_base": %q, "token_env": "UPSTREAM_TEST_TOKEN"}}`,
					upstream, apiBase)),
			}}

			o.deliverReadyPRToUpstream(context.Background(), "f", "r", 42, 7)

			exportExists := testGitOK(t, upstream, "rev-parse", "--verify", "refs/heads/export/issue-42")
			if tc.wantDelivery {
				if !exportExists {
					t.Fatal("export branch missing: delivery did not run")
				}
				if n := gitCount(t, upstream, "rev-list", "--count", "refs/heads/export/issue-42"); n != 2 {
					t.Errorf("export branch commits = %d, want 2 (base + single squash)", n)
				}
				if n := gitCount(t, upstream, "rev-list", "--count", "refs/heads/main"); n != 1 {
					t.Errorf("upstream main commits = %d, want 1 (PR mode must not push main)", n)
				}
				if subject := strings.TrimSpace(runTestGitOut(t, upstream, "log", "-1", "--format=%s", "refs/heads/export/issue-42")); subject != "feat: the thing (#42)" {
					t.Errorf("squash subject = %q, want %q", subject, "feat: the thing (#42)")
				}
				if len(prBodies) != 1 {
					t.Fatalf("PR creations = %d, want 1", len(prBodies))
				}
				if strings.Contains(prBodies[0], "## ") || strings.Contains(prBodies[0], "Closes #42") {
					t.Errorf("PR body is not clean: %q", prBodies[0])
				}
				var commented bool
				for _, c := range fg.comments[42] {
					if strings.Contains(c, "https://github.com/o/r/pull/7") {
						commented = true
					}
				}
				if !commented {
					t.Errorf("issue comments = %v, want the PR link", fg.comments[42])
				}
			} else {
				var allComments string
				for _, c := range fg.comments[42] {
					allComments += c + "\n"
				}
				switch {
				case tc.apiDown:
					// The export branch push succeeded but PR creation failed:
					// only the ⚠️ delivery-failure warning, never "already contains".
					if !strings.Contains(allComments, "Не удалось доставить") {
						t.Errorf("comments = %q, want the delivery-failure warning", allComments)
					}
					if strings.Contains(allComments, "уже содержит") {
						t.Errorf("comments = %q, must not claim the upstream base already contains the work", allComments)
					}
					if strings.Contains(allComments, "🚚") {
						t.Errorf("comments = %q, must not contain a delivery link comment", allComments)
					}
					if len(prBodies) != 0 {
						t.Errorf("PR creations = %d, want 0 (api unreachable)", len(prBodies))
					}
				default:
					if exportExists {
						t.Error("export branch must not exist: delivery was blocked")
					}
					if len(prBodies) != 0 {
						t.Errorf("PR creations = %d, want 0 (delivery blocked)", len(prBodies))
					}
					switch {
					case tc.upstreamHasWork:
						if !strings.Contains(allComments, "уже содержит") || !strings.Contains(allComments, "main") {
							t.Errorf("comments = %q, want a note that the upstream base (main) already contains the work", allComments)
						}
						if strings.Contains(allComments, "Не удалось доставить") {
							t.Errorf("comments = %q, must not contain the delivery-failure warning", allComments)
						}
					case tc.noBranch:
						if !strings.Contains(allComments, "ai/issue-42") || !strings.Contains(allComments, "origin") {
							t.Errorf("comments = %q, want a note about the missing origin/ai/issue-42 branch", allComments)
						}
					default:
						if !strings.Contains(allComments, labelAILocalOnly) {
							t.Errorf("comments = %q, want a note that %s blocked the delivery", allComments, labelAILocalOnly)
						}
					}
				}
			}
			if _, err := os.Stat(workspaceDir(o.cfg.WorkspacesDir, "r", 42)); !os.IsNotExist(err) {
				t.Errorf("workspace dir still present: %v", err)
			}
		})
	}
}

// TestDeliverReadyPRToUpstreamNoConfigComments: a repo without an upstreams.json
// entry (or with an empty url) must not fail silently — the human who clicked
// ai-upstream-pr gets an issue comment pointing at upstreams.json.
func TestDeliverReadyPRToUpstreamNoConfigComments(t *testing.T) {
	for _, tc := range []struct{ name, upstreams string }{
		{"no entry", `{}`},
		{"empty url", `{"f/r": {"provider": "github"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fg := newFakeGitea()
			fg.issueJSON[42] = `{"number":42,"title":"the thing","body":"plain body text","labels":[{"id":13,"name":"ai-upstream-pr"}]}`
			srv := httptest.NewServer(fg.handler())
			t.Cleanup(srv.Close)

			o := &orchestrator{cfg: config{
				GiteaURL:      srv.URL,
				UpstreamsFile: writeUpstreamsFile(t, tc.upstreams),
			}}
			o.deliverReadyPRToUpstream(context.Background(), "f", "r", 42, 7)

			var joined string
			for _, c := range fg.comments[42] {
				joined += c + "\n"
			}
			if !strings.Contains(joined, "upstreams.json") {
				t.Errorf("comments = %q, want a note pointing at upstreams.json", joined)
			}
		})
	}
}

// TestTokenOwnerLoginKeyedByTokenEnv: two upstreams.json entries sharing one
// api_base but using different token_env are different accounts — each gets its
// own GET /user lookup and its own cached login, never the other's.
func TestTokenOwnerLoginKeyedByTokenEnv(t *testing.T) {
	var (
		mu        sync.Mutex
		userCalls = map[string]int{}
	)
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/user" {
			t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		auth := r.Header.Get("Authorization")
		mu.Lock()
		userCalls[auth]++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch auth {
		case "Bearer tok-a":
			_, _ = w.Write([]byte(`{"login": "alice"}`))
		case "Bearer tok-b":
			_, _ = w.Write([]byte(`{"login": "bob"}`))
		default:
			w.WriteHeader(http.StatusUnauthorized)
		}
	}))
	t.Cleanup(upstream.Close)

	t.Setenv("OWNER_TOKEN_A", "tok-a")
	t.Setenv("OWNER_TOKEN_B", "tok-b")
	sa := upstreamRepoSettings{Provider: "github", APIBase: upstream.URL, TokenEnv: "OWNER_TOKEN_A"}
	sb := upstreamRepoSettings{Provider: "github", APIBase: upstream.URL, TokenEnv: "OWNER_TOKEN_B"}

	o := &orchestrator{}
	for range 2 { // second round must hit the cache, not re-query
		if got := o.tokenOwnerLogin(context.Background(), upstream.Client(), sa); got != "alice" {
			t.Errorf("token A login = %q, want alice", got)
		}
		if got := o.tokenOwnerLogin(context.Background(), upstream.Client(), sb); got != "bob" {
			t.Errorf("token B login = %q, want bob", got)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if userCalls["Bearer tok-a"] != 1 || userCalls["Bearer tok-b"] != 1 {
		t.Errorf("GET /user calls = %v, want exactly one per token", userCalls)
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
		url       string
		wantOwner string
		wantRepo  string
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

// TestDeliverToUpstreamRejectsForeignStagedFile asserts the squash safety net:
// upstream renamed a file the task branch modified, so rename detection makes
// merge --squash stage the edit onto the renamed path — a file outside the
// task branch's changes. Delivery must be refused without commit or push, and
// the workspace must return to the task branch clean.
func TestDeliverToUpstreamRejectsForeignStagedFile(t *testing.T) {
	root := t.TempDir()
	upstream := filepath.Join(root, "upstream.git")
	runTestGit(t, root, "init", "--bare", "-b", "main", upstream)

	seed := filepath.Join(root, "seed")
	runTestGit(t, root, "clone", upstream, seed)
	if err := os.WriteFile(filepath.Join(seed, "old.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatalf("write old.txt: %v", err)
	}
	runTestGit(t, seed, "add", "old.txt")
	runTestGit(t, seed, "commit", "-m", "base")
	runTestGit(t, seed, "push", "origin", "main")

	ws := workspaceDir(root, "r", 42)
	if err := os.MkdirAll(filepath.Dir(ws), 0o755); err != nil {
		t.Fatalf("mkdir workspaces: %v", err)
	}
	runTestGit(t, root, "clone", upstream, ws)
	runTestGit(t, ws, "config", "user.name", "Test")
	runTestGit(t, ws, "config", "user.email", "test@example.com")
	branch := "ai/issue-42"
	runTestGit(t, ws, "checkout", "-b", branch)
	if err := os.WriteFile(filepath.Join(ws, "old.txt"), []byte("task\n"), 0o644); err != nil {
		t.Fatalf("write task old.txt: %v", err)
	}
	runTestGit(t, ws, "add", "old.txt")
	runTestGit(t, ws, "commit", "-m", "work")

	// Upstream renames the file the task branch modified.
	seed2 := filepath.Join(root, "seed2")
	runTestGit(t, root, "clone", upstream, seed2)
	runTestGit(t, seed2, "mv", "old.txt", "renamed.txt")
	runTestGit(t, seed2, "commit", "-m", "rename")
	runTestGit(t, seed2, "push", "origin", "main")

	export := exportTarget{
		mode:     exportPushMain,
		settings: upstreamRepoSettings{Provider: "github", URL: upstream},
	}
	o := &orchestrator{cfg: config{WorkspacesDir: root}}
	link, pushed, err := o.deliverToUpstream(context.Background(), export, "o", "r", 42, branch, "Title", "body")
	if err == nil {
		t.Fatal("staged file outside the task branch changes must refuse delivery")
	}
	if pushed || link != "" {
		t.Errorf("refused delivery: got (%q, %v), want (\"\", false)", link, pushed)
	}
	if !strings.Contains(err.Error(), "renamed.txt") {
		t.Errorf("error = %v, want it to name the foreign file renamed.txt", err)
	}

	// Nothing was pushed: upstream main still sits at base + rename.
	if n := gitCount(t, upstream, "rev-list", "--count", "refs/heads/main"); n != 2 {
		t.Errorf("upstream main commits = %d, want 2 (base + rename)", n)
	}
	// The workspace is back on the task branch, clean.
	if cur := strings.TrimSpace(runTestGitOut(t, ws, "rev-parse", "--abbrev-ref", "HEAD")); cur != branch {
		t.Errorf("workspace branch = %q, want %q", cur, branch)
	}
	if st := strings.TrimSpace(runTestGitOut(t, ws, "status", "--porcelain")); st != "" {
		t.Errorf("workspace not clean after refusal: %s", st)
	}
}

// TestDeliverToUpstreamRenameInBranchDelivers asserts the --no-renames guard
// does not false-reject a valid export: the task branch renames old.txt to
// new.txt while upstream concurrently appends a comment to old.txt. The
// allowed set must carry both raw paths, so the squash (which stages the edit
// onto the renamed path) passes the check and is delivered.
func TestDeliverToUpstreamRenameInBranchDelivers(t *testing.T) {
	root := t.TempDir()
	upstream := filepath.Join(root, "upstream.git")
	runTestGit(t, root, "init", "--bare", "-b", "main", upstream)

	seed := filepath.Join(root, "seed")
	runTestGit(t, root, "clone", upstream, seed)
	if err := os.WriteFile(filepath.Join(seed, "old.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatalf("write old.txt: %v", err)
	}
	runTestGit(t, seed, "add", "old.txt")
	runTestGit(t, seed, "commit", "-m", "base")
	runTestGit(t, seed, "push", "origin", "main")

	ws := workspaceDir(root, "r", 42)
	if err := os.MkdirAll(filepath.Dir(ws), 0o755); err != nil {
		t.Fatalf("mkdir workspaces: %v", err)
	}
	runTestGit(t, root, "clone", upstream, ws)
	runTestGit(t, ws, "config", "user.name", "Test")
	runTestGit(t, ws, "config", "user.email", "test@example.com")
	branch := "ai/issue-42"
	runTestGit(t, ws, "checkout", "-b", branch)
	runTestGit(t, ws, "mv", "old.txt", "new.txt")
	runTestGit(t, ws, "commit", "-m", "rename")

	// Upstream appends a comment to the old path in parallel.
	seed2 := filepath.Join(root, "seed2")
	runTestGit(t, root, "clone", upstream, seed2)
	if err := os.WriteFile(filepath.Join(seed2, "old.txt"), []byte("base\nupstream comment\n"), 0o644); err != nil {
		t.Fatalf("write commented old.txt: %v", err)
	}
	runTestGit(t, seed2, "commit", "-am", "comment")
	runTestGit(t, seed2, "push", "origin", "main")

	export := exportTarget{
		mode:     exportPushMain,
		settings: upstreamRepoSettings{Provider: "github", URL: upstream},
	}
	o := &orchestrator{cfg: config{WorkspacesDir: root}}
	link, pushed, err := o.deliverToUpstream(context.Background(), export, "o", "r", 42, branch, "Title", "body")
	if err != nil {
		t.Fatalf("rename inside the task branch must deliver: %v", err)
	}
	if link != "" || !pushed {
		t.Errorf("push_main: got (%q, %v), want (\"\", true)", link, pushed)
	}

	// The delivered tree keeps the rename and the upstream edit merged into
	// new.txt; old.txt is gone.
	tree := strings.TrimSpace(runTestGitOut(t, upstream, "ls-tree", "--name-only", "refs/heads/main"))
	if !strings.Contains(tree, "new.txt") {
		t.Errorf("upstream main tree = %q, want it to contain new.txt", tree)
	}
	if strings.Contains(tree, "old.txt") {
		t.Errorf("upstream main tree = %q, want old.txt gone (renamed)", tree)
	}
	if content := runTestGitOut(t, upstream, "show", "refs/heads/main:new.txt"); !strings.Contains(content, "upstream comment") {
		t.Errorf("new.txt content = %q, want the upstream comment merged in", content)
	}
	if cur := strings.TrimSpace(runTestGitOut(t, ws, "rev-parse", "--abbrev-ref", "HEAD")); cur != branch {
		t.Errorf("workspace branch = %q, want %q", cur, branch)
	}
}

// TestDeliverToUpstreamRestoresBranchOnPushFailure asserts the deferred
// cleanup runs on any post-squash failure: a pre-receive hook rejects the
// push after the squash commit exists locally, and the workspace must still
// return to the task branch with a clean tree (reset --hard first, on a
// context detached from the delivery one).
func TestDeliverToUpstreamRestoresBranchOnPushFailure(t *testing.T) {
	root := t.TempDir()
	ws, branch := newDeliveryWorkspace(t, root, "r", 42)
	upstream := filepath.Join(root, "upstream.git")

	// Reject every push after it arrives: the failure lands after merge
	// --squash and the local commit, exactly the window the cleanup covers.
	hook := filepath.Join(upstream, "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\nexit 1\n"), 0o755); err != nil {
		t.Fatalf("write pre-receive hook: %v", err)
	}

	export := exportTarget{
		mode:     exportPushMain,
		settings: upstreamRepoSettings{Provider: "github", URL: upstream},
	}
	o := &orchestrator{cfg: config{WorkspacesDir: root}}
	link, pushed, err := o.deliverToUpstream(context.Background(), export, "o", "r", 42, branch, "Title", "body")
	if err == nil {
		t.Fatal("rejected push must fail the delivery")
	}
	if !strings.Contains(err.Error(), "push upstream") {
		t.Errorf("error = %v, want a push failure", err)
	}
	if pushed || link != "" {
		t.Errorf("failed delivery: got (%q, %v), want (\"\", false)", link, pushed)
	}
	if n := gitCount(t, upstream, "rev-list", "--count", "refs/heads/main"); n != 1 {
		t.Errorf("upstream main commits = %d, want 1 (nothing delivered)", n)
	}
	if cur := strings.TrimSpace(runTestGitOut(t, ws, "rev-parse", "--abbrev-ref", "HEAD")); cur != branch {
		t.Errorf("workspace branch = %q, want %q", cur, branch)
	}
	if st := strings.TrimSpace(runTestGitOut(t, ws, "status", "--porcelain")); st != "" {
		t.Errorf("workspace not clean after push failure: %s", st)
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

// errTokenTransport fails every request with an error text that carries the
// token, mimicking a proxy or gateway that echoes credentials back.
type errTokenTransport struct{ token string }

func (tr errTokenTransport) RoundTrip(*http.Request) (*http.Response, error) {
	return nil, fmt.Errorf("proxy rejected credentials %s", tr.token)
}

// TestUpstreamAPICallMasksTransportError asserts the transport-error branch of
// upstreamAPICall masks the token exactly like the non-2xx branch.
func TestUpstreamAPICallMasksTransportError(t *testing.T) {
	t.Setenv("UPSTREAM_TEST_TOKEN", "s3cret-token")
	s := upstreamRepoSettings{Provider: "github", APIBase: "http://upstream.invalid", TokenEnv: "UPSTREAM_TEST_TOKEN"}
	client := &http.Client{Transport: errTokenTransport{token: "s3cret-token"}}
	_, err := upstreamAPICall(context.Background(), client, s, http.MethodGet, "http://upstream.invalid/x", nil)
	if err == nil {
		t.Fatal("transport error must fail")
	}
	if strings.Contains(err.Error(), "s3cret-token") {
		t.Errorf("transport error leaks the token: %v", err)
	}
	if !strings.Contains(err.Error(), "***") {
		t.Errorf("transport error must carry the masked marker: %v", err)
	}
}

// serveGitPushable serves repositories under root through the git
// http-backend CGI bridge with receive-pack enabled, so tests can clone AND
// push (the dumb file server in main_test.go's serveGitRepo only serves
// fetch).
func serveGitPushable(t *testing.T, root string) string {
	t.Helper()
	srv := httptest.NewServer(gitCGIHandler(root))
	t.Cleanup(srv.Close)
	return srv.URL
}

// gitCGIHandler bridges HTTP requests to `git http-backend` with receive-pack
// enabled (Gitea enables it by default; plain git disables it), so a test
// server can serve clone AND push for repositories under root.
func gitCGIHandler(root string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cmd := exec.Command("git", "http-backend")
		cmd.Env = append(os.Environ(),
			"GATEWAY_INTERFACE=CGI/1.1",
			"SERVER_NAME="+r.Host,
			"SERVER_PROTOCOL=HTTP/1.1",
			"REQUEST_METHOD="+r.Method,
			"SCRIPT_NAME=",
			"PATH_INFO="+r.URL.Path,
			"QUERY_STRING="+r.URL.RawQuery,
			"CONTENT_TYPE="+r.Header.Get("Content-Type"),
			"GIT_PROJECT_ROOT="+root,
			"GIT_HTTP_EXPORT_ALL=1",
			// Gitea enables receive-pack by default; plain git disables it.
			"GIT_CONFIG_COUNT=1",
			"GIT_CONFIG_KEY_0=http.receivepack",
			"GIT_CONFIG_VALUE_0=true",
		)
		if r.ContentLength >= 0 {
			cmd.Env = append(cmd.Env, "CONTENT_LENGTH="+strconv.FormatInt(r.ContentLength, 10))
		}
		cmd.Stdin = r.Body
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		if err := cmd.Start(); err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		// Replay the CGI headers, then stream the payload through.
		br := bufio.NewReader(stdout)
		header := http.Header{}
		status := http.StatusOK
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				break
			}
			line = strings.TrimRight(line, "\r\n")
			if line == "" {
				break
			}
			k, v, ok := strings.Cut(line, ":")
			if !ok {
				continue
			}
			k, v = strings.TrimSpace(k), strings.TrimSpace(v)
			if strings.EqualFold(k, "Status") {
				if code, err := strconv.Atoi(strings.Fields(v)[0]); err == nil {
					status = code
				}
				continue
			}
			header.Add(k, v)
		}
		for k, vs := range header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(status)
		_, _ = io.Copy(w, br)
		_ = cmd.Wait()
	})
}

func TestSyncUpstreamBaseBranch(t *testing.T) {
	// Pushable Gitea remote plus a local bare upstream. ws clones the Gitea
	// remote; useed clones the same history and adds an upstream commit, so
	// the mirror push refs/remotes/upstream/main -> refs/heads/main is a
	// fast-forward.
	root := t.TempDir()
	gitea := filepath.Join(root, "f", "r.git")
	if err := os.MkdirAll(filepath.Dir(gitea), 0o755); err != nil {
		t.Fatalf("mkdir gitea owner dir: %v", err)
	}
	runTestGit(t, root, "init", "--bare", "-b", "main", gitea)
	giteaURL := serveGitPushable(t, root)

	seed := filepath.Join(root, "seed")
	runTestGit(t, root, "clone", gitea, seed)
	runTestGit(t, seed, "commit", "--allow-empty", "-m", "base")
	runTestGit(t, seed, "push", "origin", "main")
	base := strings.TrimSpace(runTestGitOut(t, seed, "rev-parse", "HEAD"))

	ws := filepath.Join(root, "ws")
	runTestGit(t, root, "clone", giteaURL+"/f/r.git", ws)
	runTestGit(t, ws, "config", "user.name", "Test")
	runTestGit(t, ws, "config", "user.email", "test@example.com")

	upstream := filepath.Join(root, "upstream.git")
	runTestGit(t, root, "init", "--bare", "-b", "main", upstream)
	useed := filepath.Join(root, "seed-upstream")
	runTestGit(t, root, "clone", gitea, useed)
	runTestGit(t, useed, "commit", "--allow-empty", "-m", "upstream base")
	runTestGit(t, useed, "push", upstream, "main")

	s := upstreamRepoSettings{Provider: "github", URL: upstream}
	cfg := config{GiteaURL: giteaURL}
	up := strings.TrimSpace(runTestGitOut(t, useed, "rev-parse", "HEAD"))
	if up == base {
		t.Fatal("test setup: upstream tip must differ from the Gitea base")
	}

	// Fast-forward mirror: the upstream tip lands in refs/remotes/upstream/main,
	// is pushed onto the Gitea main and the workspace origin/main tracking ref
	// is updated to the mirrored tip.
	if !syncUpstreamBaseBranch(t.Context(), cfg, "f", "r", ws, s) {
		t.Fatal("ff sync must report success")
	}
	if remote := strings.TrimSpace(runTestGitOut(t, ws, "rev-parse", "refs/remotes/upstream/main")); remote != up {
		t.Errorf("upstream/main = %s, want upstream tip %s", remote, up)
	}
	if mirrored := strings.TrimSpace(runTestGitOut(t, gitea, "rev-parse", "refs/heads/main")); mirrored != up {
		t.Errorf("gitea main = %s, want mirrored upstream tip %s", mirrored, up)
	}
	if after := strings.TrimSpace(runTestGitOut(t, ws, "rev-parse", "refs/remotes/origin/main")); after != up {
		t.Errorf("origin/main = %s, want update-ref to %s", after, up)
	}

	// Upstream and Gitea main now sit at the same tip: the sync short-circuits
	// without touching anything.
	if !syncUpstreamBaseBranch(t.Context(), cfg, "f", "r", ws, s) {
		t.Fatal("equal-tip sync must report success")
	}

	// Divergence on both sides: a second upstream commit plus a manual commit
	// on the Gitea main make the mirror push non-fast-forward — it is refused,
	// the Gitea main stays untouched and the sync still reports success (the
	// refs/remotes/upstream ref is fresh either way).
	runTestGit(t, useed, "commit", "--allow-empty", "-m", "upstream second")
	runTestGit(t, useed, "push", upstream, "main")
	secondTip := strings.TrimSpace(runTestGitOut(t, useed, "rev-parse", "HEAD"))
	seed2 := filepath.Join(root, "seed2")
	runTestGit(t, root, "clone", giteaURL+"/f/r.git", seed2)
	runTestGit(t, seed2, "config", "user.name", "Test")
	runTestGit(t, seed2, "config", "user.email", "test@example.com")
	runTestGit(t, seed2, "commit", "--allow-empty", "-m", "manual main commit")
	runTestGit(t, seed2, "push", "origin", "main")
	manual := strings.TrimSpace(runTestGitOut(t, seed2, "rev-parse", "HEAD"))
	if !syncUpstreamBaseBranch(t.Context(), cfg, "f", "r", ws, s) {
		t.Fatal("rejected mirror push must still report success")
	}
	if kept := strings.TrimSpace(runTestGitOut(t, gitea, "rev-parse", "refs/heads/main")); kept != manual {
		t.Errorf("gitea main moved on rejected push: %s, want unchanged %s", kept, manual)
	}
	if after := strings.TrimSpace(runTestGitOut(t, ws, "rev-parse", "refs/remotes/origin/main")); after != up {
		t.Errorf("origin/main moved on rejected push: %s, want unchanged %s", after, up)
	}

	// Unreachable upstream: the strict fetch fails, nothing is touched.
	broken := upstreamRepoSettings{Provider: "github", URL: filepath.Join(root, "missing.git")}
	if syncUpstreamBaseBranch(t.Context(), cfg, "f", "r", ws, broken) {
		t.Error("failed fetch must report failure")
	}
	if kept := strings.TrimSpace(runTestGitOut(t, ws, "rev-parse", "refs/remotes/upstream/main")); kept != secondTip {
		t.Errorf("upstream/main moved on fetch failure: %q, want unchanged %q", kept, secondTip)
	}
}

// TestSyncUpstreamBaseBranchMasksGiteaTokenOnRejectedPush asserts the mirror
// push masks cfg.GiteaToken, not the upstream token: the Gitea clone URL
// carries cfg.GiteaToken in its authority, so masking with the upstream token
// would leak it verbatim into the rejection warning.
func TestSyncUpstreamBaseBranchMasksGiteaTokenOnRejectedPush(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	root := t.TempDir()
	gitea := filepath.Join(root, "f", "r.git")
	if err := os.MkdirAll(filepath.Dir(gitea), 0o755); err != nil {
		t.Fatalf("mkdir gitea owner dir: %v", err)
	}
	runTestGit(t, root, "init", "--bare", "-b", "main", gitea)
	giteaURL := serveGitPushable(t, root)

	seed := filepath.Join(root, "seed")
	runTestGit(t, root, "clone", gitea, seed)
	runTestGit(t, seed, "commit", "--allow-empty", "-m", "base")
	runTestGit(t, seed, "push", "origin", "main")

	ws := filepath.Join(root, "ws")
	runTestGit(t, root, "clone", giteaURL+"/f/r.git", ws)

	upstream := filepath.Join(root, "upstream.git")
	runTestGit(t, root, "init", "--bare", "-b", "main", upstream)
	useed := filepath.Join(root, "seed-upstream")
	runTestGit(t, root, "clone", gitea, useed)
	runTestGit(t, useed, "commit", "--allow-empty", "-m", "upstream commit")
	runTestGit(t, useed, "push", upstream, "main")

	// A manual commit on Gitea main makes the mirror push of the upstream tip
	// non-fast-forward, so it is refused.
	seed2 := filepath.Join(root, "seed2")
	runTestGit(t, root, "clone", giteaURL+"/f/r.git", seed2)
	runTestGit(t, seed2, "commit", "--allow-empty", "-m", "manual main commit")
	runTestGit(t, seed2, "push", "origin", "main")

	t.Setenv("UPSTREAM_MASK_TEST_TOKEN", "upstream-secret-token")
	s := upstreamRepoSettings{Provider: "github", URL: upstream, TokenEnv: "UPSTREAM_MASK_TEST_TOKEN"}
	cfg := config{GiteaURL: giteaURL, GiteaToken: "gitea-secret-token"}

	if !syncUpstreamBaseBranch(t.Context(), cfg, "f", "r", ws, s) {
		t.Fatal("rejected mirror push must still report success")
	}
	log := buf.String()
	if !strings.Contains(log, "mirror push rejected") {
		t.Fatalf("expected the rejection warning in the log, got: %s", log)
	}
	if strings.Contains(log, cfg.GiteaToken) {
		t.Errorf("warning log leaks cfg.GiteaToken: %s", log)
	}
	if !strings.Contains(log, "***") {
		t.Errorf("warning log must mask the Gitea token with ***: %s", log)
	}
}

// TestLookupUpstreamPRGitHubMergedAt asserts the GitHub lookup carries
// server-side head/base filters and reads merged_at — the list endpoint has
// no boolean "merged" field — to tell merged from closed.
func TestLookupUpstreamPRGitHubMergedAt(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantState string
		wantNum   int64
	}{
		{"merged via merged_at, no merged bool",
			`[{"number": 7, "html_url": "https://github.com/o/r/pull/7", "state": "closed", "merged_at": "2026-12-26T10:00:00Z", "head": {"ref": "export/issue-7"}}]`,
			"merged", 7},
		{"closed without merged_at",
			`[{"number": 8, "html_url": "https://github.com/o/r/pull/8", "state": "closed", "head": {"ref": "export/issue-7"}}]`,
			"closed", 8},
		{"open",
			`[{"number": 9, "html_url": "https://github.com/o/r/pull/9", "state": "open", "head": {"ref": "export/issue-7"}}]`,
			"open", 9},
		{"base.ref mismatch is ignored",
			`[
				{"number": 10, "html_url": "https://github.com/o/r/pull/10", "state": "closed", "head": {"ref": "export/issue-7"}, "base": {"ref": "release"}},
				{"number": 11, "html_url": "https://github.com/o/r/pull/11", "state": "open", "head": {"ref": "export/issue-7"}, "base": {"ref": "main"}}
			]`,
			"open", 11},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotHead, gotBase string
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				gotHead, gotBase = q.Get("head"), q.Get("base")
				if q.Get("state") != "all" || q.Get("per_page") != "100" {
					t.Errorf("query = %v, want state=all and per_page=100", q)
				}
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			info, err := lookupUpstreamPR(t.Context(), srv.Client(),
				upstreamRepoSettings{Provider: "github", APIBase: srv.URL}, "o", "r", "export/issue-7", "main")
			if err != nil {
				t.Fatalf("lookup: %v", err)
			}
			if info.state != tt.wantState || info.number != tt.wantNum {
				t.Errorf("info = %+v, want state %q number %d", info, tt.wantState, tt.wantNum)
			}
			if gotHead != "o:export/issue-7" || gotBase != "main" {
				t.Errorf("head/base query = %q/%q, want o:export/issue-7/main", gotHead, gotBase)
			}
		})
	}
}

// TestLookupUpstreamPRGitLabTargetFilter asserts the GitLab lookup sends
// source_branch and target_branch server-side and only accepts MRs whose
// target_branch matches, mapping merged through gitLabPRState.
func TestLookupUpstreamPRGitLabTargetFilter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if q.Get("source_branch") != "feat/x" || q.Get("target_branch") != "main" {
			t.Errorf("query = %v, want source/target filters", q)
		}
		w.Header().Set("Content-Type", "application/json")
		// First MR shares the source branch but targets release: the
		// client-side pair match must skip it for the second one.
		_, _ = w.Write([]byte(`[
			{"iid": 1, "web_url": "https://gitlab.com/o/r/-/merge_requests/1", "state": "opened", "source_branch": "feat/x", "target_branch": "release"},
			{"iid": 2, "web_url": "https://gitlab.com/o/r/-/merge_requests/2", "state": "merged", "source_branch": "feat/x", "target_branch": "main"}
		]`))
	}))
	defer srv.Close()

	info, err := lookupUpstreamPR(t.Context(), srv.Client(),
		upstreamRepoSettings{Provider: "gitlab", APIBase: srv.URL}, "o", "r", "feat/x", "main")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if info.state != "merged" || info.number != 2 || info.link != "https://gitlab.com/o/r/-/merge_requests/2" {
		t.Errorf("info = %+v, want the target-matched merged MR #2", info)
	}
}

// TestLookupUpstreamPRPrefersOpenOverOldClosed asserts the lookup walks every
// match instead of returning the first: an old closed PR on the same export
// branch must not shadow a newer open one, and with no open entry the highest
// number wins.
func TestLookupUpstreamPRPrefersOpenOverOldClosed(t *testing.T) {
	tests := []struct {
		name      string
		body      string
		wantState string
		wantNum   int64
	}{
		{"open beats old closed",
			`[
				{"number": 3, "html_url": "https://github.com/o/r/pull/3", "state": "closed", "head": {"ref": "export/issue-7"}},
				{"number": 9, "html_url": "https://github.com/o/r/pull/9", "state": "open", "head": {"ref": "export/issue-7"}}
			]`,
			"open", 9},
		{"no open: highest number wins",
			`[
				{"number": 5, "html_url": "https://github.com/o/r/pull/5", "state": "closed", "merged_at": "2026-12-01T10:00:00Z", "head": {"ref": "export/issue-7"}},
				{"number": 12, "html_url": "https://github.com/o/r/pull/12", "state": "closed", "head": {"ref": "export/issue-7"}}
			]`,
			"closed", 12},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			info, err := lookupUpstreamPR(t.Context(), srv.Client(),
				upstreamRepoSettings{Provider: "github", APIBase: srv.URL}, "o", "r", "export/issue-7", "main")
			if err != nil {
				t.Fatalf("lookup: %v", err)
			}
			if info.state != tt.wantState || info.number != tt.wantNum {
				t.Errorf("info = %+v, want state %q number %d", info, tt.wantState, tt.wantNum)
			}
		})
	}
}

// TestLookupUpstreamPRGitLabPrefersOpenOverOldClosed is the GitLab counterpart:
// an old closed MR must not shadow a newer open one on the same branch pair.
func TestLookupUpstreamPRGitLabPrefersOpenOverOldClosed(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[
			{"iid": 1, "web_url": "https://gitlab.com/o/r/-/merge_requests/1", "state": "closed", "source_branch": "feat/x", "target_branch": "main"},
			{"iid": 4, "web_url": "https://gitlab.com/o/r/-/merge_requests/4", "state": "opened", "source_branch": "feat/x", "target_branch": "main"}
		]`))
	}))
	defer srv.Close()

	info, err := lookupUpstreamPR(t.Context(), srv.Client(),
		upstreamRepoSettings{Provider: "gitlab", APIBase: srv.URL}, "o", "r", "feat/x", "main")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if info.state != "open" || info.number != 4 {
		t.Errorf("info = %+v, want the open MR !4 over the old closed !1", info)
	}
}

// TestLookupUpstreamPRWalksAllPages asserts a full first page (100 entries, no
// match) does not end the lookup: the match on page 2 must still be found.
func TestLookupUpstreamPRWalksAllPages(t *testing.T) {
	var filler strings.Builder
	filler.WriteString("[")
	for i := range 100 {
		if i > 0 {
			filler.WriteString(",")
		}
		fmt.Fprintf(&filler, `{"number": %d, "html_url": "https://github.com/o/r/pull/%d", "state": "open", "head": {"ref": "other/branch-%d"}}`, i+1, i+1, i+1)
	}
	filler.WriteString("]")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "2" {
			_, _ = w.Write([]byte(`[{"number": 101, "html_url": "https://github.com/o/r/pull/101", "state": "open", "head": {"ref": "export/issue-7"}}]`))
			return
		}
		_, _ = w.Write([]byte(filler.String()))
	}))
	defer srv.Close()

	info, err := lookupUpstreamPR(t.Context(), srv.Client(),
		upstreamRepoSettings{Provider: "github", APIBase: srv.URL}, "o", "r", "export/issue-7", "main")
	if err != nil {
		t.Fatalf("lookup: %v", err)
	}
	if info.number != 101 || info.state != "open" {
		t.Errorf("info = %+v, want the page-2 match #101", info)
	}
}

// ---- issue #37: external number extraction, clean body, sync loop ----

func TestExtractExternalIssueNumber(t *testing.T) {
	tests := []struct {
		name  string
		title string
		body  string
		want  string
	}{
		{"mention in title", "feat: X (Upstream issue: #123)", "", "123"},
		{"mention in body", "feat: X", "Upstream issue: #123", "123"},
		{"external without hash", "feat: X", "external issue: 123", "123"},
		{"github url", "feat: X", "see https://github.com/o/r/issues/456", "456"},
		{"gitlab url", "feat: X", "see https://gitlab.com/grp/proj/-/issues/7", "7"},
		{"mention wins over url", "Upstream issue: #123", "https://github.com/o/r/issues/456", "123"},
		{"title wins over body", "Upstream issue: #11", "Upstream issue: #22", "11"},
		{"no number", "feat: X", "just a plain body", ""},
		{"zero is not a number", "feat: X", "Upstream issue: #0", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := extractExternalIssueNumber(tt.title, tt.body); got != tt.want {
				t.Errorf("extractExternalIssueNumber(%q, %q) = %q, want %q", tt.title, tt.body, got, tt.want)
			}
		})
	}
}

func TestUpstreamExportBranch(t *testing.T) {
	if got := upstreamExportBranch("feat: X", "Upstream issue: #123", 42); got != "export/issue-123" {
		t.Errorf("explicit number: got %q, want export/issue-123", got)
	}
	if got := upstreamExportBranch("feat: X", "plain body", 42); got != "export/issue-42" {
		t.Errorf("default: got %q, want export/issue-42", got)
	}
	// The Gitea-internal ai/ prefix must never leak into an export branch.
	for _, body := range []string{"", "Upstream issue: #123"} {
		if got := upstreamExportBranch("feat: X", body, 42); strings.HasPrefix(got, "ai/") {
			t.Errorf("export branch %q must not use the ai/ prefix", got)
		}
	}
}

func TestBuildUpstreamPRBody(t *testing.T) {
	issueBody := "Implement feature X.\nParent issue: #7\nCloses #7\n\n" +
		agentPRSectionHeaders[0] + "\nplan text\n\n" +
		agentPRSectionHeaders[1] + "\ncoder text\n\n" +
		agentPRSectionHeaders[2] + "\nreview text\n\n" +
		"Upstream issue: #123\n"

	got := buildUpstreamPRBody("feat: X", issueBody)
	if !strings.HasPrefix(got, "Closes #123\n\n") {
		t.Errorf("explicit external number: body must start with Closes #123, got %q", got)
	}
	for _, banned := range []string{"plan text", "coder text", "review text", "Parent issue: #7", "Closes #7", agentPRSectionHeaders[0], agentPRSectionHeaders[1], agentPRSectionHeaders[2]} {
		if strings.Contains(got, banned) {
			t.Errorf("clean body must not contain %q:\n%s", banned, got)
		}
	}
	if !strings.Contains(got, "Implement feature X.") {
		t.Errorf("clean body must keep the original issue text:\n%s", got)
	}

	// No explicit external number: no Closes line at all (a random upstream
	// issue with the same number must not be closed), internal directives gone.
	got = buildUpstreamPRBody("feat: X", "Implement feature X.\nFixes #7\nResolves #7\n")
	if strings.Contains(got, "Closes") || strings.Contains(got, "Fixes") || strings.Contains(got, "Resolves") {
		t.Errorf("body without external number must carry no directive lines:\n%s", got)
	}
	if !strings.Contains(got, "Implement feature X.") {
		t.Errorf("clean body must keep the original issue text:\n%s", got)
	}

	// Mention in the title only is enough for the Closes line.
	got = buildUpstreamPRBody("feat: X (External issue: 123)", "plain body\n")
	if !strings.HasPrefix(got, "Closes #123\n\n") {
		t.Errorf("title mention: body must start with Closes #123, got %q", got)
	}
}

// syncRecorder captures the Gitea side effects of one sync pass.
type syncRecorder struct {
	mu           sync.Mutex
	closedPRs    []int64
	closedIssues []int64
	labelRemoval []int64
	labelLists   int
	comments     []string
}

func (r *syncRecorder) addClosedPR(n int64) {
	r.mu.Lock()
	r.closedPRs = append(r.closedPRs, n)
	r.mu.Unlock()
}
func (r *syncRecorder) addClosedIssue(n int64) {
	r.mu.Lock()
	r.closedIssues = append(r.closedIssues, n)
	r.mu.Unlock()
}
func (r *syncRecorder) addLabelRemoval(n int64) {
	r.mu.Lock()
	r.labelRemoval = append(r.labelRemoval, n)
	r.mu.Unlock()
}
func (r *syncRecorder) addLabelList() {
	r.mu.Lock()
	r.labelLists++
	r.mu.Unlock()
}
func (r *syncRecorder) addComment(b string) {
	r.mu.Lock()
	r.comments = append(r.comments, b)
	r.mu.Unlock()
}

func (r *syncRecorder) hasClosedPR(n int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.closedPRs, n)
}

func (r *syncRecorder) hasClosedIssue(n int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.closedIssues, n)
}

func (r *syncRecorder) hasLabelRemoval(n int64) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Contains(r.labelRemoval, n)
}

func (r *syncRecorder) labelListCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.labelLists
}

func (r *syncRecorder) commentedWith(substr string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.comments {
		if strings.Contains(c, substr) {
			return true
		}
	}
	return false
}

// newSyncHarness wires an orchestrator to a fake Gitea (one open ai/issue-42
// PR and its source issue) and a fake upstream GitHub API (the fate and
// comments of export/issue-42). pullList is the JSON array the upstream
// /pulls endpoint returns; comments maps upstream comment endpoint paths to
// their JSON payloads; seedState pre-populates upstream-state.json.
func newSyncHarness(t *testing.T, pullList string, comments map[string]string, seedState map[string]upstreamSyncState) (*orchestrator, *syncRecorder, string) {
	t.Helper()
	rec := &syncRecorder{}

	gitea := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/pulls":
			_, _ = w.Write([]byte(`[{"index": 5, "number": 5, "head": {"ref": "ai/issue-42"}}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/issues/42":
			_, _ = w.Write([]byte(`{"number": 42, "title": "feat: X", "body": "plain issue body",
				"labels": [{"id": 11, "name": "ai-upstream-pr"}], "state": "open"}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/labels":
			rec.addLabelList()
			_, _ = w.Write([]byte(`[{"id": 9, "name": "` + labelReadyHuman + `"}]`))
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/repos/o/r/issues/"):
			// /issues/<index>/labels/<id>: record which index lost the label.
			rest := strings.TrimPrefix(r.URL.Path, "/api/v1/repos/o/r/issues/")
			idx, _, _ := strings.Cut(rest, "/")
			n, _ := strconv.Atoi(idx)
			rec.addLabelRemoval(int64(n))
			w.WriteHeader(http.StatusNoContent)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/o/r/issues/42/comments":
			var opt struct {
				Body string `json:"body"`
			}
			_ = json.UnmarshalRead(r.Body, &opt)
			rec.addComment(opt.Body)
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id": 1}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/o/r/pulls/5":
			var opt struct {
				State string `json:"state"`
			}
			_ = json.UnmarshalRead(r.Body, &opt)
			if opt.State == string(codegitea.StateClosed) {
				rec.addClosedPR(5)
			}
			_, _ = w.Write([]byte(`{"index": 5, "number": 5}`))
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/repos/o/r/issues/42":
			var opt struct {
				State string `json:"state"`
			}
			_ = json.UnmarshalRead(r.Body, &opt)
			if opt.State == string(codegitea.StateClosed) {
				rec.addClosedIssue(42)
			}
			_, _ = w.Write([]byte(`{"number": 42}`))
		default:
			t.Errorf("unexpected gitea request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(gitea.Close)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"login": "bot-owner"}`))
		case "/repos/o/r/pulls":
			_, _ = w.Write([]byte(pullList))
		case "/repos/o/r/issues/71/comments", "/repos/o/r/pulls/71/comments", "/repos/o/r/pulls/71/reviews":
			if body, ok := comments[r.URL.Path]; ok {
				_, _ = w.Write([]byte(body))
				return
			}
			_, _ = w.Write([]byte(`[]`))
		default:
			t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)

	upstreams := writeUpstreamsFile(t, fmt.Sprintf(`{"o/r": {"provider": "github", "url": "https://example.com/upstream.git", "api_base": %q, "token_env": "SYNC_TEST_TOKEN", "default_export": "pr"}}`, upstream.URL))
	statePath := filepath.Join(t.TempDir(), "upstream-state.json")
	if len(seedState) > 0 {
		if err := saveUpstreamState(statePath, seedState); err != nil {
			t.Fatalf("seed sync state: %v", err)
		}
	}
	t.Setenv("SYNC_TEST_TOKEN", "tok")

	o := newTestOrchestratorWithGitea(t, gitea.URL)
	o.cfg.UpstreamsFile = upstreams
	o.cfg.UpstreamsStateFile = statePath
	return o, rec, statePath
}

const mergedPullList = `[{"number": 71, "html_url": "https://github.com/o/r/pull/71", "state": "closed", "merged": true, "head": {"ref": "export/issue-42"}}]`
const closedPullList = `[{"number": 71, "html_url": "https://github.com/o/r/pull/71", "state": "closed", "merged": false, "head": {"ref": "export/issue-42"}}]`
const openPullList = `[{"number": 71, "html_url": "https://github.com/o/r/pull/71", "state": "open", "head": {"ref": "export/issue-42"}}]`

// TestSyncUpstreamPRsMerged: a merged upstream PR closes the local PR without
// merging and closes the source issue; the state key is dropped.
func TestSyncUpstreamPRsMerged(t *testing.T) {
	o, rec, statePath := newSyncHarness(t, mergedPullList, nil, map[string]upstreamSyncState{
		"o/r#42": {AutoRounds: 2, LastIssueCommentID: 50},
	})
	o.syncUpstreamPRs(context.Background())

	if !rec.hasClosedPR(5) {
		t.Error("local PR must be closed")
	}
	if !rec.hasClosedIssue(42) {
		t.Error("source issue must be closed on upstream merge")
	}
	if !rec.hasLabelRemoval(5) || !rec.hasLabelRemoval(42) {
		t.Errorf("ready-for-human must come off PR and issue, removals = %v", rec.labelRemoval)
	}
	if n := rec.labelListCount(); n != 1 {
		t.Errorf("GET labels must be called exactly once for both removals, got %d", n)
	}
	if !rec.commentedWith("https://github.com/o/r/pull/71") {
		t.Errorf("issue must carry a comment with the upstream link, comments = %v", rec.comments)
	}
	st, err := loadUpstreamState(statePath)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if _, ok := st["o/r#42"]; ok {
		t.Error("state key must be dropped after the terminal fate")
	}
}

// TestSyncUpstreamPRsClosed: a closed-without-merge upstream PR closes the
// local PR but leaves the source issue open; the state key is dropped.
func TestSyncUpstreamPRsClosed(t *testing.T) {
	o, rec, statePath := newSyncHarness(t, closedPullList, nil, map[string]upstreamSyncState{
		"o/r#42": {AutoRounds: 1},
	})
	o.syncUpstreamPRs(context.Background())

	if !rec.hasClosedPR(5) {
		t.Error("local PR must be closed")
	}
	if rec.hasClosedIssue(42) {
		t.Error("source issue must stay open when the upstream PR was closed without merge")
	}
	if !rec.commentedWith("https://github.com/o/r/pull/71") {
		t.Errorf("issue must carry a comment with the upstream link, comments = %v", rec.comments)
	}
	st, err := loadUpstreamState(statePath)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if _, ok := st["o/r#42"]; ok {
		t.Error("state key must be dropped after the terminal fate")
	}
}

// TestSyncOneUpstreamPRUsesFreshSettings: an api_base/base_branch edit in the
// upstreams file between the tick start (loadUpstreamReposFile snapshot) and
// PR processing must take effect — the lookup queries the NEW api_base with
// the NEW base branch, never the stale snapshot settings.
func TestSyncOneUpstreamPRUsesFreshSettings(t *testing.T) {
	stale := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("stale api_base must not be queried: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(stale.Close)

	var (
		mu     sync.Mutex
		lookup url.Values
	)
	fresh := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/repos/o/r/pulls" {
			mu.Lock()
			lookup = r.URL.Query()
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`[]`)) // no upstream PR yet: the lookup ends the reconcile
			return
		}
		t.Errorf("unexpected fresh-upstream request: %s %s", r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNotFound)
	}))
	t.Cleanup(fresh.Close)

	upstreams := writeUpstreamsFile(t, fmt.Sprintf(`{"o/r": {"provider": "github", "url": "https://example.com/upstream.git", "api_base": %q, "base_branch": "main", "token_env": "SYNC_TEST_TOKEN", "default_export": "pr"}}`, stale.URL))
	updated := fmt.Sprintf(`{"o/r": {"provider": "github", "url": "https://example.com/upstream.git", "api_base": %q, "base_branch": "release", "token_env": "SYNC_TEST_TOKEN", "default_export": "pr"}}`, fresh.URL)

	gitea := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/pulls":
			_, _ = w.Write([]byte(`[{"index": 5, "number": 5, "head": {"ref": "ai/issue-42"}}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/issues/42":
			// The hot edit lands between the tick snapshot and resolveTaskExport.
			if err := os.WriteFile(upstreams, []byte(updated), 0o644); err != nil {
				t.Errorf("rewrite upstreams file: %v", err)
			}
			_, _ = w.Write([]byte(`{"number": 42, "title": "feat: X", "body": "plain issue body",
				"labels": [{"id": 11, "name": "ai-upstream-pr"}], "state": "open"}`))
		default:
			t.Errorf("unexpected gitea request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(gitea.Close)

	t.Setenv("SYNC_TEST_TOKEN", "tok")
	o := newTestOrchestratorWithGitea(t, gitea.URL)
	o.cfg.UpstreamsFile = upstreams
	o.cfg.UpstreamsStateFile = filepath.Join(t.TempDir(), "upstream-state.json")

	o.syncUpstreamPRs(context.Background())

	mu.Lock()
	defer mu.Unlock()
	if lookup == nil {
		t.Fatal("fresh api_base was never queried for the export PR")
	}
	if got := lookup.Get("base"); got != "release" {
		t.Errorf("lookup base = %q, want release (fresh base_branch)", got)
	}
	if got := lookup.Get("head"); got != "o:export/issue-42" {
		t.Errorf("lookup head = %q, want o:export/issue-42", got)
	}
}

// TestSyncUpstreamPRsOpen covers the open-PR path: token-owner comments are
// filtered, the rest travel into task.externalFeedback and the local PR
// comment, the cursors persist to disk (a second pass does not duplicate),
// and the auto-round cap stops further rounds.
func TestSyncUpstreamPRsOpen(t *testing.T) {
	comments := map[string]string{
		"/repos/o/r/issues/71/comments": `[
			{"id": 101, "body": "please fix X", "user": {"login": "human"}},
			{"id": 102, "body": "owner remark", "user": {"login": "bot-owner"}}
		]`,
		"/repos/o/r/pulls/71/comments": `[{"id": 201, "body": "nit: naming", "user": {"login": "human"}}]`,
		"/repos/o/r/pulls/71/reviews":  `[{"id": 301, "body": "approve after fix", "user": {"login": "human"}}]`,
	}
	o, rec, statePath := newSyncHarness(t, openPullList, comments, nil)

	o.syncUpstreamPRs(context.Background())

	// One revision task carries the human feedback (token-owner remark out).
	if o.taskQueue.len() != 1 {
		t.Fatalf("queued tasks = %d, want 1", o.taskQueue.len())
	}
	task1, ok := o.taskQueue.pop()
	if !ok {
		t.Fatal("task queue empty despite len check")
	}
	if !task1.isRevision || task1.prIndex != 5 || !task1.skipArchitect || task1.autoMerge {
		t.Errorf("task = %+v, want revision on PR 5, skipArchitect, no autoMerge", task1)
	}
	if task1.export.mode != exportPR {
		t.Errorf("task export mode = %q, want pr", task1.export.mode)
	}
	for _, want := range []string{"please fix X", "nit: naming", "approve after fix"} {
		if !strings.Contains(task1.externalFeedback, want) {
			t.Errorf("externalFeedback must carry %q:\n%s", want, task1.externalFeedback)
		}
	}
	if strings.Contains(task1.externalFeedback, "owner remark") {
		t.Errorf("token-owner comment must be filtered:\n%s", task1.externalFeedback)
	}
	if !rec.commentedWith("доработку") {
		t.Errorf("local PR must carry the revision notice, comments = %v", rec.comments)
	}

	// Cursors and round counter persisted atomically to the state file.
	st, err := loadUpstreamState(statePath)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	entry, ok := st["o/r#42"]
	if !ok {
		t.Fatal("state entry missing after revision")
	}
	if entry.LastIssueCommentID != 102 || entry.LastReviewCommentID != 201 || entry.LastReviewID != 301 {
		t.Errorf("cursors = %+v, want issue=102 reviewComment=201 review=301", entry)
	}
	if entry.AutoRounds != 1 {
		t.Errorf("autoRounds = %d, want 1", entry.AutoRounds)
	}

	// Second pass: cursors on disk keep the comments from being re-sent.
	o.store.release("o/r#42")
	o.syncUpstreamPRs(context.Background())
	if o.taskQueue.len() != 0 {
		t.Fatalf("second pass must not duplicate the revision, queued = %d", o.taskQueue.len())
	}
}

// TestSyncUpstreamPRsOwnerOnlyAdvancesCursors: when only token-owner comments
// arrived (all filtered out), the cursors still move past them on disk — no
// auto round is consumed and no revision is queued.
func TestSyncUpstreamPRsOwnerOnlyAdvancesCursors(t *testing.T) {
	comments := map[string]string{
		"/repos/o/r/issues/71/comments": `[{"id": 105, "body": "owner remark", "user": {"login": "bot-owner"}}]`,
	}
	o, rec, statePath := newSyncHarness(t, openPullList, comments, map[string]upstreamSyncState{
		"o/r#42": {AutoRounds: 1, LastIssueCommentID: 100},
	})
	o.syncUpstreamPRs(context.Background())

	if o.taskQueue.len() != 0 {
		t.Fatalf("owner-only comments must not queue a revision, queued = %d", o.taskQueue.len())
	}
	if rec.commentedWith("доработку") {
		t.Errorf("no revision notice must be posted, comments = %v", rec.comments)
	}
	st, err := loadUpstreamState(statePath)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	entry, ok := st["o/r#42"]
	if !ok {
		t.Fatal("state entry missing")
	}
	if entry.LastIssueCommentID != 105 {
		t.Errorf("cursor must advance past the filtered comment: %+v", entry)
	}
	if entry.AutoRounds != 1 {
		t.Errorf("autoRounds must not grow without feedback: %d, want 1", entry.AutoRounds)
	}
}

// TestSyncUpstreamPRsAutoRoundsCap: at maxUpstreamAutoRounds the loop stops
// queueing revisions and leaves the cursors untouched.
func TestSyncUpstreamPRsAutoRoundsCap(t *testing.T) {
	comments := map[string]string{
		"/repos/o/r/issues/71/comments": `[{"id": 101, "body": "please fix X", "user": {"login": "human"}}]`,
	}
	o, _, statePath := newSyncHarness(t, openPullList, comments, map[string]upstreamSyncState{
		"o/r#42": {AutoRounds: maxUpstreamAutoRounds},
	})
	o.syncUpstreamPRs(context.Background())

	if o.taskQueue.len() != 0 {
		t.Fatalf("auto rounds exhausted: queued = %d, want 0", o.taskQueue.len())
	}
	st, err := loadUpstreamState(statePath)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	entry := st["o/r#42"]
	if entry.AutoRounds != maxUpstreamAutoRounds || entry.LastIssueCommentID != 0 {
		t.Errorf("state = %+v, want unchanged (rounds=%d, cursors=0)", entry, maxUpstreamAutoRounds)
	}
}

// TestSyncUpstreamPRsQueueFull: a full task queue releases the dedup key and
// leaves the cursors unadvanced so the next pass retries.
func TestSyncUpstreamPRsQueueFull(t *testing.T) {
	comments := map[string]string{
		"/repos/o/r/issues/71/comments": `[{"id": 101, "body": "please fix X", "user": {"login": "human"}}]`,
	}
	o, _, statePath := newSyncHarness(t, openPullList, comments, nil)
	for i := 0; i < taskQueueBuffer; i++ {
		o.taskQueue.tryEnqueue(task{key: "filler"})
	}

	o.syncUpstreamPRs(context.Background())

	if o.taskQueue.len() != taskQueueBuffer {
		t.Errorf("queue must stay full, len = %d, want %d", o.taskQueue.len(), taskQueueBuffer)
	}
	if o.store.contains("o/r#42") {
		t.Error("dedup key must be released when the queue is full")
	}
	st, err := loadUpstreamState(statePath)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if entry, ok := st["o/r#42"]; ok && entry.LastIssueCommentID != 0 {
		t.Errorf("cursors must not advance on a full queue: %+v", entry)
	}
}

// TestSyncUpstreamPRsCursorsNeverGoBack: an empty issue thread must not roll
// back a previously saved LastIssueCommentID when new review comments arrive
// on the pulls endpoint — the revision path saves cursors monotonically.
func TestSyncUpstreamPRsCursorsNeverGoBack(t *testing.T) {
	comments := map[string]string{
		"/repos/o/r/issues/71/comments": `[]`,
		"/repos/o/r/pulls/71/comments":  `[{"id": 201, "body": "nit: naming", "user": {"login": "human"}}]`,
	}
	o, _, statePath := newSyncHarness(t, openPullList, comments, map[string]upstreamSyncState{
		"o/r#42": {LastIssueCommentID: 50},
	})
	o.syncUpstreamPRs(context.Background())

	if o.taskQueue.len() != 1 {
		t.Fatalf("queued tasks = %d, want 1", o.taskQueue.len())
	}
	st, err := loadUpstreamState(statePath)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	entry := st["o/r#42"]
	if entry.LastIssueCommentID != 50 {
		t.Errorf("LastIssueCommentID regressed to %d, want the saved 50", entry.LastIssueCommentID)
	}
	if entry.LastReviewCommentID != 201 {
		t.Errorf("LastReviewCommentID = %d, want 201", entry.LastReviewCommentID)
	}
}

// TestSyncUpstreamPRsOwnerOnlyCursorsNeverGoBack: the same monotonicity on the
// empty-feedback path — filtered owner comments advance the review cursor
// without rolling back the saved issue cursor.
func TestSyncUpstreamPRsOwnerOnlyCursorsNeverGoBack(t *testing.T) {
	comments := map[string]string{
		"/repos/o/r/issues/71/comments": `[]`,
		"/repos/o/r/pulls/71/comments":  `[{"id": 201, "body": "owner remark", "user": {"login": "bot-owner"}}]`,
	}
	o, _, statePath := newSyncHarness(t, openPullList, comments, map[string]upstreamSyncState{
		"o/r#42": {AutoRounds: 1, LastIssueCommentID: 50},
	})
	o.syncUpstreamPRs(context.Background())

	if o.taskQueue.len() != 0 {
		t.Fatalf("owner-only comments must not queue a revision, queued = %d", o.taskQueue.len())
	}
	st, err := loadUpstreamState(statePath)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	entry := st["o/r#42"]
	if entry.LastIssueCommentID != 50 {
		t.Errorf("LastIssueCommentID regressed to %d, want the saved 50", entry.LastIssueCommentID)
	}
	if entry.LastReviewCommentID != 201 {
		t.Errorf("LastReviewCommentID = %d, want 201", entry.LastReviewCommentID)
	}
	if entry.AutoRounds != 1 {
		t.Errorf("autoRounds must not grow without feedback: %d, want 1", entry.AutoRounds)
	}
}

// TestSyncOneUpstreamPRSkipsEntryWithoutURL: an upstreams.json entry with an
// empty url resolves the pr mode but has no remote to query — the sync must
// not hit lookupUpstreamPR for it (consistent with prepareWorkspace and
// deliverUpstreamAndNotify).
func TestSyncOneUpstreamPRSkipsEntryWithoutURL(t *testing.T) {
	var mu sync.Mutex
	var upstreamPaths []string
	gitea := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/pulls":
			_, _ = w.Write([]byte(`[{"index": 5, "number": 5, "head": {"ref": "ai/issue-42"}}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/issues/42":
			_, _ = w.Write([]byte(`{"number": 42, "title": "feat: X", "body": "plain issue body",
				"labels": [{"id": 11, "name": "ai-upstream-pr"}], "state": "open"}`))
		default:
			t.Errorf("unexpected gitea request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(gitea.Close)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		upstreamPaths = append(upstreamPaths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`[]`))
	}))
	t.Cleanup(upstream.Close)

	// No url field: default_export pr still resolves the mode, delivers() is false.
	upstreams := writeUpstreamsFile(t, fmt.Sprintf(`{"o/r": {"provider": "github", "api_base": %q, "token_env": "SYNC_TEST_TOKEN", "default_export": "pr"}}`, upstream.URL))
	t.Setenv("SYNC_TEST_TOKEN", "tok")

	o := newTestOrchestratorWithGitea(t, gitea.URL)
	o.cfg.UpstreamsFile = upstreams
	o.cfg.UpstreamsStateFile = filepath.Join(t.TempDir(), "upstream-state.json")

	o.syncUpstreamPRs(context.Background())

	mu.Lock()
	paths := slices.Clone(upstreamPaths)
	mu.Unlock()
	for _, p := range paths {
		if strings.HasPrefix(p, "/repos/o/r/pulls") {
			t.Errorf("entry without url must not trigger lookupUpstreamPR, requests = %v", paths)
		}
	}
}

// TestDeliverToUpstreamSubjectOverride asserts a non-empty subject override from
// finalize replaces the default squash/PR title and gains the "(#<N>)" reference.
func TestDeliverToUpstreamSubjectOverride(t *testing.T) {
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
	if _, pushed, err := o.deliverToUpstream(context.Background(), export, "o", "r", 42, branch, "Title", "body", "fix: bug X"); err != nil {
		t.Fatalf("deliver: %v", err)
	} else if !pushed {
		t.Fatal("deliver: pushed = false, want true")
	}
	subject := strings.TrimSpace(runTestGitOut(t, filepath.Join(root, "upstream.git"), "log", "-1", "--format=%s", "refs/heads/main"))
	if subject != "fix: bug X (#42)" {
		t.Errorf("squash commit subject = %q, want %q", subject, "fix: bug X (#42)")
	}
}

// TestDeliverToUpstreamSubjectWithReferenceNotDuplicated asserts a subject that
// already carries the issue reference is not suffixed twice.
func TestDeliverToUpstreamSubjectWithReferenceNotDuplicated(t *testing.T) {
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
	if _, pushed, err := o.deliverToUpstream(context.Background(), export, "o", "r", 42, branch, "Title", "body", "fix: bug X (#42)"); err != nil {
		t.Fatalf("deliver: %v", err)
	} else if !pushed {
		t.Fatal("deliver: pushed = false, want true")
	}
	subject := strings.TrimSpace(runTestGitOut(t, filepath.Join(root, "upstream.git"), "log", "-1", "--format=%s", "refs/heads/main"))
	if subject != "fix: bug X (#42)" {
		t.Errorf("squash commit subject = %q, want %q (no duplicate reference)", subject, "fix: bug X (#42)")
	}
}

// TestBuildUpstreamPRBodyStripsDetailsTags asserts the collapsible <details>/
// <summary> wrapper tags around the agent report sections never survive into the
// clean upstream body.
func TestBuildUpstreamPRBodyStripsDetailsTags(t *testing.T) {
	issueBody := buildPRBody(7, "feat: X", "Implement feature X.", "plan text", "coder text", "review text") + "\nUpstream issue: #123\n"
	got := buildUpstreamPRBody("feat: X", issueBody)
	if !strings.HasPrefix(got, "Closes #123\n\n") {
		t.Errorf("body must start with Closes #123, got %q", got)
	}
	for _, banned := range []string{"plan text", "coder text", "review text", "<details", "<summary", "</details>", "</summary>"} {
		if strings.Contains(got, banned) {
			t.Errorf("clean body must not contain %q:\n%s", banned, got)
		}
	}
	if !strings.Contains(got, "Implement feature X.") {
		t.Errorf("clean body must keep the original issue text:\n%s", got)
	}
}

// ---- upstream issue import (issue #50) ----

// issuePollRecorder captures what the issue-import poller did against the fake
// upstream API and the fake Gitea.
type issuePollRecorder struct {
	mu       sync.Mutex
	created  []pollCreatedIssue
	upstream []string
	gitea    []string
}

type pollCreatedIssue struct {
	Title  string
	Body   string
	Labels []int64
	Index  int64
}

func (r *issuePollRecorder) addCreated(c pollCreatedIssue) {
	r.mu.Lock()
	r.created = append(r.created, c)
	r.mu.Unlock()
}
func (r *issuePollRecorder) addUpstreamReq(s string) {
	r.mu.Lock()
	r.upstream = append(r.upstream, s)
	r.mu.Unlock()
}
func (r *issuePollRecorder) addGiteaReq(s string) {
	r.mu.Lock()
	r.gitea = append(r.gitea, s)
	r.mu.Unlock()
}
func (r *issuePollRecorder) createdCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.created)
}
func (r *issuePollRecorder) createdList() []pollCreatedIssue {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.created)
}
func (r *issuePollRecorder) upstreamReqs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.upstream)
}
func (r *issuePollRecorder) giteaReqs() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.gitea)
}

// newIssuePollHarness wires an orchestrator to a fake Gitea (labels, issue
// list, issue create) and a fake upstream API (/user and the issues endpoint)
// for a single "o/r" entry. extra carries additional entry JSON fields (e.g.
// `, "import_assigned": true`); issuesJSON is what the upstream issues
// endpoint returns; localIssuesJSON is what the Gitea issue list returns (the
// dedup scan); seedState pre-populates upstream-state.json.
func newIssuePollHarness(t *testing.T, provider, extra, issuesJSON, localIssuesJSON string, seedState map[string]upstreamSyncState) (*orchestrator, *issuePollRecorder, string) {
	t.Helper()
	rec := &issuePollRecorder{}

	gitea := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
		rec.addGiteaReq(r.Method + " " + r.URL.Path)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/labels":
			_, _ = w.Write([]byte(`[{"id": 101, "name": "` + labelAIAuto + `"}, {"id": 102, "name": "` + labelAIUpstreamPR + `"}]`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/issues":
			_, _ = w.Write([]byte(localIssuesJSON))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/o/r/issues":
			var opt struct {
				Title  string  `json:"title"`
				Body   string  `json:"body"`
				Labels []int64 `json:"labels"`
			}
			_ = json.UnmarshalRead(r.Body, &opt)
			rec.addCreated(pollCreatedIssue{Title: opt.Title, Body: opt.Body, Labels: opt.Labels, Index: 7})
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id": 7, "index": 7, "number": 7}`))
		default:
			t.Errorf("unexpected gitea request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(gitea.Close)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec.addUpstreamReq(r.Method + " " + r.URL.Path + "?" + r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/user":
			_, _ = w.Write([]byte(`{"login": "bot-owner"}`))
		case strings.HasSuffix(r.URL.Path, "/issues"):
			_, _ = w.Write([]byte(issuesJSON))
		default:
			t.Errorf("unexpected upstream request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(upstream.Close)

	entry := fmt.Sprintf(`{"o/r": {"provider": %q, "url": "https://example.com/upstream.git", "api_base": %q, "token_env": "IMPORT_TEST_TOKEN"%s}}`,
		provider, upstream.URL, extra)
	upstreams := writeUpstreamsFile(t, entry)
	statePath := filepath.Join(t.TempDir(), "upstream-state.json")
	if len(seedState) > 0 {
		if err := saveUpstreamState(statePath, seedState); err != nil {
			t.Fatalf("seed sync state: %v", err)
		}
	}
	t.Setenv("IMPORT_TEST_TOKEN", "tok")

	o := newTestOrchestratorWithGitea(t, gitea.URL)
	o.cfg.UpstreamsFile = upstreams
	o.cfg.UpstreamsStateFile = statePath
	return o, rec, statePath
}

// TestImportUpstreamIssueListsOnlyIssues: the dedup scan must pass type=issues
// so local PRs (whose body copies the issue marker line) can never be recorded
// as the imported issue index.
func TestImportUpstreamIssueListsOnlyIssues(t *testing.T) {
	var listQuery url.Values
	gitea := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/issues":
			listQuery = r.URL.Query()
			_, _ = w.Write([]byte(`[]`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/o/r/labels":
			_, _ = w.Write([]byte(`[{"id": 101, "name": "` + labelAIAuto + `"}, {"id": 102, "name": "` + labelAIUpstreamPR + `"}]`))
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/repos/o/r/issues":
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write([]byte(`{"id": 7, "index": 7, "number": 7}`))
		default:
			t.Errorf("unexpected gitea request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(gitea.Close)
	o := newTestOrchestratorWithGitea(t, gitea.URL)
	o.cfg.UpstreamsStateFile = filepath.Join(t.TempDir(), "upstream-state.json")
	client, err := codegitea.NewClient(gitea.URL, codegitea.SetToken("tok"))
	if err != nil {
		t.Fatalf("gitea client: %v", err)
	}
	o.importUpstreamIssue(context.Background(), client, "o", "r", upstreamIssueRef{Number: 37, Title: "feat: X", Body: "ext body"})
	if got := listQuery.Get("type"); got != "issues" {
		t.Errorf("issue list type = %q, want %q", got, "issues")
	}
}

const oneExternalIssue = `[{"number": 37, "title": "feat: X", "body": "ext body", "html_url": "https://github.com/o/r/issues/37"}]`

// TestPollUpstreamIssuesDisabledByDefault: without "import_assigned": true the
// repo is skipped entirely — no upstream and no Gitea request at all.
func TestPollUpstreamIssuesDisabledByDefault(t *testing.T) {
	for _, extra := range []string{"", `, "import_assigned": false`} {
		o, rec, _ := newIssuePollHarness(t, "github", extra, oneExternalIssue, `[]`, nil)
		o.pollUpstreamIssues(context.Background())
		if n := rec.createdCount(); n != 0 {
			t.Errorf("%q: created issues = %d, want 0", extra, n)
		}
		if reqs := rec.upstreamReqs(); len(reqs) != 0 {
			t.Errorf("%q: upstream requests = %v, want none", extra, reqs)
		}
		if reqs := rec.giteaReqs(); len(reqs) != 0 {
			t.Errorf("%q: gitea requests = %v, want none", extra, reqs)
		}
	}
}

// TestPollUpstreamIssuesGitHub: the poller queries /user and the assigned
// issues endpoint with the token owner login, skips PR entries (pull_request
// non-null) and creates the Gitea issue with both labels and the marker body
// in one request, recording the import in the state file.
func TestPollUpstreamIssuesGitHub(t *testing.T) {
	issues := `[
		{"number": 37, "title": "feat: X", "body": "ext body", "html_url": "https://github.com/o/r/issues/37"},
		{"number": 38, "title": "feat: PR", "html_url": "https://github.com/o/r/pull/38", "pull_request": {"url": "https://api.github.com/repos/o/r/pulls/38"}}
	]`
	o, rec, statePath := newIssuePollHarness(t, "github", `, "import_assigned": true`, issues, `[]`, nil)
	o.pollUpstreamIssues(context.Background())

	reqs := rec.upstreamReqs()
	if len(reqs) == 0 || !strings.Contains(reqs[0], "/user") {
		t.Errorf("first upstream request must be /user, got %v", reqs)
	}
	var listReq string
	for _, rq := range reqs {
		if strings.Contains(rq, "/repos/o/r/issues") {
			listReq = rq
		}
	}
	if !strings.Contains(listReq, "state=open") || !strings.Contains(listReq, "assignee=bot-owner") ||
		!strings.Contains(listReq, "per_page=100") || !strings.Contains(listReq, "page=1") {
		t.Errorf("issues list request must carry state=open&assignee=bot-owner&per_page=100&page=1, got %q", listReq)
	}

	created := rec.createdList()
	if len(created) != 1 {
		t.Fatalf("created issues = %d, want exactly 1 (PR entry must be skipped): %v", len(created), created)
	}
	if created[0].Title != "feat: X" {
		t.Errorf("created title = %q, want %q", created[0].Title, "feat: X")
	}
	for _, want := range []string{"Upstream issue: #37", "https://github.com/o/r/issues/37", "ext body"} {
		if !strings.Contains(created[0].Body, want) {
			t.Errorf("created body must contain %q:\n%s", want, created[0].Body)
		}
	}
	if !slices.Equal(created[0].Labels, []int64{101, 102}) {
		t.Errorf("created labels = %v, want [101 102] (ai-auto + ai-upstream-pr in one request)", created[0].Labels)
	}

	st, err := loadUpstreamState(statePath)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if st["import:o/r#37"].ImportedGiteaIssue != 7 {
		t.Errorf("state import:o/r#37 = %+v, want ImportedGiteaIssue 7", st["import:o/r#37"])
	}
	if _, ok := st["import:o/r#38"]; ok {
		t.Error("PR entry must not be imported")
	}
}

// TestPollUpstreamIssuesDedup: a second tick, a fresh orchestrator sharing the
// state file, and a lost state file with the marker already present in Gitea
// must never create a duplicate; the marker scan restores the state entry.
func TestPollUpstreamIssuesDedup(t *testing.T) {
	// 1. Second tick on the same orchestrator: the state key short-circuits.
	o, rec, statePath := newIssuePollHarness(t, "github", `, "import_assigned": true`, oneExternalIssue, `[]`, nil)
	o.pollUpstreamIssues(context.Background())
	o.pollUpstreamIssues(context.Background())
	if n := rec.createdCount(); n != 1 {
		t.Errorf("second tick: created issues = %d, want 1", n)
	}

	// 2. Fresh orchestrator with the same state file: no duplicate.
	o2, rec2, _ := newIssuePollHarness(t, "github", `, "import_assigned": true`, oneExternalIssue, `[]`, nil)
	data, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("read state: %v", err)
	}
	o2.cfg.UpstreamsStateFile = filepath.Join(t.TempDir(), "state.json")
	if err := os.WriteFile(o2.cfg.UpstreamsStateFile, data, 0o644); err != nil {
		t.Fatalf("copy state: %v", err)
	}
	o2.pollUpstreamIssues(context.Background())
	if n := rec2.createdCount(); n != 0 {
		t.Errorf("restarted orchestrator: created issues = %d, want 0", n)
	}

	// 3. Empty state file but the local issue already carries the marker: no
	// duplicate, and the state entry is restored.
	o3, rec3, statePath3 := newIssuePollHarness(t, "github", `, "import_assigned": true`, oneExternalIssue,
		`[{"index": 9, "number": 9, "title": "feat: X", "body": "Upstream issue: #37\nhttps://github.com/o/r/issues/37\n\next body"}]`, nil)
	o3.pollUpstreamIssues(context.Background())
	if n := rec3.createdCount(); n != 0 {
		t.Errorf("marker present: created issues = %d, want 0", n)
	}
	st, err := loadUpstreamState(statePath3)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if st["import:o/r#37"].ImportedGiteaIssue != 9 {
		t.Errorf("marker scan must restore state, got %+v, want ImportedGiteaIssue 9", st["import:o/r#37"])
	}
}

// TestPollUpstreamIssuesForeignLinkDoesNotBlockImport: a local issue that merely
// links to another repository's issue (same number) is not an import of it — the
// dedup scan keys on the exact "Upstream issue: #<N>" line only.
func TestPollUpstreamIssuesForeignLinkDoesNotBlockImport(t *testing.T) {
	local := `[{"index": 5, "number": 5, "title": "unrelated", "body": "see https://github.com/other/repo/issues/37 for context"}]`
	o, rec, statePath := newIssuePollHarness(t, "github", `, "import_assigned": true`, oneExternalIssue, local, nil)
	o.pollUpstreamIssues(context.Background())

	created := rec.createdList()
	if len(created) != 1 {
		t.Fatalf("created issues = %d, want 1 (a foreign link must not block the import): %v", len(created), created)
	}
	if !strings.Contains(created[0].Body, "Upstream issue: #37") {
		t.Errorf("created body must carry the marker:\n%s", created[0].Body)
	}
	st, err := loadUpstreamState(statePath)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if st["import:o/r#37"].ImportedGiteaIssue != 7 {
		t.Errorf("state import:o/r#37 = %+v, want ImportedGiteaIssue 7", st["import:o/r#37"])
	}
}

// TestHasImportedUpstreamIssueMarker: only a whole-line marker counts; prose
// mentions, other numbers and an empty extNum never match.
func TestHasImportedUpstreamIssueMarker(t *testing.T) {
	for _, tc := range []struct {
		body, extNum string
		want         bool
	}{
		{"Upstream issue: #37\nbody", "37", true},
		{"  upstream issue : 37  \n", "37", true},
		{"UPSTREAM ISSUE: #37", "37", true},
		{"see https://github.com/other/repo/issues/37", "37", false},
		{"Upstream issue: #38", "37", false},
		{"text Upstream issue: #37 inline", "37", false},
		{"Upstream issue: #37", "", false},
	} {
		if got := hasImportedUpstreamIssueMarker(tc.body, tc.extNum); got != tc.want {
			t.Errorf("hasImportedUpstreamIssueMarker(%q, %q) = %v, want %v", tc.body, tc.extNum, got, tc.want)
		}
	}
}

// TestPollUpstreamIssuesGitLab: the GitLab branch queries the project issues
// endpoint with state=opened and assignee_username, and uses iid as the
// external number and web_url as the link.
func TestPollUpstreamIssuesGitLab(t *testing.T) {
	issues := `[{"iid": 55, "title": "feat: G", "description": "gl body", "web_url": "https://gitlab.com/o/r/-/issues/55"}]`
	o, rec, statePath := newIssuePollHarness(t, "gitlab", `, "import_assigned": true`, issues, `[]`, nil)
	o.pollUpstreamIssues(context.Background())

	var listReq string
	for _, rq := range rec.upstreamReqs() {
		if strings.HasSuffix(strings.Split(rq, "?")[0], "/issues") {
			listReq = rq
		}
	}
	if !strings.Contains(listReq, "/projects/") || !strings.Contains(listReq, "state=opened") ||
		!strings.Contains(listReq, "assignee_username=bot-owner") ||
		!strings.Contains(listReq, "per_page=100") || !strings.Contains(listReq, "page=1") {
		t.Errorf("gitlab issues request must carry state=opened&assignee_username=bot-owner&per_page=100&page=1 on /projects/<p>/issues, got %q", listReq)
	}

	created := rec.createdList()
	if len(created) != 1 {
		t.Fatalf("created issues = %d, want 1: %v", len(created), created)
	}
	for _, want := range []string{"Upstream issue: #55", "https://gitlab.com/o/r/-/issues/55", "gl body"} {
		if !strings.Contains(created[0].Body, want) {
			t.Errorf("created body must contain %q:\n%s", want, created[0].Body)
		}
	}
	st, err := loadUpstreamState(statePath)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if st["import:o/r#55"].ImportedGiteaIssue != 7 {
		t.Errorf("state import:o/r#55 = %+v, want ImportedGiteaIssue 7", st["import:o/r#55"])
	}
}

// TestPollUpstreamIssuesKeepsSyncStateEntries: writing import marks must leave
// pre-existing "owner/repo#N" sync entries untouched.
func TestPollUpstreamIssuesKeepsSyncStateEntries(t *testing.T) {
	seed := map[string]upstreamSyncState{
		"o/r#42": {AutoRounds: 2, LastIssueCommentID: 50, LastReviewCommentID: 11, LastReviewID: 3},
	}
	o, _, statePath := newIssuePollHarness(t, "github", `, "import_assigned": true`, oneExternalIssue, `[]`, seed)
	o.pollUpstreamIssues(context.Background())

	st, err := loadUpstreamState(statePath)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if got := st["o/r#42"]; got != seed["o/r#42"] {
		t.Errorf("sync entry o/r#42 = %+v, want %+v", got, seed["o/r#42"])
	}
	if st["import:o/r#37"].ImportedGiteaIssue != 7 {
		t.Errorf("import entry missing: %+v", st)
	}
}

// TestFetchAssignedUpstreamIssuesPagination: a full 100-item page continues to
// page=2 until a short page; GitHub PR entries are dropped.
func TestFetchAssignedUpstreamIssuesPagination(t *testing.T) {
	var page1 strings.Builder
	page1.WriteString("[")
	for i := 1; i <= 100; i++ {
		if i > 1 {
			page1.WriteString(",")
		}
		fmt.Fprintf(&page1, `{"number": %d, "title": "feat %d", "body": "b", "html_url": "https://github.com/o/r/issues/%d"`, i, i, i)
		if i == 50 {
			page1.WriteString(`, "pull_request": {"url": "https://api.github.com/repos/o/r/pulls/50"}`)
		}
		page1.WriteString("}")
	}
	page1.WriteString("]")

	var reqQueries []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		reqQueries = append(reqQueries, r.URL.Query().Get("page"))
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("page") == "1" {
			_, _ = w.Write([]byte(page1.String()))
			return
		}
		_, _ = w.Write([]byte(`[{"number": 101, "title": "feat 101", "body": "b", "html_url": "https://github.com/o/r/issues/101"}]`))
	}))
	t.Cleanup(srv.Close)

	s := upstreamRepoSettings{Provider: "github", URL: "https://example.com/upstream.git", APIBase: srv.URL}
	got, err := fetchAssignedUpstreamIssues(context.Background(), srv.Client(), s, "o", "r", "bot-owner")
	if err != nil {
		t.Fatalf("fetch: %v", err)
	}
	if len(got) != 100 {
		t.Errorf("fetched %d issues, want 100 (100 + 1 minus the PR)", len(got))
	}
	for _, it := range got {
		if it.Number == 50 {
			t.Error("PR entry (number 50) must be dropped")
		}
	}
	if len(reqQueries) != 2 || reqQueries[1] != "2" {
		t.Errorf("pagination must stop after the short page 2, got pages %v", reqQueries)
	}
}

// TestLoadConfigUpstreamIssuePollMinutes: UPSTREAM_ISSUE_POLL_MINUTES defaults
// to 5 and passes 0/negative values through (<= 0 disables the poller).
func TestLoadConfigUpstreamIssuePollMinutes(t *testing.T) {
	t.Run("default", func(t *testing.T) {
		t.Setenv("UPSTREAM_ISSUE_POLL_MINUTES", "")
		if got := loadConfig().UpstreamIssuePollMinutes; got != 5 {
			t.Errorf("default = %d, want 5", got)
		}
	})
	t.Run("explicit", func(t *testing.T) {
		t.Setenv("UPSTREAM_ISSUE_POLL_MINUTES", "12")
		if got := loadConfig().UpstreamIssuePollMinutes; got != 12 {
			t.Errorf("explicit = %d, want 12", got)
		}
	})
	t.Run("zero disables", func(t *testing.T) {
		t.Setenv("UPSTREAM_ISSUE_POLL_MINUTES", "0")
		if got := loadConfig().UpstreamIssuePollMinutes; got != 0 {
			t.Errorf("zero = %d, want 0", got)
		}
	})
	t.Run("negative disables", func(t *testing.T) {
		t.Setenv("UPSTREAM_ISSUE_POLL_MINUTES", "-3")
		if got := loadConfig().UpstreamIssuePollMinutes; got != -3 {
			t.Errorf("negative = %d, want -3", got)
		}
	})
}
