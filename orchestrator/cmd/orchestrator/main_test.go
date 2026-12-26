package main

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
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

// TestSelectCoderAgent asserts the escalation ladder mapping: iterations 1-2
// use the base coder (the second is an extra chance after the first review),
// 3 escalates to coder-mid and >=4 to coder-heavy.
func TestSelectCoderAgent(t *testing.T) {
	for _, tc := range []struct {
		iteration int
		want      string
	}{
		{0, defaultCoderAgent},
		{1, defaultCoderAgent},
		{2, defaultCoderAgent},
		{3, coderAgentMid},
		{4, coderAgentHeavy},
		{7, coderAgentHeavy},
	} {
		if got := selectCoderAgent(tc.iteration); got != tc.want {
			t.Errorf("selectCoderAgent(%d) = %q, want %q", tc.iteration, got, tc.want)
		}
	}
}

// TestSelectCoderAgentFrom asserts the starting-level ladders: base keeps the
// existing ladder, mid stays on coder-mid for the first two attempts then
// escalates to heavy, heavy never steps up, and an unrecognized level falls
// back to the base ladder. Covers the 2→3 boundary, negative iterations and
// large ones.
func TestSelectCoderAgentFrom(t *testing.T) {
	for _, tc := range []struct {
		startLevel string
		iteration  int
		want       string
	}{
		// base ladder (unchanged from selectCoderAgent).
		{coderStartBase, 0, defaultCoderAgent},
		{coderStartBase, 1, defaultCoderAgent},
		{coderStartBase, 2, defaultCoderAgent},
		{coderStartBase, 3, coderAgentMid},
		{coderStartBase, 4, coderAgentHeavy},
		{coderStartBase, 7, coderAgentHeavy},
		// mid ladder: two attempts on mid, then heavy forever.
		{coderStartMid, 0, coderAgentMid},
		{coderStartMid, 1, coderAgentMid},
		{coderStartMid, 2, coderAgentMid},
		{coderStartMid, 3, coderAgentHeavy},
		{coderStartMid, 4, coderAgentHeavy},
		{coderStartMid, 7, coderAgentHeavy},
		// heavy ladder: always heavy.
		{coderStartHeavy, 0, coderAgentHeavy},
		{coderStartHeavy, 1, coderAgentHeavy},
		{coderStartHeavy, 2, coderAgentHeavy},
		{coderStartHeavy, 3, coderAgentHeavy},
		{coderStartHeavy, 4, coderAgentHeavy},
		{coderStartHeavy, 7, coderAgentHeavy},
		// boundaries and unrecognized input.
		{coderStartBase, -1, defaultCoderAgent},
		{coderStartBase, 100, coderAgentHeavy},
		{coderStartMid, 100, coderAgentHeavy},
		{"ultra", 1, defaultCoderAgent},
		{"ultra", 3, coderAgentMid},
		{"", 3, coderAgentMid},
	} {
		if got := selectCoderAgentFrom(tc.iteration, tc.startLevel); got != tc.want {
			t.Errorf("selectCoderAgentFrom(%d, %q) = %q, want %q", tc.iteration, tc.startLevel, got, tc.want)
		}
	}
}

// TestCoderStartFromLabels asserts heavy wins when both labels are present
// regardless of order (the caller collects booleans, not payload order) and
// that no labels yield base.
func TestCoderStartFromLabels(t *testing.T) {
	for _, tc := range []struct {
		name  string
		mid   bool
		heavy bool
		want  string
	}{
		{"no labels", false, false, coderStartBase},
		{"mid only", true, false, coderStartMid},
		{"heavy only", false, true, coderStartHeavy},
		{"both — heavy wins", true, true, coderStartHeavy},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := coderStartFromLabels(tc.mid, tc.heavy); got != tc.want {
				t.Errorf("coderStartFromLabels(%v, %v) = %q, want %q", tc.mid, tc.heavy, got, tc.want)
			}
		})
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

// TestRunFastGateMissingTools asserts a module whose gate toolchain is not on
// PATH passes the gate instead of failing it: a missing gofmt/go is an
// environment problem the coder cannot fix, and reporting it as feedback made
// the pipeline burn review-loop iterations and fail the task as ai-failed
// before reaching the coder-mid/coder-heavy escalation ladder.
func TestRunFastGateMissingTools(t *testing.T) {
	// Unformatted on purpose: if the gate ran gofmt it would have to report a
	// formatting failure, so a pass proves the missing tool was skipped.
	ws := writeFastGateModule(t, "main.go", "package main\n\nfunc main() {\n    println(\"bad\")\n}\n")
	t.Setenv("PATH", t.TempDir())
	report, passed := runFastGate(context.Background(), ws)
	if !passed || report != "" {
		t.Errorf("missing toolchain: got (%q, %v), want (\"\", true)", report, passed)
	}
}

// ---- dependency gate tests ----

// mergeCall records one POST /pulls/{index}/merge invocation as the SDK sends
// it, so finalize tests can assert style, message and branch deletion.
type mergeCall struct {
	style        string
	title        string
	message      string
	deleteBranch bool
}

// fakeGitea is a minimal in-memory Gitea API for dependency-gate tests. It
// serves the endpoints the orchestrator touches: label list/add/remove, issue
// comments, the dependencies endpoint, the open-issue list and (for finalize
// tests) PR creation, merge and review requests. Raw JSON strings keep the
// fixtures readable; recorded calls are asserted after the fact.
type fakeGitea struct {
	mu         sync.Mutex
	labelsJSON string            // GET /labels response
	issuesJSON string            // GET /issues (list) response
	depsJSON   map[int64]string  // issue number -> dependencies response
	added      map[int64][]int64 // issue -> label IDs added via POST
	removed    map[int64][]int64 // issue -> label IDs removed via DELETE
	comments   map[int64][]string
	listHits   int // GET /issues list call count

	failMerge       bool                  // merge endpoint answers 409 instead of merging
	prsCreated      int                   // POST /pulls call count
	createdPRTitles []string              // POST /pulls titles, in creation order
	createdPRBodies []string              // POST /pulls bodies, in creation order
	merges          map[int64][]mergeCall // PR index -> recorded merge calls
	reviewRequests  map[int64][]string    // PR index -> requested reviewers

	pullsJSON          string                     // GET /pulls (list) response
	edits              map[int64]string           // PR index -> body sent via PATCH
	issueJSON          map[int64]string           // issue number -> GET /issues/{n} response
	issueCommentsJSON  map[int64]string           // issue/PR number -> GET comments response
	reviewsJSON        map[int64]string           // PR index -> GET reviews response
	reviewCommentsJSON map[int64]map[int64]string // PR index -> review ID -> inline comments

	createdIssues []fakeIssue   // POST /issues calls, in creation order
	depsAdded     []fakeDepCall // POST dependencies calls, in call order
	nextIssueNum  int64         // number handed out by the next POST /issues

	callLog  []string // ordered mutating-call log: "create-issue", "add-dep", "add-label"
	failDeps bool     // when set, POST dependencies answers 500 (attempts still recorded)

	failDepBlocker int64 // when non-zero, only POST dependencies with this blocker answer 500
}

// fakeIssue records one POST /issues invocation as the SDK sends it.
type fakeIssue struct {
	number int64
	title  string
	body   string
	labels []int64
}

// fakeDepCall records one POST dependencies invocation: issue depends on blocker.
type fakeDepCall struct {
	issue   int64
	blocker int64
	owner   string
	repo    string
}

func newFakeGitea() *fakeGitea {
	return &fakeGitea{
		depsJSON:           map[int64]string{},
		added:              map[int64][]int64{},
		removed:            map[int64][]int64{},
		comments:           map[int64][]string{},
		merges:             map[int64][]mergeCall{},
		reviewRequests:     map[int64][]string{},
		pullsJSON:          "[]",
		edits:              map[int64]string{},
		issueJSON:          map[int64]string{},
		issueCommentsJSON:  map[int64]string{},
		reviewsJSON:        map[int64]string{},
		reviewCommentsJSON: map[int64]map[int64]string{},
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
		case len(parts) == 3 && parts[0] == "issues" && parts[2] == "dependencies" && r.Method == http.MethodPost:
			n, _ := strconv.ParseInt(parts[1], 10, 64)
			var opt struct {
				Index int64  `json:"index"`
				Owner string `json:"owner"`
				Repo  string `json:"repo"`
			}
			if err := json.UnmarshalRead(r.Body, &opt); err != nil {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			fg.callLog = append(fg.callLog, "add-dep")
			fg.depsAdded = append(fg.depsAdded, fakeDepCall{issue: n, blocker: opt.Index, owner: opt.Owner, repo: opt.Repo})
			if fg.failDeps || (fg.failDepBlocker != 0 && opt.Index == fg.failDepBlocker) {
				http.Error(w, "dependency backend down", http.StatusInternalServerError)
				return
			}
			w.WriteHeader(http.StatusCreated)
		case len(parts) == 1 && parts[0] == "issues" && r.Method == http.MethodPost:
			var opt struct {
				Title  string  `json:"title"`
				Body   string  `json:"body"`
				Labels []int64 `json:"labels"`
			}
			if err := json.UnmarshalRead(r.Body, &opt); err != nil {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			fg.nextIssueNum++
			fg.callLog = append(fg.callLog, "create-issue")
			fg.createdIssues = append(fg.createdIssues, fakeIssue{number: fg.nextIssueNum, title: opt.Title, body: opt.Body, labels: opt.Labels})
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"number":%d}`, fg.nextIssueNum)
		case len(parts) == 3 && parts[0] == "issues" && parts[2] == "labels" && r.Method == http.MethodPost:
			n, _ := strconv.ParseInt(parts[1], 10, 64)
			var opt struct {
				Labels []int64 `json:"labels"`
			}
			if err := json.UnmarshalRead(r.Body, &opt); err != nil {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			fg.callLog = append(fg.callLog, "add-label")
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
		case len(parts) == 2 && parts[0] == "issues" && r.Method == http.MethodGet:
			n, _ := strconv.ParseInt(parts[1], 10, 64)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, orEmptyArray(fg.issueJSON[n]))
		case len(parts) == 3 && parts[0] == "issues" && parts[2] == "comments" && r.Method == http.MethodGet:
			n, _ := strconv.ParseInt(parts[1], 10, 64)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, orEmptyArray(fg.issueCommentsJSON[n]))
		case len(parts) == 1 && parts[0] == "pulls" && r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, fg.pullsJSON)
		case len(parts) == 2 && parts[0] == "pulls" && r.Method == http.MethodPatch:
			n, _ := strconv.ParseInt(parts[1], 10, 64)
			var opt struct {
				Body *string `json:"body"`
			}
			if err := json.UnmarshalRead(r.Body, &opt); err != nil {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			if opt.Body != nil {
				fg.edits[n] = *opt.Body
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"number":42,"html_url":"http://fake.local/f/r/pulls/42"}`)
		case len(parts) == 3 && parts[0] == "pulls" && parts[2] == "reviews" && r.Method == http.MethodGet:
			n, _ := strconv.ParseInt(parts[1], 10, 64)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, orEmptyArray(fg.reviewsJSON[n]))
		case len(parts) == 5 && parts[0] == "pulls" && parts[2] == "reviews" && parts[4] == "comments" && r.Method == http.MethodGet:
			n, _ := strconv.ParseInt(parts[1], 10, 64)
			id, _ := strconv.ParseInt(parts[3], 10, 64)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, orEmptyArray(fg.reviewCommentsJSON[n][id]))
		case len(parts) == 1 && parts[0] == "pulls" && r.Method == http.MethodPost:
			fg.prsCreated++
			var po struct {
				Title string `json:"title"`
				Body  string `json:"body"`
			}
			if err := json.UnmarshalRead(r.Body, &po); err == nil {
				fg.createdPRTitles = append(fg.createdPRTitles, po.Title)
				fg.createdPRBodies = append(fg.createdPRBodies, po.Body)
			}
			w.Header().Set("Content-Type", "application/json")
			// The SDK parses PullRequest.Index from the "number" field.
			fmt.Fprint(w, `{"number":42,"html_url":"http://fake.local/f/r/pulls/42"}`)
		case len(parts) == 3 && parts[0] == "pulls" && parts[2] == "merge" && r.Method == http.MethodPost:
			n, _ := strconv.ParseInt(parts[1], 10, 64)
			var opt struct {
				Do                     string `json:"Do"`
				MergeTitleField        string `json:"MergeTitleField"`
				MergeMessageField      string `json:"MergeMessageField"`
				DeleteBranchAfterMerge *bool  `json:"delete_branch_after_merge"`
			}
			if err := json.UnmarshalRead(r.Body, &opt); err != nil {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			fg.merges[n] = append(fg.merges[n], mergeCall{
				style:        opt.Do,
				title:        opt.MergeTitleField,
				message:      opt.MergeMessageField,
				deleteBranch: opt.DeleteBranchAfterMerge != nil && *opt.DeleteBranchAfterMerge,
			})
			if fg.failMerge {
				w.WriteHeader(http.StatusConflict)
				fmt.Fprint(w, `{"message":"Unable to merge: branch has conflicts"}`)
				return
			}
			w.WriteHeader(http.StatusOK)
		case len(parts) == 3 && parts[0] == "pulls" && parts[2] == "requested_reviewers" && r.Method == http.MethodPost:
			n, _ := strconv.ParseInt(parts[1], 10, 64)
			var opt struct {
				Reviewers []string `json:"reviewers"`
			}
			if err := json.UnmarshalRead(r.Body, &opt); err != nil {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			fg.reviewRequests[n] = append(fg.reviewRequests[n], opt.Reviewers...)
			w.WriteHeader(http.StatusAccepted)
		case len(parts) == 3 && parts[0] == "commits" && parts[2] == "status" && r.Method == http.MethodGet:
			// Combined status for a commit SHA (SDK GetCombinedStatus): always green
			// so pollCI/checkCIGate in the end-to-end pipeline tests resolve
			// immediately instead of burning the CI grace period or retrying a 404.
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"state":"success","total_count":1}`)
		default:
			http.NotFound(w, r)
		}
	})
}

// orEmptyArray returns "[]" for an empty fixture string so list endpoints
// always answer with valid JSON.
func orEmptyArray(s string) string {
	if s == "" {
		return "[]"
	}
	return s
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
	{"id":8,"name":"ai-blocked","color":"#e99695"},
	{"id":9,"name":"ai-auto","color":"#1a7f37"},
	{"id":10,"name":"ai-simple-auto","color":"#8250df"},
	{"id":11,"name":"ai-revise","color":"#e36209"},
	{"id":12,"name":"ai-decomposed","color":"#006b75"}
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
	o.taskQueue = newPriorityTaskQueue(taskQueueBuffer)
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
// name over the open-issue list, and that surviving trigger labels (including
// ai-auto/ai-simple-auto) are reported.
func TestListBlockedIssues(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/f/r/issues" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprint(w, `[
			{"number":20,"labels":[{"id":8,"name":"ai-blocked"},{"id":5,"name":"ai-simple"}]},
			{"number":21,"labels":[{"id":8,"name":"ai-blocked"}]},
			{"number":30,"labels":[{"id":1,"name":"ai-ready"}]},
			{"number":40,"labels":[{"id":8,"name":"ai-blocked"},{"id":9,"name":"ai-auto"}]},
			{"number":41,"labels":[{"id":8,"name":"ai-blocked"},{"id":10,"name":"ai-simple-auto"}]}
		]`)
	}))
	defer srv.Close()

	got, err := listBlockedIssues(context.Background(), config{GiteaURL: srv.URL, GiteaToken: "dummy-token"}, "f", "r")
	if err != nil {
		t.Fatalf("listBlockedIssues: %v", err)
	}
	if len(got) != 4 {
		t.Fatalf("blocked issues = %v, want 4 entries (20, 21, 40, 41)", got)
	}
	if got[0].number != 20 || !got[0].hasSimple || got[0].hasReady || got[0].hasAuto || got[0].hasSimpleAuto {
		t.Errorf("issue 20 = %+v, want number=20 hasSimple=true, other triggers false", got[0])
	}
	if got[1].number != 21 || got[1].hasSimple || got[1].hasReady || got[1].hasAuto || got[1].hasSimpleAuto {
		t.Errorf("issue 21 = %+v, want number=21 all triggers false", got[1])
	}
	if got[2].number != 40 || !got[2].hasAuto || got[2].hasReady || got[2].hasSimple || got[2].hasSimpleAuto {
		t.Errorf("issue 40 = %+v, want number=40 hasAuto=true, other triggers false", got[2])
	}
	if got[3].number != 41 || !got[3].hasSimpleAuto || got[3].hasReady || got[3].hasSimple || got[3].hasAuto {
		t.Errorf("issue 41 = %+v, want number=41 hasSimpleAuto=true, other triggers false", got[3])
	}
}

// TestListBlockedIssuesPaginates asserts the blocked-issue walk follows pages:
// a full first page (50 issues) must be followed by the short second page, so
// blocked issues living on page 2 are not missed.
func TestListBlockedIssuesPaginates(t *testing.T) {
	full := new(strings.Builder)
	full.WriteString("[")
	for i := 0; i < blockedIssuePageSize; i++ {
		n := 100 + i
		if i == 0 || i == 20 {
			fmt.Fprintf(full, `{"number":%d,"labels":[{"id":8,"name":"ai-blocked"}]}`, n)
		} else {
			fmt.Fprintf(full, `{"number":%d,"labels":[{"id":1,"name":"ai-ready"}]}`, n)
		}
		if i < blockedIssuePageSize-1 {
			full.WriteString(",")
		}
	}
	full.WriteString("]")

	short := `[
		{"number":200,"labels":[{"id":8,"name":"ai-blocked"},{"id":9,"name":"ai-auto"}]},
		{"number":201,"labels":[{"id":1,"name":"ai-ready"}]}
	]`

	var pages atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/repos/f/r/issues" {
			http.NotFound(w, r)
			return
		}
		p := pages.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if p == 1 {
			fmt.Fprint(w, full.String())
			return
		}
		fmt.Fprint(w, short)
	}))
	defer srv.Close()

	got, err := listBlockedIssues(context.Background(), config{GiteaURL: srv.URL, GiteaToken: "dummy-token"}, "f", "r")
	if err != nil {
		t.Fatalf("listBlockedIssues: %v", err)
	}
	if pages.Load() != 2 {
		t.Errorf("pages fetched = %d, want 2 (full page then short page)", pages.Load())
	}
	if len(got) != 3 {
		t.Fatalf("blocked issues = %v, want 3 entries (100, 120, 200)", got)
	}
	if got[0].number != 100 || got[1].number != 120 {
		t.Errorf("page-1 blocked issues = [%d %d], want [100 120]", got[0].number, got[1].number)
	}
	if got[2].number != 200 || !got[2].hasAuto {
		t.Errorf("page-2 blocked issue = %+v, want number=200 hasAuto=true", got[2])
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
	if outcome, err := o.processIssue(context.Background(), task{key: "f/r#7", owner: "f", repo: "r", index: 7, title: "title", body: "body"}); err != nil {
		t.Fatalf("processIssue: %v", err)
	} else if outcome != outcomeNone {
		t.Errorf("blocked task outcome = %d, want outcomeNone", outcome)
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
	if outcome, err := o.processIssue(context.Background(), task{key: "f/r#7", owner: "f", repo: "r", index: 7, title: "title", body: "body", skipArchitect: true}); err != nil {
		t.Fatalf("processIssue: %v", err)
	} else if outcome != outcomeNone {
		t.Errorf("blocked task outcome = %d, want outcomeNone", outcome)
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

// TestProcessIssueDependencyGatePreservesAuto asserts the gate re-adds ai-auto
// (not ai-ready) when the task was queued with autoMerge=true, so the issue
// keeps its full-pipeline + auto-merge routing through the block/unblock cycle.
func TestProcessIssueDependencyGatePreservesAuto(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	fg.depsJSON[7] = `[{"number":12,"state":"open"}]`
	srv := httptest.NewServer(fg.handler())
	defer srv.Close()

	o := newDepTestOrchestrator(t, srv.URL)
	if outcome, err := o.processIssue(context.Background(), task{key: "f/r#7", owner: "f", repo: "r", index: 7, title: "title", body: "body", autoMerge: true}); err != nil {
		t.Fatalf("processIssue: %v", err)
	} else if outcome != outcomeNone {
		t.Errorf("blocked task outcome = %d, want outcomeNone", outcome)
	}

	fg.mu.Lock()
	defer fg.mu.Unlock()
	if !slices.Contains(fg.added[7], 8) {
		t.Errorf("ai-blocked (id 8) not added to issue 7; added = %v", fg.added[7])
	}
	if !slices.Contains(fg.added[7], 9) {
		t.Errorf("ai-auto (id 9) not re-added to issue 7; added = %v", fg.added[7])
	}
	if slices.Contains(fg.added[7], 1) || slices.Contains(fg.added[7], 5) || slices.Contains(fg.added[7], 10) {
		t.Errorf("wrong trigger re-added despite autoMerge; added = %v", fg.added[7])
	}
}

// TestProcessIssueDependencyGatePreservesSimpleAuto asserts the gate re-adds
// ai-simple-auto when the task was queued with skipArchitect=true and
// autoMerge=true, so the issue keeps its coder-only + auto-merge routing.
func TestProcessIssueDependencyGatePreservesSimpleAuto(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	fg.depsJSON[7] = `[{"number":12,"state":"open"}]`
	srv := httptest.NewServer(fg.handler())
	defer srv.Close()

	o := newDepTestOrchestrator(t, srv.URL)
	if outcome, err := o.processIssue(context.Background(), task{key: "f/r#7", owner: "f", repo: "r", index: 7, title: "title", body: "body", skipArchitect: true, autoMerge: true}); err != nil {
		t.Fatalf("processIssue: %v", err)
	} else if outcome != outcomeNone {
		t.Errorf("blocked task outcome = %d, want outcomeNone", outcome)
	}

	fg.mu.Lock()
	defer fg.mu.Unlock()
	if !slices.Contains(fg.added[7], 8) {
		t.Errorf("ai-blocked (id 8) not added to issue 7; added = %v", fg.added[7])
	}
	if !slices.Contains(fg.added[7], 10) {
		t.Errorf("ai-simple-auto (id 10) not re-added to issue 7; added = %v", fg.added[7])
	}
	if slices.Contains(fg.added[7], 1) || slices.Contains(fg.added[7], 5) || slices.Contains(fg.added[7], 9) {
		t.Errorf("wrong trigger re-added despite skipArchitect+autoMerge; added = %v", fg.added[7])
	}
}

// TestUnblockDependents asserts only issues whose blockers are all closed get
// re-queued (ai-blocked off, comment); a legacy blocked issue without a
// surviving trigger label also gets ai-ready, while an issue whose trigger
// label was preserved by the gate (ai-simple, ai-auto or ai-simple-auto) keeps
// it and gets no ai-ready. Still-blocked issues are left untouched.
func TestUnblockDependents(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	fg.issuesJSON = `[
		{"number":20,"labels":[{"id":8,"name":"ai-blocked"}]},
		{"number":21,"labels":[{"id":8,"name":"ai-blocked"}]},
		{"number":22,"labels":[{"id":8,"name":"ai-blocked"},{"id":5,"name":"ai-simple"}]},
		{"number":23,"labels":[{"id":8,"name":"ai-blocked"},{"id":9,"name":"ai-auto"}]},
		{"number":24,"labels":[{"id":8,"name":"ai-blocked"},{"id":10,"name":"ai-simple-auto"}]}
	]`
	fg.depsJSON[20] = `[{"number":12,"state":"open"}]` // still blocked
	fg.depsJSON[21] = `[]`                             // unblocked, legacy (no trigger label)
	fg.depsJSON[22] = `[]`                             // unblocked, ai-simple preserved
	fg.depsJSON[23] = `[]`                             // unblocked, ai-auto preserved
	fg.depsJSON[24] = `[]`                             // unblocked, ai-simple-auto preserved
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
	for _, num := range []int64{22, 23, 24} {
		if !slices.Contains(fg.removed[num], 8) {
			t.Errorf("ai-blocked not removed from issue %d; removed = %v", num, fg.removed[num])
		}
		if slices.Contains(fg.added[num], 1) {
			t.Errorf("ai-ready added to issue %d despite preserved trigger label; added = %v", num, fg.added[num])
		}
		if len(fg.comments[num]) != 1 || !strings.Contains(fg.comments[num][0], "Все блокирующие задачи закрыты") {
			t.Errorf("unblock comment missing/wrong for issue %d: %v", num, fg.comments[num])
		}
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
		{defaultArchitectFallbackAgent, 93},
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

// runTestGitOut is runTestGit returning stdout for assertions on git output.
func runTestGitOut(t *testing.T, dir string, args ...string) string {
	t.Helper()
	full := append([]string{"-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...)
	cmd := exec.Command("git", full...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return string(out)
}

// TestBootstrapEmptyRepo asserts the empty-repo bootstrap: a commit-less clone
// gets one initial commit on main pushed to origin; a workspace that already
// has commits is left untouched; the call is idempotent.
func TestBootstrapEmptyRepo(t *testing.T) {
	root := t.TempDir()
	bare := filepath.Join(root, "origin.git")
	ws := filepath.Join(root, "ws")
	runTestGit(t, root, "init", "--bare", "-b", "main", bare)
	runTestGit(t, root, "clone", bare, ws)

	ctx := t.Context()
	if err := bootstrapEmptyRepo(ctx, "", ws); err != nil {
		t.Fatalf("bootstrap empty repo: %v", err)
	}
	out, err := exec.CommandContext(ctx, "git", "-C", bare, "rev-list", "--count", "refs/heads/main").Output()
	if err != nil {
		t.Fatalf("bare repo must have refs/heads/main after bootstrap: %v", err)
	}
	if got := strings.TrimSpace(string(out)); got != "1" {
		t.Errorf("commit count on origin/main = %q, want 1", got)
	}
	// Idempotent: a second call must not add another commit.
	if err := bootstrapEmptyRepo(ctx, "", ws); err != nil {
		t.Fatalf("second bootstrap: %v", err)
	}
	out, _ = exec.CommandContext(ctx, "git", "-C", bare, "rev-list", "--count", "refs/heads/main").Output()
	if got := strings.TrimSpace(string(out)); got != "1" {
		t.Errorf("commit count after second bootstrap = %q, want 1", got)
	}

	// A workspace that already has commits (nothing pushed) is untouched.
	root2 := t.TempDir()
	bare2 := filepath.Join(root2, "origin.git")
	ws2 := filepath.Join(root2, "ws")
	runTestGit(t, root2, "init", "--bare", "-b", "main", bare2)
	runTestGit(t, root2, "clone", bare2, ws2)
	runTestGit(t, ws2, "commit", "--allow-empty", "-m", "local only")
	if err := bootstrapEmptyRepo(ctx, "", ws2); err != nil {
		t.Fatalf("bootstrap with existing commits: %v", err)
	}
	if _, err := exec.CommandContext(ctx, "git", "-C", bare2, "rev-parse", "refs/heads/main").Output(); err == nil {
		t.Error("bare repo must stay commit-less when the workspace already has commits")
	}
}

// newSyncTestRepo builds a bare origin with one commit on main plus a clone
// whose task branch ai/issue-1 carries one commit touching a.txt. It returns
// the bare path and the workspace path.
func newSyncTestRepo(t *testing.T) (bare, ws string) {
	t.Helper()
	root := t.TempDir()
	bare = filepath.Join(root, "origin.git")
	ws = filepath.Join(root, "ws")
	runTestGit(t, root, "init", "--bare", "-b", "main", bare)
	runTestGit(t, root, "clone", bare, ws)
	runTestGit(t, ws, "config", "user.name", "Test")
	runTestGit(t, ws, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatalf("write base file: %v", err)
	}
	runTestGit(t, ws, "add", ".")
	runTestGit(t, ws, "commit", "-m", "initial")
	runTestGit(t, ws, "push", "-u", "origin", "main")
	runTestGit(t, ws, "checkout", "-b", "ai/issue-1")
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("task\n"), 0o644); err != nil {
		t.Fatalf("write task file: %v", err)
	}
	runTestGit(t, ws, "add", ".")
	runTestGit(t, ws, "commit", "-m", "task commit")
	return bare, ws
}

// pushMainCommit clones the bare origin into a scratch dir, applies fn to its
// working tree, commits on main and pushes — moving origin/main behind the
// task branch's back.
func pushMainCommit(t *testing.T, bare string, fn func(dir string)) {
	t.Helper()
	root := t.TempDir()
	seed := filepath.Join(root, "seed")
	runTestGit(t, root, "clone", bare, seed)
	runTestGit(t, seed, "config", "user.name", "Test")
	runTestGit(t, seed, "config", "user.email", "test@example.com")
	fn(seed)
	runTestGit(t, seed, "add", "-A")
	runTestGit(t, seed, "commit", "-m", "main update")
	runTestGit(t, seed, "push", "origin", "main")
}

// testGitOK reports whether a git command succeeds in dir (negative checks).
func testGitOK(t *testing.T, dir string, args ...string) bool {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL=/dev/null", "GIT_CONFIG_SYSTEM=/dev/null")
	return cmd.Run() == nil
}

// gitCount runs a git command in dir and parses its integer output.
func gitCount(t *testing.T, dir string, args ...string) int {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		t.Fatalf("parse git output %q: %v", out, err)
	}
	return n
}

// TestSyncBranchWithMainUpToDate asserts the short-circuit: when origin/main
// has no commits missing from HEAD, nothing is rebased and no error is raised.
func TestSyncBranchWithMainUpToDate(t *testing.T) {
	_, ws := newSyncTestRepo(t)
	rebased, files, err := syncBranchWithMain(t.Context(), "", ws, "ai/issue-1", "")
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if rebased {
		t.Error("rebased = true, want false when origin/main has no new commits")
	}
	if files != nil {
		t.Errorf("conflictFiles = %v, want nil", files)
	}
}

// TestSyncBranchWithMainRebase asserts the happy path: a non-conflicting commit
// on origin/main triggers a rebase that lands the task commits on top of the
// fresh main, preserving the task's own change.
func TestSyncBranchWithMainRebase(t *testing.T) {
	bare, ws := newSyncTestRepo(t)
	pushMainCommit(t, bare, func(dir string) {
		if err := os.WriteFile(filepath.Join(dir, "other.txt"), []byte("main\n"), 0o644); err != nil {
			t.Fatalf("write other file: %v", err)
		}
	})
	rebased, files, err := syncBranchWithMain(t.Context(), "", ws, "ai/issue-1", "")
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if !rebased {
		t.Error("rebased = false, want true after a non-conflicting origin/main commit")
	}
	if files != nil {
		t.Errorf("conflictFiles = %v, want nil", files)
	}
	if !testGitOK(t, ws, "merge-base", "--is-ancestor", "origin/main", "HEAD") {
		t.Error("HEAD is not based on the fresh origin/main after rebase")
	}
	if n := gitCount(t, ws, "rev-list", "--count", "origin/main..HEAD"); n != 1 {
		t.Errorf("commits on top of origin/main = %d, want 1", n)
	}
	data, err := os.ReadFile(filepath.Join(ws, "a.txt"))
	if err != nil || strings.TrimSpace(string(data)) != "task" {
		t.Errorf("a.txt after rebase = %q (err %v), want the task change preserved", data, err)
	}
}

// TestSyncBranchWithMainConflict asserts the conflict path: a same-line change
// on both sides reports the conflicting file and leaves the rebase state
// cleanly aborted (no rebase in progress, clean working tree).
func TestSyncBranchWithMainConflict(t *testing.T) {
	bare, ws := newSyncTestRepo(t)
	pushMainCommit(t, bare, func(dir string) {
		if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("main-change\n"), 0o644); err != nil {
			t.Fatalf("write a.txt: %v", err)
		}
	})
	rebased, files, err := syncBranchWithMain(t.Context(), "", ws, "ai/issue-1", "")
	if err != nil {
		t.Fatalf("sync: %v", err)
	}
	if rebased {
		t.Error("rebased = true, want false on conflict")
	}
	if !slices.Equal(files, []string{"a.txt"}) {
		t.Errorf("conflictFiles = %v, want [a.txt]", files)
	}
	if testGitOK(t, ws, "rev-parse", "--verify", "REBASE_HEAD") {
		t.Error("rebase state still present after syncBranchWithMain")
	}
	status, err := runGit(t.Context(), "", ws, "status", "--porcelain")
	if err != nil {
		t.Fatalf("git status: %v", err)
	}
	if strings.TrimSpace(status) != "" {
		t.Errorf("working tree not clean after aborted rebase: %q", status)
	}
}

// TestPrepareWorkspacePRDivergedBase asserts pr mode seeds a fresh task branch
// at the synced upstream tip, not at the local origin/main, when the two have
// diverged (origin carries a commit upstream does not).
func TestPrepareWorkspacePRDivergedBase(t *testing.T) {
	root := t.TempDir()

	// Gitea origin: main carries "base" plus an origin-only commit.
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
	if err := os.WriteFile(filepath.Join(seed, "a.txt"), []byte("origin-only\n"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	runTestGit(t, seed, "commit", "-am", "origin-only")
	runTestGit(t, seed, "push", "origin", "main")
	runTestGit(t, bare, "update-server-info")

	// Upstream: main carries "base" plus an upstream-tip commit — diverged from
	// origin/main.
	upstream := filepath.Join(root, "upstream.git")
	runTestGit(t, root, "init", "--bare", "-b", "main", upstream)
	useed := filepath.Join(root, "seed-upstream")
	runTestGit(t, root, "clone", upstream, useed)
	runTestGit(t, useed, "config", "user.name", "Test")
	runTestGit(t, useed, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(useed, "a.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	runTestGit(t, useed, "add", ".")
	runTestGit(t, useed, "commit", "-m", "base")
	if err := os.WriteFile(filepath.Join(useed, "a.txt"), []byte("upstream-tip\n"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	runTestGit(t, useed, "commit", "-am", "upstream-tip")
	runTestGit(t, useed, "push", "origin", "main")

	workspaces := filepath.Join(root, "ws")
	if err := os.MkdirAll(workspaces, 0o755); err != nil {
		t.Fatalf("mkdir workspaces: %v", err)
	}
	cfg := config{GiteaURL: serveGitRepo(t, root), WorkspacesDir: workspaces}
	export := exportTarget{
		mode:     exportPR,
		settings: upstreamRepoSettings{Provider: "github", URL: upstream},
	}
	ws, err := prepareWorkspace(t.Context(), cfg, "f", "r", 7, export)
	if err != nil {
		t.Fatalf("prepareWorkspace: %v", err)
	}

	// The branch tip is the upstream tip and excludes the origin-only commit.
	branch := "ai/issue-7"
	if got, want := strings.TrimSpace(runTestGitOut(t, ws, "log", "-1", "--format=%s", branch)), "upstream-tip"; got != want {
		t.Errorf("branch tip subject = %q, want %q", got, want)
	}
	if testGitOK(t, ws, "merge-base", "--is-ancestor", "origin/main", branch) {
		t.Error("origin/main is an ancestor of the task branch; want the diverged origin-only commit excluded")
	}
}

// newFakeIndexer writes an executable script that appends its arguments to
// markerPath and exits 0; it stands in for cmd/indexer in tests.
func newFakeIndexer(t *testing.T, markerPath string) string {
	t.Helper()
	script := filepath.Join(t.TempDir(), "fake-indexer.sh")
	content := "#!/bin/sh\nprintf '%s\\n' \"$*\" >> " + markerPath + "\nexit 0\n"
	if err := os.WriteFile(script, []byte(content), 0o755); err != nil {
		t.Fatalf("write fake indexer: %v", err)
	}
	return script
}

// gitOutput runs a git command in dir and returns its trimmed stdout.
func gitOutput(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("git %v: %v", args, err)
	}
	return strings.TrimSpace(string(out))
}

// serveGitRepo serves root over plain HTTP so git can clone owner/repo.git via
// the dumb protocol (run git update-server-info on the repo first). It returns
// the server URL.
func serveGitRepo(t *testing.T, root string) string {
	t.Helper()
	srv := httptest.NewServer(http.FileServer(http.Dir(root)))
	t.Cleanup(srv.Close)
	return srv.URL
}

// TestLastIndexedSHA asserts the per-repo SHA cache: lazy init, isolation
// between owner/repo keys, empty shas ignored, and concurrent access safety.
func TestLastIndexedSHA(t *testing.T) {
	o := &orchestrator{}
	if got := o.getLastIndexedSHA("f", "r"); got != "" {
		t.Errorf("getLastIndexedSHA on fresh orchestrator = %q, want empty", got)
	}
	o.setLastIndexedSHA("f", "r", "sha-r")
	o.setLastIndexedSHA("f", "other", "sha-other")
	o.setLastIndexedSHA("g", "r", "sha-g")
	if got := o.getLastIndexedSHA("f", "r"); got != "sha-r" {
		t.Errorf("getLastIndexedSHA(f, r) = %q, want sha-r", got)
	}
	if got := o.getLastIndexedSHA("f", "other"); got != "sha-other" {
		t.Errorf("getLastIndexedSHA(f, other) = %q, want sha-other (isolation)", got)
	}
	if got := o.getLastIndexedSHA("g", "r"); got != "sha-g" {
		t.Errorf("getLastIndexedSHA(g, r) = %q, want sha-g (isolation)", got)
	}
	// Empty shas are ignored: the previous value survives.
	o.setLastIndexedSHA("f", "r", "")
	if got := o.getLastIndexedSHA("f", "r"); got != "sha-r" {
		t.Errorf("getLastIndexedSHA after empty set = %q, want sha-r", got)
	}
	// Concurrent readers/writers must not race (meaningful under -race).
	var wg sync.WaitGroup
	for i := range 50 {
		wg.Go(func() {
			o.setLastIndexedSHA("f", "r", fmt.Sprintf("sha-%d", i))
			_ = o.getLastIndexedSHA("f", "r")
		})
	}
	wg.Wait()
}

// TestIndexSkipAfterReindex asserts the end-to-end skip scenario: after a
// successful reindexMain on commit X, the processIssue indexing step skips the
// indexer while origin/main is still X; a new commit Y in origin/main runs the
// indexer again and refreshes the cache to Y.
func TestIndexSkipAfterReindex(t *testing.T) {
	root := t.TempDir()
	ownerDir := filepath.Join(root, "f")
	if err := os.MkdirAll(ownerDir, 0o755); err != nil {
		t.Fatalf("mkdir owner dir: %v", err)
	}
	bare := filepath.Join(ownerDir, "r.git")
	runTestGit(t, root, "init", "--bare", "-b", "main", bare)

	// Seed commit X on main and publish it for dumb-HTTP cloning.
	seed := filepath.Join(root, "seed")
	runTestGit(t, root, "clone", bare, seed)
	runTestGit(t, seed, "config", "user.name", "Test")
	runTestGit(t, seed, "config", "user.email", "test@example.com")
	if err := os.WriteFile(filepath.Join(seed, "a.txt"), []byte("X\n"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	runTestGit(t, seed, "add", ".")
	runTestGit(t, seed, "commit", "-m", "X")
	runTestGit(t, seed, "push", "origin", "main")
	runTestGit(t, bare, "update-server-info")
	shaX := gitOutput(t, bare, "rev-parse", "main")

	marker := filepath.Join(root, "indexer-calls.log")
	o := &orchestrator{cfg: config{
		GiteaURL:   serveGitRepo(t, root),
		IndexerBin: newFakeIndexer(t, marker),
	}}

	// reindexMain on X records shaX in the cache.
	o.reindexMain(t.Context(), "f", "r")
	if got := o.getLastIndexedSHA("f", "r"); got != shaX {
		t.Fatalf("lastIndexedSHA after reindexMain = %q, want %q", got, shaX)
	}
	// Drop the reindexMain invocation from the marker: the assertions below count
	// only processIssue-step runs.
	if err := os.Remove(marker); err != nil && !os.IsNotExist(err) {
		t.Fatalf("remove marker: %v", err)
	}

	// Workspace on origin/main == X: the indexer must be skipped.
	ws := filepath.Join(root, "ws")
	runTestGit(t, root, "clone", bare, ws)
	o.indexWorkspaceIfNeeded(t.Context(), "f", "r", ws)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Errorf("indexer ran despite unchanged origin/main == %s", shaX)
	}

	// New commit Y on main: fetch, then the indexer must run and refresh to Y.
	if err := os.WriteFile(filepath.Join(seed, "a.txt"), []byte("Y\n"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	runTestGit(t, seed, "add", ".")
	runTestGit(t, seed, "commit", "-m", "Y")
	runTestGit(t, seed, "push", "origin", "main")
	shaY := gitOutput(t, bare, "rev-parse", "main")
	runTestGit(t, ws, "fetch", "origin")

	o.indexWorkspaceIfNeeded(t.Context(), "f", "r", ws)
	if _, err := os.Stat(marker); err != nil {
		t.Errorf("indexer did not run after new origin/main commit: %v", err)
	}
	if got := o.getLastIndexedSHA("f", "r"); got != shaY {
		t.Errorf("lastIndexedSHA after re-index = %q, want %q", got, shaY)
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

// TestCollectReviewDiffTruncation asserts the compact-diff cap, the inline
// truncation note, and that the complete patch is preserved inside .git (never
// staged by the coder's git add -A).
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
	if !strings.Contains(got, diffTruncatedNote) {
		t.Errorf("oversized diff must contain the truncation note:\n%s", got)
	}
	fullPath := reviewDiffPath(ws)
	if !strings.Contains(got, "Full diff saved to: "+fullPath) {
		t.Errorf("brief must point to the full diff file %s:\n%s", fullPath, got)
	}
	full, err := os.ReadFile(fullPath)
	if err != nil {
		t.Fatalf("read full review diff: %v", err)
	}
	if !strings.Contains(string(full), "+line 19999") {
		t.Error("full review diff file must contain the complete patch")
	}
	if strings.Contains(got, "+line 0") || strings.Contains(got, "+line 19999") {
		t.Error("an oversized single hunk must not be inlined partially")
	}
	if status := runTestGitOut(t, ws, "status", "--porcelain"); strings.TrimSpace(status) != "" {
		t.Errorf("review diff file must not appear as a working-tree change: %q", status)
	}
}

// TestTruncateDiffAtHunk asserts the inline diff is cut only at file or hunk
// boundaries, and that a single oversized hunk yields no inline diff.
func TestTruncateDiffAtHunk(t *testing.T) {
	diff := "diff --git a/a b/a\n@@ -1 +1 @@\n-old\n+new\ndiff --git a/b b/b\n@@ -1 +1 @@\n-old2\n+new2\n"
	limit := strings.Index(diff, "diff --git a/b") + len("\ndiff --git a/b b") // mid second file header
	compact, truncated := truncateDiffAtHunk(diff, limit)
	if !truncated {
		t.Fatal("oversized diff must be reported as truncated")
	}
	if want := "diff --git a/a b/a\n@@ -1 +1 @@\n-old\n+new"; compact != want {
		t.Errorf("compact diff = %q, want complete first file %q", compact, want)
	}

	oneHunk := "diff --git a/big b/big\n@@ -0,0 +1,2 @@\n+line1\n+line2\n"
	if compact, truncated := truncateDiffAtHunk(oneHunk, 50); !truncated || compact != "" {
		t.Errorf("truncateDiffAtHunk(single oversized hunk) = (%q, %v), want (\"\", true)", compact, truncated)
	}
	if compact, truncated := truncateDiffAtHunk(oneHunk, len([]rune(oneHunk))); truncated || compact != oneHunk {
		t.Errorf("diff within budget must be returned unchanged, got (%q, %v)", compact, truncated)
	}
}

// TestFormatReviewDiffInlineBudget asserts the raised inline budget: a
// multi-file/multi-hunk diff larger than the previous 12000-rune cap but
// within maxDiffBriefRunes stays inline without the truncation note, while an
// oversized diff is still cut at a file/hunk boundary and points at the full
// patch file.
func TestFormatReviewDiffInlineBudget(t *testing.T) {
	ws := t.TempDir()
	if err := os.MkdirAll(filepath.Join(ws, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir .git: %v", err)
	}
	mkFile := func(name string, lines int) string {
		var sb strings.Builder
		fmt.Fprintf(&sb, "diff --git a/%s b/%s\n--- a/%s\n+++ b/%s\n@@ -0,0 +1,%d @@\n", name, name, name, name, lines)
		for i := range lines {
			fmt.Fprintf(&sb, "+line %d\n", i)
		}
		return sb.String()
	}
	fits := mkFile("a.txt", 700) + mkFile("b.txt", 700)
	if n := len([]rune(fits)); n <= maxDiffBriefRunes/2 || n >= maxDiffBriefRunes {
		t.Fatalf("inline test diff must exceed the previous 12000-rune cap and fit maxDiffBriefRunes, got %d runes", n)
	}
	got := formatReviewDiff(ws, "a.txt | 700 +\nb.txt | 700 +", fits)
	if strings.Contains(got, diffTruncatedNote) {
		t.Errorf("multi-hunk diff within maxDiffBriefRunes must stay inline:\n%s", got)
	}
	if !strings.Contains(got, "+line 699") {
		t.Error("inline diff must keep the tail of the last hunk")
	}

	over := fits + mkFile("c.txt", 1400)
	if n := len([]rune(over)); n <= maxDiffBriefRunes {
		t.Fatalf("oversized test diff must exceed maxDiffBriefRunes, got %d runes", n)
	}
	got = formatReviewDiff(ws, "a.txt | 700 +\nb.txt | 700 +\nc.txt | 1400 +", over)
	if !strings.Contains(got, diffTruncatedNote) {
		t.Error("oversized diff must contain the truncation note")
	}
	if strings.Contains(got, "+line 1399") {
		t.Error("the oversized third file must not be inlined")
	}
	full, err := os.ReadFile(reviewDiffPath(ws))
	if err != nil {
		t.Fatalf("read full review diff: %v", err)
	}
	if !strings.Contains(string(full), "+line 1399") {
		t.Error("full review diff file must contain the complete patch")
	}
}

// TestCollectReviewDeltaDiff asserts iteration > 1 gets only the changes since
// the previously reviewed commit, and falls back to the full branch diff when
// that commit is unknown.
func TestCollectReviewDeltaDiff(t *testing.T) {
	ws := t.TempDir()
	runTestGit(t, ws, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("line1\n"), 0o644); err != nil {
		t.Fatalf("write base file: %v", err)
	}
	runTestGit(t, ws, "add", ".")
	runTestGit(t, ws, "commit", "-m", "base")
	runTestGit(t, ws, "checkout", "-b", "feature")
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("line1\nline2\n"), 0o644); err != nil {
		t.Fatalf("write first change: %v", err)
	}
	runTestGit(t, ws, "commit", "-am", "first change")
	firstSHA := strings.TrimSpace(runTestGitOut(t, ws, "rev-parse", "HEAD"))
	if err := os.WriteFile(filepath.Join(ws, "a.txt"), []byte("line1\nline2\nline3\n"), 0o644); err != nil {
		t.Fatalf("write second change: %v", err)
	}
	runTestGit(t, ws, "commit", "-am", "second change")

	delta := collectReviewDeltaDiff(t.Context(), "", ws, firstSHA)
	if !strings.Contains(delta, "+line3") || strings.Contains(delta, "+line2") {
		t.Errorf("delta diff must contain only the second change, got:\n%s", delta)
	}
	full, err := os.ReadFile(reviewDiffPath(ws))
	if err != nil {
		t.Fatalf("read full delta diff: %v", err)
	}
	if !strings.Contains(string(full), "+line3") {
		t.Error("full delta diff file must contain the second change")
	}

	fallback := collectReviewDeltaDiff(t.Context(), "", ws, "deadbeefdeadbeef")
	if !strings.Contains(fallback, "+line2") || !strings.Contains(fallback, "+line3") {
		t.Errorf("unknown previous commit must fall back to the full branch diff, got:\n%s", fallback)
	}
}

// TestBuildReviewerBriefChecklist asserts the brief embeds the issue context,
// the pre-collected diff and the full bugs + cleanliness/architecture checklist.
// TestBuildReviewerBriefChecklist guards the deduplication: the review
// checklist (bugs/correctness, architecture, boundary trace, word budget) lives
// exclusively in deploy/opencode/agents/reviewer.md and must not be duplicated
// back into the brief; the brief keeps only task data and the compact role
// header.
func TestBuildReviewerBriefChecklist(t *testing.T) {
	brief := buildReviewerBrief(7, "Add export", "Export CSV bodies.", "", "Diff stat:\n csv.go | 3 +++\n", "", "", 1, false)
	for _, want := range []string{
		"Issue #7: Add export",
		"Export CSV bodies.",
		"Changes to review (git diff):",
		"csv.go | 3 +++",
	} {
		if !strings.Contains(brief, want) {
			t.Errorf("reviewer brief must mention %q", want)
		}
	}
	for _, moved := range []string{
		"Bugs & correctness",
		"Code cleanliness & architecture",
		"SRP",
		"DRY",
		"layered architecture",
		"file:line",
		"300-500 words",
		"Boundary trace",
		"producer/default to consumer/handler",
	} {
		if strings.Contains(brief, moved) {
			t.Errorf("reviewer brief must not duplicate the checklist item %q (it lives in reviewer.md)", moved)
		}
	}
}

// TestBuildReviewerBriefIterationFocus asserts that iteration > 1 adds the
// re-review focus (verify fixes, no new bugs/workarounds, no endless nits).
func TestBuildReviewerBriefIterationFocus(t *testing.T) {
	first := buildReviewerBrief(1, "T", "B", "", "diff", "", "", 1, false)
	if strings.Contains(first, "previous iteration") {
		t.Error("iteration 1 must not mention the previous iteration")
	}
	second := buildReviewerBrief(2, "T", "B", "", "diff", "", "", 2, false)
	for _, want := range []string{"Iteration 2", "previous iteration's findings", "nits"} {
		if !strings.Contains(second, want) {
			t.Errorf("iteration > 1 brief must mention %q", want)
		}
	}
}

// TestBuildReviewerBriefEmptyDiff asserts the fallback note when no diff could
// be collected (e.g. git refs unavailable).
func TestBuildReviewerBriefEmptyDiff(t *testing.T) {
	brief := buildReviewerBrief(3, "T", "B", "", "   ", "", "", 1, false)
	if !strings.Contains(brief, "No pre-collected diff is available") {
		t.Error("empty diffContext must produce the fallback note")
	}
}

// TestLoadRepoConventions asserts that CONVENTIONS.md / ARCHITECTURE.md are read
// from the workspace root (case-sensitive), merged under per-file headers when
// both exist, capped at maxRepoConventionsRunes with a truncation note, and
// empty when neither file is present.
func TestLoadRepoConventions(t *testing.T) {
	t.Run("reads conventions file", func(t *testing.T) {
		ws := t.TempDir()
		if err := os.WriteFile(filepath.Join(ws, "CONVENTIONS.md"), []byte("Use table-driven tests.\n"), 0o644); err != nil {
			t.Fatalf("write CONVENTIONS.md: %v", err)
		}
		got := loadRepoConventions(ws)
		if !strings.Contains(got, "## CONVENTIONS.md") || !strings.Contains(got, "Use table-driven tests.") {
			t.Errorf("conventions not loaded: %q", got)
		}
	})

	t.Run("merges both files with headers", func(t *testing.T) {
		ws := t.TempDir()
		if err := os.WriteFile(filepath.Join(ws, "CONVENTIONS.md"), []byte("conv text"), 0o644); err != nil {
			t.Fatalf("write CONVENTIONS.md: %v", err)
		}
		if err := os.WriteFile(filepath.Join(ws, "ARCHITECTURE.md"), []byte("arch text"), 0o644); err != nil {
			t.Fatalf("write ARCHITECTURE.md: %v", err)
		}
		got := loadRepoConventions(ws)
		if !strings.Contains(got, "## CONVENTIONS.md") || !strings.Contains(got, "conv text") ||
			!strings.Contains(got, "## ARCHITECTURE.md") || !strings.Contains(got, "arch text") {
			t.Errorf("both files must be merged with headers: %q", got)
		}
	})

	t.Run("truncates over the rune limit", func(t *testing.T) {
		ws := t.TempDir()
		big := strings.Repeat("x", maxRepoConventionsRunes+5000)
		if err := os.WriteFile(filepath.Join(ws, "CONVENTIONS.md"), []byte(big), 0o644); err != nil {
			t.Fatalf("write CONVENTIONS.md: %v", err)
		}
		got := loadRepoConventions(ws)
		const note = "\n... (conventions truncated)"
		if !strings.HasSuffix(got, note) {
			t.Error("oversized conventions must end with the truncation note")
		}
		if n := len([]rune(strings.TrimSuffix(got, note))); n != maxRepoConventionsRunes {
			t.Errorf("truncated conventions have %d runes before the note, want %d", n, maxRepoConventionsRunes)
		}
	})

	t.Run("empty when no files", func(t *testing.T) {
		if got := loadRepoConventions(t.TempDir()); got != "" {
			t.Errorf("loadRepoConventions on empty workspace = %q, want \"\"", got)
		}
	})
}

// TestBriefsEmbedConventions asserts the conventions block is injected into all
// four briefs when present and omitted entirely when empty.
func TestBriefsEmbedConventions(t *testing.T) {
	const conv = "Use table-driven tests."
	withConv := []string{
		buildScoutBrief(1, "T", "B", "demo", conv),
		buildArchitectBrief(1, "T", "B", "demo", "ctx", conv),
		buildCoderBrief(1, "T", "B", "plan", "", conv, defaultCoderAgent),
		buildReviewerBrief(1, "T", "B", "", "diff", conv, "", 1, false),
	}
	for i, brief := range withConv {
		if !strings.Contains(brief, "Repository conventions & architecture:\n"+conv) {
			t.Errorf("brief %d must embed the conventions block", i)
		}
	}
	without := []string{
		buildScoutBrief(1, "T", "B", "demo", ""),
		buildArchitectBrief(1, "T", "B", "demo", "ctx", ""),
		buildCoderBrief(1, "T", "B", "plan", "", "", defaultCoderAgent),
		buildReviewerBrief(1, "T", "B", "", "diff", "", "", 1, false),
	}
	for i, brief := range without {
		if strings.Contains(brief, "Repository conventions") {
			t.Errorf("brief %d must omit the conventions block when empty", i)
		}
	}
}

// TestCoderBriefPrefixCacheInvariant asserts the KV-cache layout of the coder
// brief: everything before the "Feedback" section is byte-identical between
// iteration 1 (no feedback) and iteration 2 (with feedback), and everything
// before the "Task" section is byte-identical across different tasks of one
// repository — so the prompt prefix stays reusable in omlx / llama.cpp caches.
func TestCoderBriefPrefixCacheInvariant(t *testing.T) {
	prefixBefore := func(s, marker string) string {
		if i := strings.Index(s, marker); i >= 0 {
			return s[:i]
		}
		return s
	}

	t.Run("iterations share the prefix up to Feedback", func(t *testing.T) {
		const feedbackMarker = "\n\nFeedback and errors from previous iterations:"
		first := buildCoderBrief(7, "Add login", "Issue body", "Design plan text", "", "conv", defaultCoderAgent)
		second := buildCoderBrief(7, "Add login", "Issue body", "Design plan text", "[reviewer] fix nil check", "conv", coderAgentMid)
		if !strings.Contains(second, feedbackMarker) {
			t.Fatal("iteration 2 brief must carry the feedback section")
		}
		if prefixBefore(first, feedbackMarker) != prefixBefore(second, feedbackMarker) {
			t.Error("coder brief prefix before Feedback must be byte-identical across iterations")
		}
	})

	t.Run("tasks share the prefix up to Task", func(t *testing.T) {
		const taskMarker = "\n\nTask:"
		a := buildCoderBrief(1, "Task A", "Body A", "Plan A", "", "conv", defaultCoderAgent)
		b := buildCoderBrief(2, "Task B", "Body B", "Plan B", "", "conv", coderAgentMid)
		if prefixBefore(a, taskMarker) != prefixBefore(b, taskMarker) {
			t.Error("coder brief prefix before Task must be byte-identical across tasks of one repository")
		}
	})
}

// TestCoderBriefMidReasoningDiscipline asserts the reasoning-discipline note is
// appended only for the coder-mid escalation level, at the very end of the brief
// (after the feedback tail) so the KV-cacheable prefix stays byte-identical to
// the base-coder brief.
func TestCoderBriefMidReasoningDiscipline(t *testing.T) {
	const want = "Reasoning discipline: keep your internal thinking focused and linear. Once you verify a file and decide on an edit, apply it immediately — never re-verify or re-derive the same logic multiple times inside your reasoning block."
	mid := buildCoderBrief(2, "T", "B", "plan", "fb", "", coderAgentMid)
	if !strings.Contains(mid, want) {
		t.Error("coder-mid brief must carry the reasoning discipline instruction")
	}
	for _, agent := range []string{defaultCoderAgent, coderAgentHeavy} {
		brief := buildCoderBrief(2, "T", "B", "plan", "fb", "", agent)
		if strings.Contains(brief, "Reasoning discipline") {
			t.Errorf("%s brief must not carry the reasoning discipline instruction", agent)
		}
	}
	base := buildCoderBrief(2, "T", "B", "plan", "fb", "", defaultCoderAgent)
	if !strings.HasPrefix(mid, base) {
		t.Error("mid brief must extend the base brief: the instruction is appended at the very end")
	}
}

// newFinalizeTestOrchestrator builds an orchestrator wired to a fakeGitea
// server for finalize tests: human reviewer set (distinct from the bot) so the
// review-request path is exercised, workspace dir in a temp folder.
func newFinalizeTestOrchestrator(t *testing.T, fg *fakeGitea) (*orchestrator, *httptest.Server) {
	t.Helper()
	srv := httptest.NewServer(fg.handler())
	t.Cleanup(srv.Close)
	o := newDepTestOrchestrator(t, srv.URL)
	o.cfg.HumanReviewer = "human"
	o.botUser = "bot"
	return o, srv
}

// TestFinalizeAutoMergeSuccess asserts the auto-merge path: PR created, merged
// with squash style carrying "Closes #N" and branch deletion, ai-in-progress
// removed, auto-merge comment posted — and NO ready-for-human label, no review
// request and no plain link comment (the task never reaches human review).
func TestFinalizeAutoMergeSuccess(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	o, _ := newFinalizeTestOrchestrator(t, fg)

	client, err := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken("dummy-token"))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	merged, err := o.finalize(context.Background(), client, "f", "r", 7, "ai/issue-7", "title", "body", "", "report", "", true, false, 0, exportTarget{})
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if !merged {
		t.Error("finalize did not report auto-merge")
	}

	fg.mu.Lock()
	defer fg.mu.Unlock()
	if fg.prsCreated != 1 {
		t.Errorf("prsCreated = %d, want 1", fg.prsCreated)
	}
	calls := fg.merges[42]
	if len(calls) != 1 {
		t.Fatalf("merge calls = %d, want 1", len(calls))
	}
	mc := calls[0]
	if mc.style != "squash" {
		t.Errorf("merge style = %q, want squash", mc.style)
	}
	if mc.title != "feat: title (#7)" {
		t.Errorf("merge title = %q, want %q", mc.title, "feat: title (#7)")
	}
	if mc.message != "Closes #7" {
		t.Errorf("merge message = %q, want %q", mc.message, "Closes #7")
	}
	if !mc.deleteBranch {
		t.Error("delete_branch_after_merge not set")
	}
	if slices.Contains(fg.added[7], 3) || slices.Contains(fg.added[42], 3) {
		t.Errorf("ready-for-human added despite auto-merge: issue=%v pr=%v", fg.added[7], fg.added[42])
	}
	if len(fg.reviewRequests[42]) != 0 {
		t.Errorf("review requests = %v, want none on auto-merge", fg.reviewRequests[42])
	}
	if !slices.Contains(fg.removed[7], 2) {
		t.Errorf("ai-in-progress (id 2) not removed from issue 7; removed = %v", fg.removed[7])
	}
	found := false
	for _, c := range fg.comments[7] {
		if strings.Contains(c, "слит в main") {
			found = true
		}
	}
	if !found {
		t.Errorf("auto-merge comment missing: %v", fg.comments[7])
	}
}

// TestFinalizeAutoMergeFallback asserts that a rejected merge (409, e.g. a
// conflict on main) does NOT fail the task: finalize falls back to the standard
// human-review path — ready-for-human on PR and issue, review request, fallback
// comment — and posts no auto-merge success comment.
func TestFinalizeAutoMergeFallback(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	fg.failMerge = true
	o, _ := newFinalizeTestOrchestrator(t, fg)

	client, err := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken("dummy-token"))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	merged, err := o.finalize(context.Background(), client, "f", "r", 7, "ai/issue-7", "title", "body", "", "report", "", true, false, 0, exportTarget{})
	if err != nil {
		t.Fatalf("finalize must not fail on merge rejection: %v", err)
	}
	if merged {
		t.Error("finalize reported auto-merge despite rejected merge")
	}

	fg.mu.Lock()
	defer fg.mu.Unlock()
	if len(fg.merges[42]) != 1 {
		t.Errorf("merge calls = %d, want 1 attempt", len(fg.merges[42]))
	}
	if !slices.Contains(fg.added[7], 3) {
		t.Errorf("ready-for-human (id 3) not added to issue 7 on fallback; added = %v", fg.added[7])
	}
	if !slices.Contains(fg.added[42], 3) {
		t.Errorf("ready-for-human (id 3) not added to PR 42 on fallback; added = %v", fg.added[42])
	}
	if !slices.Contains(fg.reviewRequests[42], "human") {
		t.Errorf("review request for human missing on fallback: %v", fg.reviewRequests[42])
	}
	if !slices.Contains(fg.removed[7], 2) {
		t.Errorf("ai-in-progress (id 2) not removed from issue 7; removed = %v", fg.removed[7])
	}
	fallback, success := false, false
	for _, c := range fg.comments[7] {
		if strings.Contains(c, "не удался") {
			fallback = true
		}
		if strings.Contains(c, "слит в main") {
			success = true
		}
	}
	if !fallback {
		t.Errorf("fallback comment missing: %v", fg.comments[7])
	}
	if success {
		t.Error("auto-merge success comment posted despite rejected merge")
	}
}

// TestFinalizeNoAutoMerge asserts the standard path is untouched when
// autoMerge=false: no merge call, ready-for-human on PR and issue, review
// request, plain link comment.
func TestFinalizeNoAutoMerge(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	o, _ := newFinalizeTestOrchestrator(t, fg)

	client, err := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken("dummy-token"))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	merged, err := o.finalize(context.Background(), client, "f", "r", 7, "ai/issue-7", "title", "body", "", "report", "", false, false, 0, exportTarget{})
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if merged {
		t.Error("finalize reported auto-merge despite autoMerge=false")
	}

	fg.mu.Lock()
	defer fg.mu.Unlock()
	if len(fg.merges[42]) != 0 {
		t.Errorf("merge called despite autoMerge=false: %v", fg.merges[42])
	}
	if !slices.Contains(fg.added[7], 3) || !slices.Contains(fg.added[42], 3) {
		t.Errorf("ready-for-human missing: issue=%v pr=%v", fg.added[7], fg.added[42])
	}
	if !slices.Contains(fg.reviewRequests[42], "human") {
		t.Errorf("review request for human missing: %v", fg.reviewRequests[42])
	}
	found := false
	for _, c := range fg.comments[7] {
		if strings.Contains(c, "Pull Request создан") && !strings.Contains(c, "слит") {
			found = true
		}
	}
	if !found {
		t.Errorf("plain link comment missing: %v", fg.comments[7])
	}
}

// ---- pipeline label sync ----

// newLabelSyncGitea builds a fake Gitea serving the SDK version probe and an
// empty label list for every repo; every label creation is recorded as
// "owner/repo" -> label name. repos serves /api/v1/user/repos.
func newLabelSyncGitea(t *testing.T, repos http.HandlerFunc) (*httptest.Server, func() map[string][]string) {
	t.Helper()
	var mu sync.Mutex
	created := map[string][]string{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/api/v1/version":
			fmt.Fprint(w, `{"version":"1.22.0"}`)
		case r.URL.Path == "/api/v1/user/repos":
			repos(w, r)
		case strings.HasSuffix(r.URL.Path, "/labels") && r.Method == http.MethodGet:
			fmt.Fprint(w, `[]`)
		case strings.HasSuffix(r.URL.Path, "/labels") && r.Method == http.MethodPost:
			var opt struct {
				Name string `json:"name"`
			}
			if err := json.UnmarshalRead(r.Body, &opt); err != nil {
				http.Error(w, "bad body", http.StatusBadRequest)
				return
			}
			repo := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, "/api/v1/repos/"), "/labels")
			mu.Lock()
			created[repo] = append(created[repo], opt.Name)
			mu.Unlock()
			fmt.Fprintf(w, `{"id":1,"name":%q}`, opt.Name)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	snapshot := func() map[string][]string {
		mu.Lock()
		defer mu.Unlock()
		out := make(map[string][]string, len(created))
		for k, v := range created {
			out[k] = slices.Clone(v)
		}
		return out
	}
	return srv, snapshot
}

// TestSyncAllRepoLabels asserts the startup sync creates every pipeline label in
// each repo returned by /api/v1/user/repos, caches the repo keys and skips the
// whole sync for a placeholder token.
func TestSyncAllRepoLabels(t *testing.T) {
	repos := func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, `[{"name":"r1","owner":{"login":"fraq"}},{"name":"r2","owner":{"login":"org"}}]`)
	}
	srv, snapshot := newLabelSyncGitea(t, repos)

	o := &orchestrator{cfg: config{GiteaURL: srv.URL, GiteaToken: "tok"}}
	o.syncAllRepoLabels(context.Background())

	got := snapshot()
	for _, repo := range []string{"fraq/r1", "org/r2"} {
		if len(got[repo]) != len(pipelineLabels) {
			t.Errorf("%s: created %d labels, want %d (%v)", repo, len(got[repo]), len(pipelineLabels), got[repo])
		}
		for _, l := range pipelineLabels {
			if !slices.Contains(got[repo], l.name) {
				t.Errorf("%s: label %q not created", repo, l.name)
			}
		}
		if _, ok := o.syncedRepos.Load(repo); !ok {
			t.Errorf("%s: missing from syncedRepos cache", repo)
		}
	}

	// A placeholder token must skip the sync entirely: no further requests.
	ph := &orchestrator{cfg: config{GiteaURL: srv.URL, GiteaToken: "<GITEA_API_TOKEN>"}}
	ph.syncAllRepoLabels(context.Background())
	if after := snapshot(); len(after) != len(got) || !slices.Equal(got["fraq/r1"], after["fraq/r1"]) {
		t.Errorf("placeholder token triggered extra label requests: %v", after)
	}
}

// TestSyncAllRepoLabelsPaginates asserts the startup sync walks every page of
// /api/v1/user/repos instead of stopping at the first one.
func TestSyncAllRepoLabelsPaginates(t *testing.T) {
	var b strings.Builder
	b.WriteString("[")
	for i := range 50 { // exactly one full page: forces a second request
		if i > 0 {
			b.WriteString(",")
		}
		fmt.Fprintf(&b, `{"name":"r%d","owner":{"login":"fraq"}}`, i)
	}
	b.WriteString("]")
	page1 := b.String()

	repos := func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("page") == "2" {
			fmt.Fprint(w, `[{"name":"r50","owner":{"login":"fraq"}}]`)
			return
		}
		fmt.Fprint(w, page1)
	}
	srv, snapshot := newLabelSyncGitea(t, repos)

	o := &orchestrator{cfg: config{GiteaURL: srv.URL, GiteaToken: "tok"}}
	o.syncAllRepoLabels(context.Background())

	got := snapshot()
	if len(got) != 51 {
		t.Errorf("synced %d repos, want 51 (both pages)", len(got))
	}
	if len(got["fraq/r50"]) != len(pipelineLabels) {
		t.Errorf("fraq/r50 (page 2): created %d labels, want %d", len(got["fraq/r50"]), len(pipelineLabels))
	}
}

// TestEnsureRepoLabelsOnceWebhook asserts the first issues webhook for a repo
// syncs its pipeline labels even on action "opened", and that repeated webhooks
// for the same owner/repo issue no further label requests.
func TestEnsureRepoLabelsOnceWebhook(t *testing.T) {
	repos := func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `[]`) }
	srv, snapshot := newLabelSyncGitea(t, repos)

	o := newDepTestOrchestrator(t, srv.URL)
	body := `{"action":"opened","issue":{"number":1,"title":"t","body":"","labels":[]},"repository":{"name":"demo","owner":{"username":"fraq"}}}`
	rec := postWebhook(o, "issues", signPayload([]byte(body)), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("opened webhook: got %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	o.reindexWg.Wait()

	got := snapshot()
	if len(got["fraq/demo"]) != len(pipelineLabels) {
		t.Fatalf("first webhook: created %d labels, want %d (%v)", len(got["fraq/demo"]), len(pipelineLabels), got["fraq/demo"])
	}

	rec = postWebhook(o, "issues", signPayload([]byte(body)), body)
	if rec.Code != http.StatusOK {
		t.Fatalf("repeat webhook: got %d, want 200 (body %q)", rec.Code, rec.Body.String())
	}
	o.reindexWg.Wait()

	if after := snapshot(); len(after["fraq/demo"]) != len(got["fraq/demo"]) {
		t.Errorf("repeat webhook re-synced: %d creations, want %d", len(after["fraq/demo"]), len(got["fraq/demo"]))
	}
}

// TestCollectHumanFeedback asserts the revision feedback collector gathers human
// reviews, inline comments (as "path:line — body") and discussion comments from
// both PR and issue, filtering bot-authored and orchestrator-prefixed entries.
func TestCollectHumanFeedback(t *testing.T) {
	fg := newFakeGitea()
	fg.reviewsJSON[42] = `[{"id":100,"user":{"login":"human"},"body":"Поправь обработку ошибок"}]`
	fg.reviewCommentsJSON[42] = map[int64]string{100: `[
		{"body":"Здесь паника","path":"main.go","position":42},
		{"body":"бот-замечание","path":"x.go","position":1,"user":{"login":"bot"}}
	]`}
	fg.issueCommentsJSON[42] = `[
		{"user":{"login":"human"},"body":"PR discussion note"},
		{"user":{"login":"bot"},"body":"🤖 Оркестратор начал работу"}
	]`
	fg.issueCommentsJSON[7] = `[{"user":{"login":"human"},"body":"Issue note"}]`
	srv := httptest.NewServer(fg.handler())
	defer srv.Close()

	o, _ := newFinalizeTestOrchestrator(t, fg)
	client, err := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken("dummy-token"))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}

	feedback, n := o.collectHumanFeedback(client, "f", "r", 7, 42)
	if n != 4 {
		t.Errorf("collected count = %d, want 4 (review + inline + PR note + issue note)", n)
	}
	for _, want := range []string{
		"Поправь обработку ошибок",
		"main.go:42 — Здесь паника",
		"PR discussion note",
		"Issue note",
		"## PR Review & Inline Comments",
		"## Discussion Comments",
	} {
		if !strings.Contains(feedback, want) {
			t.Errorf("feedback missing %q:\n%s", want, feedback)
		}
	}
	for _, unwanted := range []string{"бот-замечание", "Оркестратор начал работу"} {
		if strings.Contains(feedback, unwanted) {
			t.Errorf("feedback contains bot entry %q:\n%s", unwanted, feedback)
		}
	}
}

// TestCollectHumanFeedbackEmpty asserts a PR with no human activity yields an
// empty feedback block and zero count.
func TestCollectHumanFeedbackEmpty(t *testing.T) {
	fg := newFakeGitea()
	srv := httptest.NewServer(fg.handler())
	defer srv.Close()

	o, _ := newFinalizeTestOrchestrator(t, fg)
	client, err := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken("dummy-token"))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	feedback, n := o.collectHumanFeedback(client, "f", "r", 7, 42)
	if feedback != "" || n != 0 {
		t.Errorf("empty feedback = (%q, %d), want (\"\", 0)", feedback, n)
	}
}

// TestFinalizeRevisionUpdatesExistingPR asserts a revision task (prIndex > 0)
// updates the existing PR description instead of creating a duplicate: no POST
// /pulls, PATCH recorded with the new body, ready-for-human on PR and issue,
// review request, ai-in-progress removed and the "обновлён" comment posted.
func TestFinalizeRevisionUpdatesExistingPR(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	o, _ := newFinalizeTestOrchestrator(t, fg)

	client, err := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken("dummy-token"))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	merged, err := o.finalize(context.Background(), client, "f", "r", 7, "ai/issue-7", "title", "body", "", "report", "", false, true, 42, exportTarget{})
	if err != nil {
		t.Fatalf("finalize revision: %v", err)
	}
	if merged {
		t.Error("finalize revision reported auto-merge despite autoMerge=false")
	}

	fg.mu.Lock()
	defer fg.mu.Unlock()
	if fg.prsCreated != 0 {
		t.Errorf("prsCreated = %d, want 0 (revision must not create a PR)", fg.prsCreated)
	}
	if !strings.Contains(fg.edits[42], "report") {
		t.Errorf("PR body edit missing coder report: %q", fg.edits[42])
	}
	if !slices.Contains(fg.added[7], 3) || !slices.Contains(fg.added[42], 3) {
		t.Errorf("ready-for-human missing: issue=%v pr=%v", fg.added[7], fg.added[42])
	}
	if !slices.Contains(fg.reviewRequests[42], "human") {
		t.Errorf("review request for human missing: %v", fg.reviewRequests[42])
	}
	if !slices.Contains(fg.removed[7], 2) {
		t.Errorf("ai-in-progress (id 2) not removed from issue 7; removed = %v", fg.removed[7])
	}
	found := false
	for _, c := range fg.comments[7] {
		if strings.Contains(c, "Pull Request обновлён") {
			found = true
		}
	}
	if !found {
		t.Errorf("revision link comment missing: %v", fg.comments[7])
	}
}

// TestFinalizeRevisionAutoMerge asserts a revision with autoMerge merges the
// existing PR (no creation) and posts the revision merge message.
func TestFinalizeRevisionAutoMerge(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	o, _ := newFinalizeTestOrchestrator(t, fg)

	client, err := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken("dummy-token"))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	merged, err := o.finalize(context.Background(), client, "f", "r", 7, "ai/issue-7", "title", "body", "", "report", "", true, true, 42, exportTarget{})
	if err != nil {
		t.Fatalf("finalize revision auto-merge: %v", err)
	}
	if !merged {
		t.Error("finalize revision did not report auto-merge")
	}

	fg.mu.Lock()
	defer fg.mu.Unlock()
	if fg.prsCreated != 0 {
		t.Errorf("prsCreated = %d, want 0 (revision must not create a PR)", fg.prsCreated)
	}
	if len(fg.merges[42]) != 1 {
		t.Fatalf("merge calls = %d, want 1 on PR 42", len(fg.merges[42]))
	}
	found := false
	for _, c := range fg.comments[7] {
		if strings.Contains(c, "Доработка завершена") {
			found = true
		}
	}
	if !found {
		t.Errorf("revision merge comment missing: %v", fg.comments[7])
	}
}

// ---- idle notification (Telegram) tests ----

// telegramMock is a mock Telegram Bot API server capturing sendMessage calls.
type telegramMock struct {
	mu       sync.Mutex
	messages []telegramMessage
	paths    []string
	secrets  []string
}

func (m *telegramMock) handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var msg telegramMessage
		if err := json.UnmarshalRead(r.Body, &msg); err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		m.mu.Lock()
		m.messages = append(m.messages, msg)
		m.paths = append(m.paths, r.URL.Path)
		m.secrets = append(m.secrets, r.Header.Get("X-Relay-Secret"))
		m.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
}

func (m *telegramMock) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.messages)
}

func (m *telegramMock) last() telegramMessage {
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.messages) == 0 {
		return telegramMessage{}
	}
	return m.messages[len(m.messages)-1]
}

func (m *telegramMock) text(i int) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i >= len(m.messages) {
		return ""
	}
	return m.messages[i].Text
}

func (m *telegramMock) path(i int) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i >= len(m.paths) {
		return ""
	}
	return m.paths[i]
}

func (m *telegramMock) secret(i int) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	if i >= len(m.secrets) {
		return ""
	}
	return m.secrets[i]
}

// newIdleTestOrchestrator returns an orchestrator wired to a mock Telegram
// server with idle notification enabled (token, chat ID and timeout set).
func newIdleTestOrchestrator(t *testing.T) (*orchestrator, *telegramMock) {
	t.Helper()
	mock := &telegramMock{}
	srv := httptest.NewServer(mock.handler())
	t.Cleanup(srv.Close)

	o := newTestOrchestrator(t)
	o.cfg.TelegramBotToken = "TESTTOKEN"
	o.cfg.TelegramChatID = "42"
	o.cfg.TelegramAPIBase = srv.URL
	o.cfg.IdleNotifyTimeout = time.Minute
	o.telegramClient = newTelegramClient()
	return o, mock
}

// rewindIdleClock stamps idleSince an hour into the past so the notify timeout
// has elapsed deterministically, without sleeping.
func rewindIdleClock(o *orchestrator) {
	o.idleMu.Lock()
	o.idleSince = time.Now().Add(-time.Hour)
	o.idleMu.Unlock()
}

// TestIdleMonitorNoPushAtStartup asserts the monitor never pushes before the
// first task: idleSince is zero at daemon start, so ticks stay quiet.
func TestIdleMonitorNoPushAtStartup(t *testing.T) {
	o, mock := newIdleTestOrchestrator(t)

	oldInterval := idleCheckInterval
	idleCheckInterval = 2 * time.Millisecond
	t.Cleanup(func() { idleCheckInterval = oldInterval })

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		o.runIdleMonitor(ctx)
	}()
	time.Sleep(20 * time.Millisecond) // many ticks
	cancel()
	<-done

	if n := mock.count(); n != 0 {
		t.Errorf("messages sent before any task = %d, want 0", n)
	}
}

// TestIdleMonitorSendsOnceAfterTimeout asserts that after a task completes and
// the idle timeout elapses, exactly one message goes out with the session
// summary; further ticks never duplicate it.
func TestIdleMonitorSendsOnceAfterTimeout(t *testing.T) {
	o, mock := newIdleTestOrchestrator(t)

	o.beginSession(task{key: "f/r#7", owner: "f", repo: "r", index: 7})
	o.finishTask(outcomeCompleted)
	rewindIdleClock(o)

	o.checkIdleAndNotify(context.Background())
	o.checkIdleAndNotify(context.Background()) // repeat tick: no duplicate
	o.checkIdleAndNotify(context.Background())

	if n := mock.count(); n != 1 {
		t.Fatalf("messages sent = %d, want exactly 1", n)
	}
	msg := mock.last()
	if msg.ChatID != "42" {
		t.Errorf("chat_id = %q, want 42", msg.ChatID)
	}
	if !msg.DisableWebPagePreview {
		t.Error("disable_web_page_preview not set")
	}
	for _, want := range []string{"Выполнено: 1", "авто-мерж: 0", "На ручной проверке: 1", "Без изменений: 0", "С ошибкой: 0"} {
		if !strings.Contains(msg.Text, want) {
			t.Errorf("message text missing %q:\n%s", want, msg.Text)
		}
	}
	if p := mock.path(0); p != "/botTESTTOKEN/sendMessage" {
		t.Errorf("request path = %q, want /botTESTTOKEN/sendMessage", p)
	}
}

// TestIdleMonitorResetsSessionOnNewTask asserts a new task after an idle period
// resets the session counters and the next idle push reports only the new
// session's outcomes.
func TestIdleMonitorResetsSessionOnNewTask(t *testing.T) {
	o, mock := newIdleTestOrchestrator(t)

	// Session 1: one completed task, then idle -> first push.
	o.beginSession(task{key: "f/r#7", owner: "f", repo: "r", index: 7})
	o.finishTask(outcomeCompleted)
	rewindIdleClock(o)
	o.checkIdleAndNotify(context.Background())
	if n := mock.count(); n != 1 {
		t.Fatalf("first session messages = %d, want 1", n)
	}

	// Session 2: a new task resets the counters; after it finishes and goes
	// idle again, the push must report only session 2.
	o.beginSession(task{key: "f/r#8", owner: "f", repo: "r", index: 8})
	o.finishTask(outcomeAutoMerged)
	rewindIdleClock(o)
	o.checkIdleAndNotify(context.Background())

	if n := mock.count(); n != 2 {
		t.Fatalf("messages sent = %d, want 2 (one per session)", n)
	}
	msg := mock.last()
	if !strings.Contains(msg.Text, "Выполнено: 1") || !strings.Contains(msg.Text, "авто-мерж: 1") {
		t.Errorf("second session summary wrong (counters not reset):\n%s", msg.Text)
	}
	if strings.Contains(msg.Text, "Выполнено: 2") {
		t.Errorf("session counters accumulated across sessions:\n%s", msg.Text)
	}
}

// TestTelegramRelayBaseAndSecret asserts a custom TELEGRAM_API_BASE (trailing
// slash trimmed) receives the request and X-Relay-Secret is sent when configured,
// omitted when empty.
func TestTelegramRelayBaseAndSecret(t *testing.T) {
	mock := &telegramMock{}
	srv := httptest.NewServer(mock.handler())
	t.Cleanup(srv.Close)

	cfg := config{
		TelegramBotToken:    "TESTTOKEN",
		TelegramChatID:      "42",
		TelegramAPIBase:     srv.URL + "/", // trailing slash must be trimmed
		TelegramRelaySecret: "RELAYSECRET",
	}
	if err := sendTelegramMessage(newTelegramClient(), cfg, "hi"); err != nil {
		t.Fatalf("send via relay: %v", err)
	}
	if p := mock.path(0); p != "/botTESTTOKEN/sendMessage" {
		t.Errorf("path = %q, want /botTESTTOKEN/sendMessage", p)
	}
	if s := mock.secret(0); s != "RELAYSECRET" {
		t.Errorf("X-Relay-Secret = %q, want RELAYSECRET", s)
	}

	// No secret configured: the header must be absent.
	cfg2 := config{TelegramBotToken: "TESTTOKEN", TelegramChatID: "42", TelegramAPIBase: srv.URL}
	if err := sendTelegramMessage(newTelegramClient(), cfg2, "hi"); err != nil {
		t.Fatalf("send without secret: %v", err)
	}
	if s := mock.secret(1); s != "" {
		t.Errorf("X-Relay-Secret = %q, want empty when not configured", s)
	}
}

// TestSendTelegramMessageMasksToken asserts sendTelegramMessage errors never
// carry the bot token: an unreachable API makes client.Do fail with the URL
// (which embeds the token) in the error; the returned error must mask it.
func TestSendTelegramMessageMasksToken(t *testing.T) {
	cfg := config{TelegramBotToken: "SECRET123", TelegramChatID: "42"}
	oldBase := telegramAPIBase
	telegramAPIBase = "http://127.0.0.1:1"
	t.Cleanup(func() { telegramAPIBase = oldBase })
	err := sendTelegramMessage(newTelegramClient(), cfg, "hi")
	if err == nil {
		t.Fatal("sendTelegramMessage to unreachable API: want error, got nil")
	}
	if strings.Contains(err.Error(), "SECRET123") {
		t.Errorf("error leaks the bot token: %v", err)
	}
	if !strings.Contains(err.Error(), "***") {
		t.Errorf("error does not carry the masked token marker: %v", err)
	}
}

// ---- node notification tests ----

// TestNodeNotifyEndpoints asserts the /notify/nodes toggle endpoints: off
// writes the flag file and reports "off", on removes the flag file and reports
// "on", status reflects the current state, and both toggles accept GET as well
// as POST for browser use.
func TestNodeNotifyEndpoints(t *testing.T) {
	o, _ := newIdleTestOrchestrator(t)
	flagFile := filepath.Join(t.TempDir(), ".node-notify-disabled")
	o.cfg.NodeNotifyFlagFile = flagFile

	call := func(method, path string, h http.HandlerFunc) string {
		rec := httptest.NewRecorder()
		h(rec, httptest.NewRequest(method, path, nil))
		return rec.Body.String()
	}

	// The atomic starts false: status reports off before any toggle.
	if got := call(http.MethodGet, "/notify/nodes", o.handleNodeNotifyStatus); got != "off" {
		t.Errorf("status before toggle = %q, want off", got)
	}

	// off: writes the flag file so the choice survives restarts.
	if got := call(http.MethodPost, "/notify/nodes/off", o.handleNodeNotifyOff); got != "node notifications: off" {
		t.Errorf("off response = %q, want %q", got, "node notifications: off")
	}
	data, err := os.ReadFile(flagFile)
	if err != nil {
		t.Fatalf("flag file after off: %v", err)
	}
	if string(data) != "off\n" {
		t.Errorf("flag file content = %q, want %q", data, "off\n")
	}
	if got := call(http.MethodGet, "/notify/nodes", o.handleNodeNotifyStatus); got != "off" {
		t.Errorf("status after off = %q, want off", got)
	}

	// on: removes the flag file.
	if got := call(http.MethodGet, "/notify/nodes/on", o.handleNodeNotifyOn); got != "node notifications: on" {
		t.Errorf("on response = %q, want %q", got, "node notifications: on")
	}
	if _, err := os.Stat(flagFile); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("flag file after on: stat err = %v, want ErrNotExist", err)
	}
	if got := call(http.MethodPost, "/notify/nodes", o.handleNodeNotifyStatus); got != "on" {
		t.Errorf("status after on = %q, want on", got)
	}

	// on is idempotent when the flag file is already absent.
	if got := call(http.MethodPost, "/notify/nodes/on", o.handleNodeNotifyOn); got != "node notifications: on" {
		t.Errorf("second on response = %q, want %q", got, "node notifications: on")
	}
}

// TestNodeNotifySuppression asserts pushTelegram is silent while notifications
// are toggled off and delivers exactly one message when they are on.
func TestNodeNotifySuppression(t *testing.T) {
	o, mock := newIdleTestOrchestrator(t)

	o.nodeNotifyEnabled.Store(false)
	o.pushTelegram("hidden")
	o.reindexWg.Wait()
	if n := mock.count(); n != 0 {
		t.Errorf("messages sent while off = %d, want 0", n)
	}

	o.nodeNotifyEnabled.Store(true)
	o.pushTelegram("visible")
	o.reindexWg.Wait()
	if n := mock.count(); n != 1 {
		t.Fatalf("messages sent while on = %d, want 1", n)
	}
	if got := mock.last().Text; got != "visible" {
		t.Errorf("message text = %q, want %q", got, "visible")
	}
	if p := mock.path(0); !strings.Contains(p, "/botTESTTOKEN/sendMessage") {
		t.Errorf("request path = %q, want the bot sendMessage path", p)
	}
}

// initFinalizeWorkspaceGit seeds a git workspace for finalize tests: main with
// one commit plus a task branch carrying one change, so branchDiffStat finds a
// non-empty diff against main.
func initFinalizeWorkspaceGit(t *testing.T, o *orchestrator, repo string, index int64) {
	t.Helper()
	ws := workspaceDir(o.cfg.WorkspacesDir, repo, index)
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatalf("mkdir workspace: %v", err)
	}
	runTestGit(t, ws, "init", "-b", "main")
	runTestGit(t, ws, "commit", "--allow-empty", "-m", "initial")
	runTestGit(t, ws, "checkout", "-b", "ai/issue-"+strconv.FormatInt(index, 10))
	if err := os.WriteFile(filepath.Join(ws, "feature.txt"), []byte("work\n"), 0o644); err != nil {
		t.Fatalf("write feature file: %v", err)
	}
	runTestGit(t, ws, "add", "feature.txt")
	runTestGit(t, ws, "commit", "-m", "work")
}

// TestFinalizeUsesConventionalCommitSubject asserts finalize derives both the PR
// title and the squash-merge title from a valid Conventional Commit subject
// returned by the fast role, appending the "(#<N>)" reference exactly once.
func TestFinalizeUsesConventionalCommitSubject(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	o, _ := newFinalizeTestOrchestrator(t, fg)
	gw := captureFastServer(t, "fix: correct title", nil)
	defer gw.Close()
	o.cfg.LLMGatewayURL = gw.URL
	initFinalizeWorkspaceGit(t, o, "r", 7)

	client, err := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken("dummy-token"))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	merged, err := o.finalize(context.Background(), client, "f", "r", 7, "ai/issue-7", "title", "body", "", "report", "", true, false, 0, exportTarget{})
	if err != nil {
		t.Fatalf("finalize: %v", err)
	}
	if !merged {
		t.Error("finalize did not report auto-merge")
	}
	fg.mu.Lock()
	defer fg.mu.Unlock()
	if len(fg.createdPRTitles) != 1 || fg.createdPRTitles[0] != "fix: correct title (#7)" {
		t.Errorf("created PR titles = %v, want [%q]", fg.createdPRTitles, "fix: correct title (#7)")
	}
	if len(fg.merges[42]) != 1 || fg.merges[42][0].title != "fix: correct title (#7)" {
		t.Errorf("merge calls = %+v, want title %q", fg.merges[42], "fix: correct title (#7)")
	}
}

// TestFinalizeSubjectFallbackIsLegacy asserts finalize keeps the exact legacy
// "feat: <title> (#N)" title when the fast role returns a generic fallback
// subject (invalid Conventional Commit output).
func TestFinalizeSubjectFallbackIsLegacy(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	o, _ := newFinalizeTestOrchestrator(t, fg)
	gw := echoServer(t, http.StatusOK, "update: nope")
	defer gw.Close()
	o.cfg.LLMGatewayURL = gw.URL
	initFinalizeWorkspaceGit(t, o, "r", 7)

	client, err := codegitea.NewClient(o.cfg.GiteaURL, codegitea.SetToken("dummy-token"))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	if _, err := o.finalize(context.Background(), client, "f", "r", 7, "ai/issue-7", "title", "body", "", "report", "", true, false, 0, exportTarget{}); err != nil {
		t.Fatalf("finalize: %v", err)
	}
	fg.mu.Lock()
	defer fg.mu.Unlock()
	if len(fg.createdPRTitles) != 1 || fg.createdPRTitles[0] != "feat: title (#7)" {
		t.Errorf("created PR titles = %v, want [%q]", fg.createdPRTitles, "feat: title (#7)")
	}
	if len(fg.merges[42]) != 1 || fg.merges[42][0].title != "feat: title (#7)" {
		t.Errorf("merge calls = %+v, want title %q", fg.merges[42], "feat: title (#7)")
	}
}

// ---- end-to-end processIssue tests (fake opencode + pushable git server) ----

// newPipelineServer serves the fake Gitea API under /api/v1 and the bare
// repository under root through the pushable git http-backend bridge on one
// URL, so processIssue can clone, push and call the API against it.
func newPipelineServer(t *testing.T, fg *fakeGitea, root string) string {
	t.Helper()
	api := fg.handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/") {
			api.ServeHTTP(w, r)
			return
		}
		gitCGIHandler(root).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// seedPipelineRepo creates the bare f/r.git repository under root with one
// commit on main and returns root.
func seedPipelineRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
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
	if err := os.WriteFile(filepath.Join(seed, "a.txt"), []byte("X\n"), 0o644); err != nil {
		t.Fatalf("write a.txt: %v", err)
	}
	runTestGit(t, seed, "add", ".")
	runTestGit(t, seed, "commit", "-m", "X")
	runTestGit(t, seed, "push", "origin", "main")
	return root
}

// writePipelineFakeOpencode writes a fake opencode binary for end-to-end
// processIssue tests. scout and architect return canned text; the coder
// commits one change on its first run and declares NO_CHANGES_REQUIRED on
// every later run; the reviewer prints the given outputs per invocation
// (repeating the last). Every invocation appends its agent name to calls.log
// and dumps its brief to brief-<agent>-<n>, so tests can assert call counts
// and retry briefs. It returns the binary path and the state directory.
func writePipelineFakeOpencode(t *testing.T, reviewerOutputs ...string) (string, string) {
	t.Helper()
	if len(reviewerOutputs) == 0 {
		t.Fatal("writePipelineFakeOpencode requires at least one reviewer output")
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "opencode-fake")
	var cases strings.Builder
	for i, out := range reviewerOutputs {
		fmt.Fprintf(&cases, "          %d) printf '%%s\\n' '%s' ;;\n", i+1, out)
	}
	fmt.Fprintf(&cases, "          *) printf '%%s\\n' '%s' ;;\n", reviewerOutputs[len(reviewerOutputs)-1])
	script := `#!/bin/sh
agent=""
brief=""
prev=""
for a in "$@"; do
  [ "$prev" = "--agent" ] && agent="$a"
  brief="$a"
  prev="$a"
done
n=0
if [ -f "` + dir + `/count-$agent" ]; then n=$(cat "` + dir + `/count-$agent"); fi
n=$((n+1))
printf '%s' "$n" > "` + dir + `/count-$agent"
printf '%s\n' "$agent" >> "` + dir + `/calls.log"
printf '%s' "$brief" > "` + dir + `/brief-$agent-$n"
case "$agent" in
  scout) echo "scout context" ;;
  architect) echo "design plan" ;;
  coder)
    if [ "$n" = 1 ]; then
      git config user.name Test >/dev/null 2>&1
      git config user.email test@example.com >/dev/null 2>&1
      printf 'change\n' > change.txt
      git add -A
      git commit -m "feat: change" >/dev/null 2>&1
      echo "Implemented the requested change."
    else
      echo "NO_CHANGES_REQUIRED: the task is already implemented."
    fi ;;
  reviewer)
    case "$n" in
` + cases.String() + `    esac ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake opencode script: %v", err)
	}
	return bin, dir
}

// TestProcessIssueNoChangesAfterReviewerFeedback covers the human-review branch
// for a stalled iteration: the coder committed on iteration 1, the reviewer
// asked for changes, and on iteration 2 the coder answers NO_CHANGES_REQUIRED
// without new commits. The task must not fail with ai-failed: it finalizes with
// ready-for-human and outcomeCompleted.
func TestProcessIssueNoChangesAfterReviewerFeedback(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	root := seedPipelineRepo(t)
	o := newDepTestOrchestrator(t, newPipelineServer(t, fg, root))
	o.cfg.ScoutAgent = defaultScoutAgent
	o.cfg.ArchitectAgent = defaultArchitectAgent
	o.cfg.ReviewerAgent = defaultReviewerAgent
	o.cfg.MaxReviewLoops = 3
	o.cfg.AgentTimeout = 30 * time.Second
	bin, _ := writePipelineFakeOpencode(t, "REQUEST CHANGES: fix the error handling.")
	o.cfg.OpenCodeBin = bin

	before := counterValue(t, "ai_factory_tasks_total", map[string]string{"repo": "r", "status": "success"})
	outcome, err := o.processIssue(context.Background(), task{key: "f/r#7", owner: "f", repo: "r", index: 7, title: "title", body: "body"})
	if err != nil {
		t.Fatalf("processIssue: %v", err)
	}
	if outcome != outcomeCompleted {
		t.Errorf("outcome = %d, want outcomeCompleted", outcome)
	}

	fg.mu.Lock()
	defer fg.mu.Unlock()
	if !slices.Contains(fg.added[7], 3) {
		t.Errorf("ready-for-human (3) not added to issue 7; added = %v", fg.added[7])
	}
	if slices.Contains(fg.added[7], 4) {
		t.Errorf("ai-failed (4) must not be added to issue 7; added = %v", fg.added[7])
	}
	if fg.prsCreated != 1 {
		t.Errorf("PRs created = %d, want 1", fg.prsCreated)
	}
	if len(fg.createdPRBodies) != 1 || !strings.Contains(fg.createdPRBodies[0], "NO_CHANGES_REQUIRED") {
		t.Errorf("PR body must carry the coder's NO_CHANGES_REQUIRED confirmation; bodies = %v", fg.createdPRBodies)
	}
	if len(fg.createdPRBodies) == 1 && !strings.Contains(fg.createdPRBodies[0], "Coder response:") {
		t.Errorf("PR body must label the appended coder answer; body = %q", fg.createdPRBodies[0])
	}
	found := false
	for _, c := range fg.comments[7] {
		if strings.Contains(c, "NO_CHANGES_REQUIRED") && strings.Contains(c, "ручное ревью") {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("no comment carries the coder report plus the human-review note; comments = %v", fg.comments[7])
	}
	if after := counterValue(t, "ai_factory_tasks_total", map[string]string{"repo": "r", "status": "success"}); after-before != 1 {
		t.Errorf("tasks_total{status=success} delta = %v, want 1", after-before)
	}
	if _, err := os.Stat(workspaceDir(o.cfg.WorkspacesDir, "r", 7)); !os.IsNotExist(err) {
		t.Errorf("workspace not removed after finalize (stat err = %v)", err)
	}
}

// TestProcessIssueReviewerVerdictRetry covers the single reviewer retry when the
// first output carries no explicit verdict marker (a step-limit cutoff): the
// reviewer is re-run once with a brief demanding a final Verdict: line, and the
// retry result replaces the fragment for verdict parsing — the task approves on
// iteration 1 instead of looping back to the coder.
func TestProcessIssueReviewerVerdictRetry(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	root := seedPipelineRepo(t)
	o := newDepTestOrchestrator(t, newPipelineServer(t, fg, root))
	o.cfg.ScoutAgent = defaultScoutAgent
	o.cfg.ArchitectAgent = defaultArchitectAgent
	o.cfg.ReviewerAgent = defaultReviewerAgent
	o.cfg.MaxReviewLoops = 3
	o.cfg.AgentTimeout = 30 * time.Second
	bin, stateDir := writePipelineFakeOpencode(t,
		"The change looks reasonable overall.", // no verdict marker: cutoff fragment
		"Verdict: APPROVE",
	)
	o.cfg.OpenCodeBin = bin

	outcome, err := o.processIssue(context.Background(), task{key: "f/r#7", owner: "f", repo: "r", index: 7, title: "title", body: "body"})
	if err != nil {
		t.Fatalf("processIssue: %v", err)
	}
	if outcome != outcomeCompleted {
		t.Errorf("outcome = %d, want outcomeCompleted", outcome)
	}

	logBytes, err := os.ReadFile(filepath.Join(stateDir, "calls.log"))
	if err != nil {
		t.Fatalf("read calls.log: %v", err)
	}
	reviewerCalls, coderCalls := 0, 0
	for _, line := range strings.Split(strings.TrimSpace(string(logBytes)), "\n") {
		switch line {
		case "reviewer":
			reviewerCalls++
		case "coder":
			coderCalls++
		}
	}
	if reviewerCalls != 2 {
		t.Errorf("reviewer calls = %d, want 2 (one retry after the marker-less output)", reviewerCalls)
	}
	if coderCalls != 1 {
		t.Errorf("coder calls = %d, want 1 (the retry verdict must replace the fragment, not loop back)", coderCalls)
	}
	retryBrief, err := os.ReadFile(filepath.Join(stateDir, "brief-reviewer-2"))
	if err != nil {
		t.Fatalf("read retry brief: %v", err)
	}
	for _, want := range []string{"Changes to review", "Do NOT call any tools", "Verdict: APPROVE"} {
		if !strings.Contains(string(retryBrief), want) {
			t.Errorf("retry brief missing %q", want)
		}
	}

	fg.mu.Lock()
	defer fg.mu.Unlock()
	if fg.prsCreated != 1 {
		t.Errorf("PRs created = %d, want 1", fg.prsCreated)
	}
}

// TestProcessIssueReviewerEmptyRetryKeepsOriginal covers the guard on the
// reviewer retry: when the retry answers with an empty string, it must not
// erase the first pass's text. The fragment stays as reviewerOutput, the local
// keyword parser reads it as REQUEST CHANGES, iteration 2 hits the
// no-change-after-feedback branch, and the PR body carries both the original
// fragment and the coder's confirmation.
func TestProcessIssueReviewerEmptyRetryKeepsOriginal(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	root := seedPipelineRepo(t)
	o := newDepTestOrchestrator(t, newPipelineServer(t, fg, root))
	o.cfg.ScoutAgent = defaultScoutAgent
	o.cfg.ArchitectAgent = defaultArchitectAgent
	o.cfg.ReviewerAgent = defaultReviewerAgent
	o.cfg.MaxReviewLoops = 3
	o.cfg.AgentTimeout = 30 * time.Second
	bin, stateDir := writePipelineFakeOpencode(t,
		"The change looks reasonable overall.", // no verdict marker: cutoff fragment
		"",                                     // empty retry answer must not replace the fragment
	)
	o.cfg.OpenCodeBin = bin

	outcome, err := o.processIssue(context.Background(), task{key: "f/r#7", owner: "f", repo: "r", index: 7, title: "title", body: "body"})
	if err != nil {
		t.Fatalf("processIssue: %v", err)
	}
	if outcome != outcomeCompleted {
		t.Errorf("outcome = %d, want outcomeCompleted", outcome)
	}

	logBytes, err := os.ReadFile(filepath.Join(stateDir, "calls.log"))
	if err != nil {
		t.Fatalf("read calls.log: %v", err)
	}
	reviewerCalls, coderCalls := 0, 0
	for _, line := range strings.Split(strings.TrimSpace(string(logBytes)), "\n") {
		switch line {
		case "reviewer":
			reviewerCalls++
		case "coder":
			coderCalls++
		}
	}
	if reviewerCalls != 2 {
		t.Errorf("reviewer calls = %d, want 2 (fragment triggers exactly one retry)", reviewerCalls)
	}
	if coderCalls != 2 {
		t.Errorf("coder calls = %d, want 2 (REQUEST CHANGES loops back once)", coderCalls)
	}

	fg.mu.Lock()
	defer fg.mu.Unlock()
	if len(fg.createdPRBodies) != 1 {
		t.Fatalf("PR bodies = %v, want exactly 1", fg.createdPRBodies)
	}
	body := fg.createdPRBodies[0]
	if !strings.Contains(body, "The change looks reasonable overall.") {
		t.Errorf("PR body lost the first-pass reviewer text to the empty retry: %q", body)
	}
	if !strings.Contains(body, "NO_CHANGES_REQUIRED") {
		t.Errorf("PR body missing the coder confirmation: %q", body)
	}
}
