package main

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// TestSelectCoderAgent asserts the escalation ladder mapping: iteration 1 uses
// the base coder, 2 escalates to coder-mid and >=3 to coder-heavy.
func TestSelectCoderAgent(t *testing.T) {
	for _, tc := range []struct {
		iteration int
		want      string
	}{
		{0, defaultCoderAgent},
		{1, defaultCoderAgent},
		{2, coderAgentMid},
		{3, coderAgentHeavy},
		{7, coderAgentHeavy},
	} {
		if got := selectCoderAgent(tc.iteration); got != tc.want {
			t.Errorf("selectCoderAgent(%d) = %q, want %q", tc.iteration, got, tc.want)
		}
	}
}

// writeFastGateModule creates a temp workspace holding a single Go module and
// returns its path.
func writeFastGateModule(t *testing.T, goFile, content string) string {
	t.Helper()
	ws := t.TempDir()
	if err := os.WriteFile(filepath.Join(ws, "go.mod"), []byte("module example.com/fastgate\n\ngo 1.24\n"), 0o644); err != nil {
		t.Fatalf("write go.mod: %v", err)
	}
	if err := os.WriteFile(filepath.Join(ws, goFile), []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", goFile, err)
	}
	return ws
}

// TestRunFastGateNoModules asserts a workspace without any go.mod passes the
// gate trivially.
func TestRunFastGateNoModules(t *testing.T) {
	ws := t.TempDir()
	report, passed := runFastGate(context.Background(), ws)
	if !passed || report != "" {
		t.Errorf("no-module workspace: got (%q, %v), want (\"\", true)", report, passed)
	}
}

// TestRunFastGateCleanModule asserts a formatted, vet-clean module passes the
// gate and files on disk are left untouched.
func TestRunFastGateCleanModule(t *testing.T) {
	content := "package main\n\nfunc main() {\n\tprintln(\"ok\")\n}\n"
	ws := writeFastGateModule(t, "main.go", content)
	report, passed := runFastGate(context.Background(), ws)
	if !passed || report != "" {
		t.Errorf("clean module: got (%q, %v), want (\"\", true)", report, passed)
	}
	after, err := os.ReadFile(filepath.Join(ws, "main.go"))
	if err != nil {
		t.Fatalf("read main.go after gate: %v", err)
	}
	if string(after) != content {
		t.Error("gate modified a clean file on disk")
	}
}

// TestRunFastGateUnformattedModule asserts an unformatted module fails the
// gate, the report names the file and the gofmt -w hint, and the file on disk
// is not modified (the gate is strictly read-only).
func TestRunFastGateUnformattedModule(t *testing.T) {
	content := "package main\n\nfunc main() {\n    println(\"bad\")\n}\n" // spaces instead of tabs
	ws := writeFastGateModule(t, "main.go", content)
	report, passed := runFastGate(context.Background(), ws)
	if passed {
		t.Fatal("unformatted module: gate passed, want failure")
	}
	for _, want := range []string{"main.go", "gofmt -w"} {
		if !strings.Contains(report, want) {
			t.Errorf("report missing %q: %q", want, report)
		}
	}
	after, err := os.ReadFile(filepath.Join(ws, "main.go"))
	if err != nil {
		t.Fatalf("read main.go after gate: %v", err)
	}
	if string(after) != content {
		t.Error("gate modified an unformatted file on disk (must be read-only)")
	}
}

// TestRunFastGateVetFailure asserts formatted code that fails `go vet` is
// reported by the gate.
func TestRunFastGateVetFailure(t *testing.T) {
	content := "package main\n\nimport \"fmt\"\n\nfunc main() {\n\tfmt.Sprintf(\"%d\", \"not-an-int\")\n}\n"
	ws := writeFastGateModule(t, "main.go", content)
	report, passed := runFastGate(context.Background(), ws)
	if passed {
		t.Fatal("vet-failing module: gate passed, want failure")
	}
	if !strings.Contains(report, "go vet") {
		t.Errorf("report missing vet section: %q", report)
	}
}

// ---- dependency gate tests ----

// fakeGitea is a minimal in-memory Gitea API for dependency-gate tests. It
// serves the endpoints the orchestrator touches: label list/add/remove, issue
// comments, the dependencies endpoint and the open-issue list. Raw JSON strings
// keep the fixtures readable; recorded calls are asserted after the fact.
type fakeGitea struct {
	mu         sync.Mutex
	labelsJSON string            // GET /labels response
	issuesJSON string            // GET /issues (list) response
	depsJSON   map[int64]string  // issue number -> dependencies response
	added      map[int64][]int64 // issue -> label IDs added via POST
	removed    map[int64][]int64 // issue -> label IDs removed via DELETE
	comments   map[int64][]string
	listHits   int // GET /issues list call count
}

func newFakeGitea() *fakeGitea {
	return &fakeGitea{
		depsJSON: map[int64]string{},
		added:    map[int64][]int64{},
		removed:  map[int64][]int64{},
		comments: map[int64][]string{},
	}
}

func (fg *fakeGitea) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// The SDK probes the server version on NewClient; satisfy it so client
		// creation succeeds against the fake.
		if r.URL.Path == "/api/v1/version" {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"version":"1.22.0"}`)
			return
		}
		parts := strings.Split(strings.Trim(strings.TrimPrefix(r.URL.Path, "/api/v1/repos/f/r"), "/"), "/")
		fg.mu.Lock()
		defer fg.mu.Unlock()
		switch {
		case len(parts) == 1 && parts[0] == "labels" && r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, fg.labelsJSON)
		case len(parts) == 1 && parts[0] == "issues" && r.Method == http.MethodGet:
			fg.listHits++
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, fg.issuesJSON)
		case len(parts) == 3 && parts[0] == "issues" && parts[2] == "dependencies" && r.Method == http.MethodGet:
			n, _ := strconv.ParseInt(parts[1], 10, 64)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, fg.depsJSON[n])
		case len(parts) == 3 && parts[0] == "issues" && parts[2] == "labels" && r.Method == http.MethodPost:
			n, _ := strconv.ParseInt(parts[1], 10, 64)
			var opt struct {
				Labels []int64 `json:"labels"`
			}
			if err := json.UnmarshalRead(r.Body, &opt); err != nil {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			fg.added[n] = append(fg.added[n], opt.Labels...)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, "[]")
		case len(parts) == 4 && parts[0] == "issues" && parts[2] == "labels" && r.Method == http.MethodDelete:
			n, _ := strconv.ParseInt(parts[1], 10, 64)
			id, _ := strconv.ParseInt(parts[3], 10, 64)
			fg.removed[n] = append(fg.removed[n], id)
			w.WriteHeader(http.StatusNoContent)
		case len(parts) == 3 && parts[0] == "issues" && parts[2] == "comments" && r.Method == http.MethodPost:
			n, _ := strconv.ParseInt(parts[1], 10, 64)
			var c struct {
				Body string `json:"body"`
			}
			if err := json.UnmarshalRead(r.Body, &c); err != nil {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			fg.comments[n] = append(fg.comments[n], c.Body)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":1}`)
		default:
			http.NotFound(w, r)
		}
	})
}

// allLabelsJSON lists every orchestrator label with stable IDs so ensureLabel
// never has to create one.
const allLabelsJSON = `[
	{"id":1,"name":"ai-ready","color":"#0e8a16"},
	{"id":2,"name":"ai-in-progress","color":"#fbca04"},
	{"id":3,"name":"ready-for-human","color":"#0052cc"},
	{"id":4,"name":"ai-failed","color":"#d73a4a"},
	{"id":5,"name":"ai-simple","color":"#bfd4f2"},
	{"id":6,"name":"ai-no-changes","color":"#c5def5"},
	{"id":7,"name":"ai-paused","color":"#d4c5f9"},
	{"id":8,"name":"ai-blocked","color":"#e99695"}
]`

// newDepTestOrchestrator builds an orchestrator pointed at a fake Gitea, with
// the same seams as newTestOrchestrator plus a live reindexCtx for background
// work spawned by webhooks.
func newDepTestOrchestrator(t *testing.T, giteaURL string) *orchestrator {
	t.Helper()
	o := &orchestrator{cfg: config{
		GiteaWebhookSecret: testWebhookSecret,
		GiteaURL:           giteaURL,
		GiteaToken:         "dummy-token",
		WorkspacesDir:      t.TempDir(),
	}}
	o.taskQueue = make(chan task, taskQueueBuffer)
	o.processTask = o.runTask
	o.reindexFn = func(context.Context, string, string) {}
	o.reindexCtx, o.reindexCancel = context.WithCancel(context.Background())
	t.Cleanup(o.reindexCancel)
	return o
}

// TestGetOpenDependencies asserts only open blockers are returned, sorted by
// number, and that a non-200 response is an error (callers then continue).
func TestGetOpenDependencies(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/f/r/issues/7/dependencies" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `[{"number":15,"state":"open"},{"number":12,"state":"closed"},{"number":11,"state":"open"}]`)
	}))
	defer srv.Close()

	got, err := getOpenDependencies(context.Background(), config{GiteaURL: srv.URL, GiteaToken: "dummy-token"}, "f", "r", 7)
	if err != nil {
		t.Fatalf("getOpenDependencies: %v", err)
	}
	if !slices.Equal(got, []int64{11, 15}) {
		t.Errorf("open deps = %v, want [11 15]", got)
	}

	bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer bad.Close()
	if _, err := getOpenDependencies(context.Background(), config{GiteaURL: bad.URL, GiteaToken: "dummy-token"}, "f", "r", 7); err == nil {
		t.Error("500 response: want error, got nil")
	}
}

// TestListBlockedIssues asserts client-side filtering by the ai-blocked label
// name over the open-issue list.
func TestListBlockedIssues(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/f/r/issues" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `[{"number":20,"labels":[{"id":8,"name":"ai-blocked"}]},{"number":30,"labels":[{"id":1,"name":"ai-ready"}]}]`)
	}))
	defer srv.Close()

	got, err := listBlockedIssues(context.Background(), config{GiteaURL: srv.URL, GiteaToken: "dummy-token"}, "f", "r")
	if err != nil {
		t.Fatalf("listBlockedIssues: %v", err)
	}
	if !slices.Equal(got, []int64{20}) {
		t.Errorf("blocked issues = %v, want [20]", got)
	}
}

// TestFormatIssueRefs renders issue numbers as "#12, #15" for comments.
func TestFormatIssueRefs(t *testing.T) {
	if got := formatIssueRefs([]int64{12, 15}); got != "#12, #15" {
		t.Errorf("formatIssueRefs([12 15]) = %q, want %q", got, "#12, #15")
	}
	if got := formatIssueRefs(nil); got != "" {
		t.Errorf("formatIssueRefs(nil) = %q, want empty", got)
	}
}

// TestProcessIssueDependencyGate asserts an issue with an open blocker is marked
// ai-blocked, commented and NOT worked on: no start comment, no workspace.
func TestProcessIssueDependencyGate(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	fg.depsJSON[7] = `[{"number":12,"state":"open"}]`
	srv := httptest.NewServer(fg.handler())
	defer srv.Close()

	o := newDepTestOrchestrator(t, srv.URL)
	if err := o.processIssue(context.Background(), "f", "r", 7, "title", "body", false); err != nil {
		t.Fatalf("processIssue: %v", err)
	}

	fg.mu.Lock()
	defer fg.mu.Unlock()
	if !slices.Contains(fg.added[7], 8) {
		t.Errorf("ai-blocked (id 8) not added to issue 7; added = %v", fg.added[7])
	}
	if len(fg.comments[7]) != 1 || !strings.Contains(fg.comments[7][0], "Задача заблокирована") || !strings.Contains(fg.comments[7][0], "#12") {
		t.Errorf("block comment missing/wrong: %v", fg.comments[7])
	}
	for _, c := range fg.comments[7] {
		if strings.Contains(c, "начал работу") {
			t.Error("pipeline start comment posted despite open dependency")
		}
	}
	entries, err := os.ReadDir(o.cfg.WorkspacesDir)
	if err != nil {
		t.Fatalf("read workspaces dir: %v", err)
	}
	if len(entries) != 0 {
		t.Errorf("workspace created despite block: %d entries", len(entries))
	}
}

// TestUnblockDependents asserts only issues whose blockers are all closed get
// re-queued (ai-blocked off, ai-ready on, comment); still-blocked issues are
// left untouched.
func TestUnblockDependents(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	fg.issuesJSON = `[{"number":20,"labels":[{"id":8,"name":"ai-blocked"}]},{"number":21,"labels":[{"id":8,"name":"ai-blocked"}]}]`
	fg.depsJSON[20] = `[{"number":12,"state":"open"}]` // still blocked
	fg.depsJSON[21] = `[]`                             // unblocked
	srv := httptest.NewServer(fg.handler())
	defer srv.Close()

	o := newDepTestOrchestrator(t, srv.URL)
	o.unblockDependents(context.Background(), "f", "r")

	fg.mu.Lock()
	defer fg.mu.Unlock()
	if !slices.Contains(fg.removed[21], 8) {
		t.Errorf("ai-blocked not removed from issue 21; removed = %v", fg.removed[21])
	}
	if !slices.Contains(fg.added[21], 1) {
		t.Errorf("ai-ready not added to issue 21; added = %v", fg.added[21])
	}
	if len(fg.comments[21]) != 1 || !strings.Contains(fg.comments[21][0], "Все блокирующие задачи закрыты") {
		t.Errorf("unblock comment missing/wrong for issue 21: %v", fg.comments[21])
	}
	if len(fg.removed[20]) != 0 || len(fg.added[20]) != 0 || len(fg.comments[20]) != 0 {
		t.Errorf("still-blocked issue 20 touched: removed=%v added=%v comments=%v", fg.removed[20], fg.added[20], fg.comments[20])
	}
}

// TestClosedWebhookTriggersUnblock asserts the issues "closed" webhook is acked
// with 202 and drives unblockDependents in the background (list-issues call
// observed against the fake Gitea).
func TestClosedWebhookTriggersUnblock(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	fg.issuesJSON = `[]`
	srv := httptest.NewServer(fg.handler())
	defer srv.Close()

	o := newDepTestOrchestrator(t, srv.URL)
	body := `{"action":"closed","issue":{"number":12,"title":"t","body":""},"repository":{"name":"r","owner":{"username":"f"}}}`
	rec := postWebhook(o, "issues", signPayload([]byte(body)), body)
	if rec.Code != http.StatusAccepted {
		t.Fatalf("closed webhook: got %d, want 202 (body %q)", rec.Code, rec.Body.String())
	}

	deadline := time.Now().Add(5 * time.Second)
	for {
		fg.mu.Lock()
		hits := fg.listHits
		fg.mu.Unlock()
		if hits > 0 {
			return // background unblockDependents ran
		}
		if time.Now().After(deadline) {
			t.Fatal("closed webhook did not trigger unblockDependents within 5s")
		}
		time.Sleep(10 * time.Millisecond)
	}
}
