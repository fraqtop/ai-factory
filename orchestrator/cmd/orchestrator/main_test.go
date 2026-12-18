package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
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
// name over the open-issue list, and that surviving trigger labels are reported.
func TestListBlockedIssues(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/f/r/issues" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `[
			{"number":20,"labels":[{"id":8,"name":"ai-blocked"},{"id":5,"name":"ai-simple"}]},
			{"number":21,"labels":[{"id":8,"name":"ai-blocked"}]},
			{"number":30,"labels":[{"id":1,"name":"ai-ready"}]}
		]`)
	}))
	defer srv.Close()

	got, err := listBlockedIssues(context.Background(), config{GiteaURL: srv.URL, GiteaToken: "dummy-token"}, "f", "r")
	if err != nil {
		t.Fatalf("listBlockedIssues: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("blocked issues = %v, want 2 entries (20, 21)", got)
	}
	if got[0].number != 20 || !got[0].hasSimple || got[0].hasReady {
		t.Errorf("issue 20 = %+v, want number=20 hasSimple=true hasReady=false", got[0])
	}
	if got[1].number != 21 || got[1].hasSimple || got[1].hasReady {
		t.Errorf("issue 21 = %+v, want number=21 hasSimple=false hasReady=false", got[1])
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
	if !slices.Contains(fg.added[7], 1) {
		t.Errorf("ai-ready (id 1) not re-added to issue 7; added = %v", fg.added[7])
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

// TestProcessIssueDependencyGatePreservesSimple asserts the gate re-adds
// ai-simple (not ai-ready) when the task was queued with skipArchitect=true,
// so the issue keeps its coder-only routing through the block/unblock cycle.
func TestProcessIssueDependencyGatePreservesSimple(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	fg.depsJSON[7] = `[{"number":12,"state":"open"}]`
	srv := httptest.NewServer(fg.handler())
	defer srv.Close()

	o := newDepTestOrchestrator(t, srv.URL)
	if err := o.processIssue(context.Background(), "f", "r", 7, "title", "body", true); err != nil {
		t.Fatalf("processIssue: %v", err)
	}

	fg.mu.Lock()
	defer fg.mu.Unlock()
	if !slices.Contains(fg.added[7], 8) {
		t.Errorf("ai-blocked (id 8) not added to issue 7; added = %v", fg.added[7])
	}
	if !slices.Contains(fg.added[7], 5) {
		t.Errorf("ai-simple (id 5) not re-added to issue 7; added = %v", fg.added[7])
	}
	if slices.Contains(fg.added[7], 1) {
		t.Errorf("ai-ready (id 1) re-added despite skipArchitect; added = %v", fg.added[7])
	}
}

// TestUnblockDependents asserts only issues whose blockers are all closed get
// re-queued (ai-blocked off, comment); a legacy blocked issue without a
// surviving trigger label also gets ai-ready, while an issue whose trigger
// label was preserved by the gate keeps it and gets no ai-ready. Still-blocked
// issues are left untouched.
func TestUnblockDependents(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	fg.issuesJSON = `[
		{"number":20,"labels":[{"id":8,"name":"ai-blocked"}]},
		{"number":21,"labels":[{"id":8,"name":"ai-blocked"}]},
		{"number":22,"labels":[{"id":8,"name":"ai-blocked"},{"id":5,"name":"ai-simple"}]}
	]`
	fg.depsJSON[20] = `[{"number":12,"state":"open"}]` // still blocked
	fg.depsJSON[21] = `[]`                             // unblocked, legacy (no trigger label)
	fg.depsJSON[22] = `[]`                             // unblocked, trigger preserved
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
		t.Errorf("ai-ready not added to legacy issue 21; added = %v", fg.added[21])
	}
	if len(fg.comments[21]) != 1 || !strings.Contains(fg.comments[21][0], "Все блокирующие задачи закрыты") {
		t.Errorf("unblock comment missing/wrong for issue 21: %v", fg.comments[21])
	}
	if !slices.Contains(fg.removed[22], 8) {
		t.Errorf("ai-blocked not removed from issue 22; removed = %v", fg.removed[22])
	}
	if slices.Contains(fg.added[22], 1) {
		t.Errorf("ai-ready added to issue 22 despite preserved ai-simple; added = %v", fg.added[22])
	}
	if len(fg.comments[22]) != 1 || !strings.Contains(fg.comments[22][0], "Все блокирующие задачи закрыты") {
		t.Errorf("unblock comment missing/wrong for issue 22: %v", fg.comments[22])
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

// TestBuildPRBodyClosesIssue asserts the PR body leads with "Closes #N" so a
// merge closes the linked issue and fires the issues "closed" webhook.
func TestBuildPRBodyClosesIssue(t *testing.T) {
	got := buildPRBody(42, "title", "body", "plan", "report", "review")
	if !strings.HasPrefix(got, "Closes #42\n") {
		t.Errorf("buildPRBody must start with %q, got prefix %q", "Closes #42\n", got[:min(len(got), 30)])
	}
	if !strings.Contains(got, "title") || !strings.Contains(got, "body") {
		t.Errorf("buildPRBody must include title and body, got %q", got)
	}
}

// errWriter always fails; used to assert destination errors never surface from
// linePrefixWriter.Write.
type errWriter struct{}

func (errWriter) Write([]byte) (int, error) { return 0, errors.New("boom") }

// syncBuilder is a mutex-guarded strings.Builder so concurrent Write calls in
// TestLinePrefixWriterConcurrent do not race on the collector itself.
type syncBuilder struct {
	mu sync.Mutex
	sb strings.Builder
}

func (b *syncBuilder) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sb.Write(p)
}

func (b *syncBuilder) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.sb.String()
}

// TestLinePrefixWriterLines asserts complete lines are emitted to dst with the
// prefix, one per line.
func TestLinePrefixWriterLines(t *testing.T) {
	var dst strings.Builder
	w := newLinePrefixWriter(&dst, "[a] ", 0)
	n, err := w.Write([]byte("one\ntwo\n"))
	if n != 8 || err != nil {
		t.Fatalf("Write = (%d, %v), want (8, nil)", n, err)
	}
	if got, want := dst.String(), "[a] one\n[a] two\n"; got != want {
		t.Errorf("dst = %q, want %q", got, want)
	}
}

// TestLinePrefixWriterPartialLine asserts an incomplete line stays buffered
// until its newline arrives, then is emitted as one prefixed line.
func TestLinePrefixWriterPartialLine(t *testing.T) {
	var dst strings.Builder
	w := newLinePrefixWriter(&dst, "[a] ", 0)
	if _, err := w.Write([]byte("hel")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if dst.String() != "" {
		t.Errorf("partial line emitted early: %q", dst.String())
	}
	if _, err := w.Write([]byte("lo\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got, want := dst.String(), "[a] hello\n"; got != want {
		t.Errorf("dst = %q, want %q", got, want)
	}
}

// TestLinePrefixWriterFlush asserts Flush emits a trailing partial line with
// the prefix and an appended newline, and is a no-op when nothing is buffered.
func TestLinePrefixWriterFlush(t *testing.T) {
	var dst strings.Builder
	w := newLinePrefixWriter(&dst, "[a] ", 0)
	if _, err := w.Write([]byte("tail")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	if got, want := dst.String(), "[a] tail\n"; got != want {
		t.Errorf("dst = %q, want %q", got, want)
	}
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush after empty buffer: %v", err)
	}
	if got, want := dst.String(), "[a] tail\n"; got != want {
		t.Errorf("dst after empty Flush = %q, want %q", got, want)
	}
}

// TestLinePrefixWriterDstError asserts destination write errors are swallowed:
// Write still reports len(p), nil so io.MultiWriter never aborts the child's
// output stream and the sibling buffer keeps its data. Flush propagates the
// error only when it actually has to write the buffered remainder.
func TestLinePrefixWriterDstError(t *testing.T) {
	w := newLinePrefixWriter(errWriter{}, "[a] ", 0)
	n, err := w.Write([]byte("line\n"))
	if n != 5 || err != nil {
		t.Errorf("Write = (%d, %v), want (5, nil)", n, err)
	}
	if _, err := w.Write([]byte("tail")); err != nil {
		t.Errorf("Write partial = %v, want nil", err)
	}
	if err := w.Flush(); err == nil {
		t.Error("Flush should report the destination error")
	}
}

// TestLinePrefixWriterConcurrent asserts concurrent writers do not race and no
// line is lost or interleaved.
func TestLinePrefixWriterConcurrent(t *testing.T) {
	var dst syncBuilder
	w := newLinePrefixWriter(&dst, "[a] ", 0)
	const goroutines, lines = 8, 50
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < lines; j++ {
				if _, err := w.Write([]byte("x\n")); err != nil {
					t.Errorf("Write: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	if err := w.Flush(); err != nil {
		t.Fatalf("Flush: %v", err)
	}
	got := dst.String()
	if n := strings.Count(got, "\n"); n != goroutines*lines {
		t.Errorf("emitted %d lines, want %d", n, goroutines*lines)
	}
	for _, line := range strings.Split(strings.TrimSuffix(got, "\n"), "\n") {
		if line != "[a] x" {
			t.Fatalf("interleaved or corrupted line: %q", line)
		}
	}
}

// TestLinePrefixWriterColor asserts each emitted line is wrapped in the ANSI
// SGR color with a trailing reset; color 0 leaves lines plain.
func TestLinePrefixWriterColor(t *testing.T) {
	var dst strings.Builder
	w := newLinePrefixWriter(&dst, "[a] ", 92)
	if _, err := w.Write([]byte("x\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got, want := dst.String(), "\x1b[92m[a] x\n\x1b[0m"; got != want {
		t.Errorf("dst = %q, want %q", got, want)
	}
	var plain strings.Builder
	p := newLinePrefixWriter(&plain, "[a] ", 0)
	if _, err := p.Write([]byte("x\n")); err != nil {
		t.Fatalf("Write: %v", err)
	}
	if got, want := plain.String(), "[a] x\n"; got != want {
		t.Errorf("plain dst = %q, want %q", got, want)
	}
}

// TestAgentANSIColor asserts the role→color mapping and the white fallback for
// unknown roles.
func TestAgentANSIColor(t *testing.T) {
	for _, tc := range []struct {
		role string
		want int
	}{
		{defaultScoutAgent, 96},
		{defaultArchitectAgent, 93},
		{defaultCoderAgent, 92},
		{coderAgentMid, 92},
		{coderAgentHeavy, 92},
		{defaultReviewerAgent, 95},
		{defaultFallbackAgent, 94},
		{"weird-role", 37},
	} {
		if got := agentANSIColor(tc.role); got != tc.want {
			t.Errorf("agentANSIColor(%q) = %d, want %d", tc.role, got, tc.want)
		}
	}
}

// runTestGit runs a git command in dir with an isolated author identity and
// fails the test on error.
func runTestGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	full := append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
}

// TestCollectReviewDiff asserts the diff collection: origin/main when present,
// fallback to main...HEAD in isolated workspaces, and "" outside a repo.
func TestCollectReviewDiff(t *testing.T) {
	ws := t.TempDir()
	runTestGit(t, ws, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("line1\n"), 0o644); err != nil {
		t.Fatalf("write base file: %v", err)
	}
	runTestGit(t, ws, "add", ".")
	runTestGit(t, ws, "commit", "-m", "base")
	runTestGit(t, ws, "checkout", "-b", "feature")

	// No origin/main configured: the fallback to main...HEAD must kick in.
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("line1\nline2\n"), 0o644); err != nil {
		t.Fatalf("write change: %v", err)
	}
	runTestGit(t, ws, "commit", "-am", "change")

	got := collectReviewDiff(t.Context(), "", ws)
	for _, want := range []string{"Diff stat:", "Full diff:", "+line2"} {
		if !strings.Contains(got, want) {
			t.Errorf("fallback diff must contain %q, got: %q", want, got)
		}
	}

	// With origin/main pointing at the base commit, the diff is taken against it.
	runTestGit(t, ws, "update-ref", "refs/remotes/origin/main", "HEAD~1")
	got = collectReviewDiff(t.Context(), "", ws)
	if !strings.Contains(got, "+line2") {
		t.Errorf("origin/main diff must contain the change, got: %q", got)
	}

	// Outside a git repository both refs fail: empty string, no panic.
	if got := collectReviewDiff(t.Context(), "", t.TempDir()); got != "" {
		t.Errorf("non-repo dir must yield an empty diff, got: %q", got)
	}
}

// TestCollectReviewDiffTruncation asserts the 12000-rune cap and the
// truncation note appended to oversized diffs.
func TestCollectReviewDiffTruncation(t *testing.T) {
	ws := t.TempDir()
	runTestGit(t, ws, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(ws, "base.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatalf("write base file: %v", err)
	}
	runTestGit(t, ws, "add", ".")
	runTestGit(t, ws, "commit", "-m", "base")
	runTestGit(t, ws, "checkout", "-b", "feature")

	var sb strings.Builder
	for i := range 20000 {
		fmt.Fprintf(&sb, "line %d\n", i)
	}
	if err := os.WriteFile(filepath.Join(ws, "big.txt"), []byte(sb.String()), 0o644); err != nil {
		t.Fatalf("write big file: %v", err)
	}
	runTestGit(t, ws, "add", ".")
	runTestGit(t, ws, "commit", "-m", "big")

	got := collectReviewDiff(t.Context(), "", ws)
	const note = "\n... (diff truncated; use read/git show for remaining files)"
	if !strings.HasSuffix(got, note) {
		t.Error("oversized diff must end with the truncation note")
	}
	if n := len([]rune(strings.TrimSuffix(got, note))); n != 12000 {
		t.Errorf("truncated diff has %d runes before the note, want 12000", n)
	}
}

// TestBuildReviewerBriefChecklist asserts the brief embeds the issue context,
// the pre-collected diff and the full bugs + cleanliness/architecture checklist.
func TestBuildReviewerBriefChecklist(t *testing.T) {
	brief := buildReviewerBrief(7, "Add export", "Export CSV bodies.", "Diff stat:\n csv.go | 3 +++\n", 1)
	for _, want := range []string{
		"Issue #7: Add export",
		"Export CSV bodies.",
		"Changes to review (git diff):",
		"csv.go | 3 +++",
		"Bugs & correctness",
		"Code cleanliness & architecture",
		"SRP",
		"DRY",
		"layered architecture",
		"file:line",
		"300-500 words",
	} {
		if !strings.Contains(brief, want) {
			t.Errorf("reviewer brief must mention %q", want)
		}
	}
}

// TestBuildReviewerBriefIterationFocus asserts that iteration > 1 adds the
// re-review focus (verify fixes, no new bugs/workarounds, no endless nits).
func TestBuildReviewerBriefIterationFocus(t *testing.T) {
	first := buildReviewerBrief(1, "T", "B", "diff", 1)
	if strings.Contains(first, "previous iteration") {
		t.Error("iteration 1 must not mention the previous iteration")
	}
	second := buildReviewerBrief(2, "T", "B", "diff", 2)
	for _, want := range []string{"Iteration 2", "previous iteration's findings", "nits"} {
		if !strings.Contains(second, want) {
			t.Errorf("iteration > 1 brief must mention %q", want)
		}
	}
}

// TestBuildReviewerBriefEmptyDiff asserts the fallback note when no diff could
// be collected (e.g. git refs unavailable).
func TestBuildReviewerBriefEmptyDiff(t *testing.T) {
	brief := buildReviewerBrief(3, "T", "B", "   ", 1)
	if !strings.Contains(brief, "No pre-collected diff is available") {
		t.Error("empty diffContext must produce the fallback note")
	}
}
