package main

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	codegitea "code.gitea.io/sdk/gitea"
	"github.com/prometheus/client_golang/prometheus"
)

// ---- parseDecomposedSubtasks ----

func TestParseDecomposedSubtasks(t *testing.T) {
	t.Run("clean JSON array", func(t *testing.T) {
		raw := `[{"title":"A","body":"do A","depends_on":[]},{"title":"B","body":"do B","depends_on":[0]}]`
		subs, err := parseDecomposedSubtasks(raw)
		if err != nil {
			t.Fatalf("parse: %v", err)
		}
		if len(subs) != 2 || subs[0].Title != "A" || subs[1].DependsOn[0] != 0 {
			t.Fatalf("subs = %+v", subs)
		}
	})

	t.Run("JSON inside a ```json fence", func(t *testing.T) {
		raw := "Here is the plan:\n```json\n[{\"title\":\"A\",\"body\":\"a\",\"depends_on\":[]},{\"title\":\"B\",\"body\":\"b\",\"depends_on\":[0]}]\n```\nDone."
		subs, err := parseDecomposedSubtasks(raw)
		if err != nil {
			t.Fatalf("parse fenced: %v", err)
		}
		if len(subs) != 2 {
			t.Fatalf("len = %d, want 2", len(subs))
		}
	})

	t.Run("rejects fewer than 2 subtasks", func(t *testing.T) {
		raw := `[{"title":"A","body":"a","depends_on":[]}]`
		if _, err := parseDecomposedSubtasks(raw); err == nil {
			t.Fatal("expected error for a single subtask")
		}
	})

	t.Run("rejects more than 5 subtasks", func(t *testing.T) {
		items := make([]string, 0, 6)
		for i := range 6 {
			items = append(items, fmt.Sprintf(`{"title":"T%d","body":"b","depends_on":[]}`, i))
		}
		if _, err := parseDecomposedSubtasks("[" + strings.Join(items, ",") + "]"); err == nil {
			t.Fatal("expected error for 6 subtasks (contract is 2-5)")
		}
	})

	t.Run("accepts exactly 5 subtasks", func(t *testing.T) {
		items := make([]string, 0, 5)
		for i := range 5 {
			items = append(items, fmt.Sprintf(`{"title":"T%d","body":"b","depends_on":[]}`, i))
		}
		subs, err := parseDecomposedSubtasks("[" + strings.Join(items, ",") + "]")
		if err != nil {
			t.Fatalf("parse 5 subtasks: %v", err)
		}
		if len(subs) != 5 {
			t.Fatalf("len = %d, want 5", len(subs))
		}
	})

	t.Run("rejects forward dependency", func(t *testing.T) {
		raw := `[{"title":"A","body":"a","depends_on":[1]},{"title":"B","body":"b","depends_on":[]}]`
		if _, err := parseDecomposedSubtasks(raw); err == nil {
			t.Fatal("expected error for forward dependency (dep >= i)")
		}
	})

	t.Run("rejects self dependency", func(t *testing.T) {
		raw := `[{"title":"A","body":"a","depends_on":[]},{"title":"B","body":"b","depends_on":[1]}]`
		if _, err := parseDecomposedSubtasks(raw); err == nil {
			t.Fatal("expected error for self dependency")
		}
	})

	t.Run("rejects negative dependency", func(t *testing.T) {
		raw := `[{"title":"A","body":"a","depends_on":[]},{"title":"B","body":"b","depends_on":[-1]}]`
		if _, err := parseDecomposedSubtasks(raw); err == nil {
			t.Fatal("expected error for negative dependency")
		}
	})

	t.Run("rejects empty title or body", func(t *testing.T) {
		raw := `[{"title":"","body":"a","depends_on":[]},{"title":"B","body":"b","depends_on":[]}]`
		if _, err := parseDecomposedSubtasks(raw); err == nil {
			t.Fatal("expected error for empty title")
		}
		raw = `[{"title":"A","body":"  ","depends_on":[]},{"title":"B","body":"b","depends_on":[]}]`
		if _, err := parseDecomposedSubtasks(raw); err == nil {
			t.Fatal("expected error for whitespace-only body")
		}
	})

	t.Run("rejects non-array output", func(t *testing.T) {
		if _, err := parseDecomposedSubtasks("no JSON here"); err == nil {
			t.Fatal("expected error for output without an array")
		}
	})
	t.Run("ignores pseudo-tool text and prose brackets before the array", func(t *testing.T) {
		raw := "[assistant tool call: shell]\ncommand: cd orchestrator && go build ./... && echo [ok]\n\n" +
			`[{"title":"A","body":"do [x] and \"quoted\"","depends_on":[]},{"title":"B","body":"b","depends_on":[0]}]`
		subs, err := parseDecomposedSubtasks(raw)
		if err != nil {
			t.Fatalf("parse with leading pseudo-tool call: %v", err)
		}
		if len(subs) != 2 || subs[0].Body != `do [x] and "quoted"` {
			t.Fatalf("subs = %+v", subs)
		}
	})
	t.Run("finds an array nested in an object", func(t *testing.T) {
		raw := `{"subtasks":[{"title":"A","body":"a","depends_on":[]},{"title":"B","body":"b","depends_on":[]}]}`
		subs, err := parseDecomposedSubtasks(raw)
		if err != nil {
			t.Fatalf("parse object-wrapped array: %v", err)
		}
		if len(subs) != 2 {
			t.Fatalf("len = %d, want 2", len(subs))
		}
	})
	t.Run("skips an invalid bracketed candidate", func(t *testing.T) {
		raw := `[1] then ` + `[{"title":"A","body":"a","depends_on":[]},{"title":"B","body":"b","depends_on":[]}]`
		subs, err := parseDecomposedSubtasks(raw)
		if err != nil {
			t.Fatalf("parse with leading numeric bracket: %v", err)
		}
		if len(subs) != 2 {
			t.Fatalf("len = %d, want 2", len(subs))
		}
	})
	t.Run("rejects pseudo-tool call without a JSON array", func(t *testing.T) {
		if _, err := parseDecomposedSubtasks("[assistant tool call: shell]\ncommand: go build ./..."); err == nil {
			t.Fatal("expected error for pseudo-tool output without a subtask array")
		}
	})
}

// ---- shouldAutoDecompose (infinite-decomposition guard) ----

func TestShouldAutoDecompose(t *testing.T) {
	timeout := fmt.Errorf("opencode coder: %w: signal: killed", errAgentTimeout)
	joined := errors.Join(errAgentsFailed, timeout, errors.New("fallback boom"))

	if !shouldAutoDecompose(timeout, task{}) {
		t.Error("timeout on a fresh issue must trigger decomposition")
	}
	if shouldAutoDecompose(timeout, task{isDecomposed: true}) {
		t.Error("a decomposed subtask must NOT be decomposed again (guard against infinite decomposition)")
	}
	if !shouldAutoDecompose(joined, task{}) {
		t.Error("joined both-attempts-failed timeout must trigger decomposition")
	}
	if shouldAutoDecompose(errors.New("plain failure"), task{}) {
		t.Error("non-timeout failures must not trigger decomposition")
	}
}

// ---- createDecomposedSubtasks via fakeGitea ----

func TestCreateDecomposedSubtasks(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	srv := httptest.NewServer(fg.handler())
	t.Cleanup(srv.Close)
	o := newDepTestOrchestrator(t, srv.URL)
	client, err := codegitea.NewClient(srv.URL, codegitea.SetToken("dummy-token"))
	if err != nil {
		t.Fatalf("client: %v", err)
	}

	subs := []decomposedSubtask{
		{Title: "First part", Body: "implement X", DependsOn: nil},
		{Title: "Second part", Body: "implement Y", DependsOn: []int{0}},
	}
	created, err := o.createDecomposedSubtasks(context.Background(), client, "f", "r", 7, subs, labelAIAuto)
	if err != nil {
		t.Fatalf("createDecomposedSubtasks: %v", err)
	}
	if len(created) != 2 {
		t.Fatalf("created = %v, want 2 issues", created)
	}

	fg.mu.Lock()
	defer fg.mu.Unlock()
	if len(fg.createdIssues) != 2 {
		t.Fatalf("POST /issues calls = %d, want 2", len(fg.createdIssues))
	}
	for i, iss := range fg.createdIssues {
		// Creation carries ONLY ai-decomposed (id 12): the trigger label must not
		// be on the issue yet, or an early issues webhook could start the
		// subtask before its dependencies exist.
		if len(iss.labels) != 1 || iss.labels[0] != 12 {
			t.Errorf("subtask %d creation labels = %v, want only ai-decomposed (12)", i, iss.labels)
		}
		if !strings.Contains(iss.body, "Parent issue: #7") {
			t.Errorf("subtask %d body missing parent link: %q", i, iss.body)
		}
	}
	// The second subtask depends on the first: blocker = created[0], with owner/repo.
	if len(fg.depsAdded) != 1 {
		t.Fatalf("dependency calls = %d, want 1", len(fg.depsAdded))
	}
	dep := fg.depsAdded[0]
	if dep.issue != created[1] || dep.blocker != created[0] || dep.owner != "f" || dep.repo != "r" {
		t.Errorf("dependency call = %+v, want issue=%d blocker=%d owner=f repo=r", dep, created[1], created[0])
	}
	// The trigger label (ai-auto = id 9) lands afterwards via POST labels on both
	// fully-wired subtasks.
	for i, num := range created {
		if !slices.Contains(fg.added[num], 9) {
			t.Errorf("subtask %d (#%d) missing trigger label ai-auto (9); added = %v", i, num, fg.added[num])
		}
	}
	// Call order: both issues created first, then the dependency, then the
	// trigger labels — never a trigger label before its dependencies are wired.
	wantLog := []string{"create-issue", "create-issue", "add-dep", "add-label", "add-label"}
	if !slices.Equal(fg.callLog, wantLog) {
		t.Errorf("call log = %v, want %v", fg.callLog, wantLog)
	}
}

func TestCreateDecomposedSubtasksUnknownTriggerFallsBackToReady(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	srv := httptest.NewServer(fg.handler())
	t.Cleanup(srv.Close)
	o := newDepTestOrchestrator(t, srv.URL)
	client, err := codegitea.NewClient(srv.URL, codegitea.SetToken("dummy-token"))
	if err != nil {
		t.Fatalf("client: %v", err)
	}

	subs := []decomposedSubtask{
		{Title: "A", Body: "a"},
		{Title: "B", Body: "b"},
	}
	if _, err := o.createDecomposedSubtasks(context.Background(), client, "f", "r", 1, subs, "ai-nonexistent"); err != nil {
		t.Fatalf("createDecomposedSubtasks: %v", err)
	}

	fg.mu.Lock()
	defer fg.mu.Unlock()
	for i, iss := range fg.createdIssues {
		// Creation carries only ai-decomposed; the resolved fallback trigger
		// (ai-ready = id 1) is added afterwards via POST labels.
		if len(iss.labels) != 1 || iss.labels[0] != 12 {
			t.Errorf("subtask %d creation labels = %v, want only ai-decomposed (12)", i, iss.labels)
		}
		if !slices.Contains(fg.added[iss.number], 1) {
			t.Errorf("subtask %d (#%d) missing ai-ready (1) fallback trigger; added = %v", i, iss.number, fg.added[iss.number])
		}
	}
}

// TestCreateDecomposedSubtasksDependencyFailure asserts a dependency that never
// lands after its retries: the subtask is NOT triggered (it must not start ahead
// of its blocker), the fully-wired sibling still gets its trigger label, and the
// error names the problematic subtask and blocker.
func TestCreateDecomposedSubtasksDependencyFailure(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	fg.failDeps = true
	srv := httptest.NewServer(fg.handler())
	t.Cleanup(srv.Close)
	o := newDepTestOrchestrator(t, srv.URL)
	client, err := codegitea.NewClient(srv.URL, codegitea.SetToken("dummy-token"))
	if err != nil {
		t.Fatalf("client: %v", err)
	}

	subs := []decomposedSubtask{
		{Title: "First part", Body: "implement X"},
		{Title: "Second part", Body: "implement Y", DependsOn: []int{0}},
	}
	created, err := o.createDecomposedSubtasks(context.Background(), client, "f", "r", 7, subs, labelAIAuto)
	if err == nil {
		t.Fatal("expected error when the dependency never lands")
	}
	if !strings.Contains(err.Error(), "Second part") || !strings.Contains(err.Error(), "#1") {
		t.Errorf("error must name the subtask and blocker, got: %v", err)
	}
	if len(created) != 2 {
		t.Fatalf("created = %v, want 2 issues (creation itself succeeded)", created)
	}

	fg.mu.Lock()
	defer fg.mu.Unlock()
	// One dependency, retried up to 2 times: 3 POST attempts.
	if len(fg.depsAdded) != 3 {
		t.Errorf("dependency attempts = %d, want 3 (initial + 2 retries)", len(fg.depsAdded))
	}
	// The blocked subtask (#2) must NOT carry the trigger label; the fully-wired
	// sibling (#1) keeps it.
	if slices.Contains(fg.added[created[1]], 9) {
		t.Errorf("blocked subtask #%d got trigger label despite unwired dependency; added = %v", created[1], fg.added[created[1]])
	}
	if !slices.Contains(fg.added[created[0]], 9) {
		t.Errorf("fully-wired subtask #%d missing trigger label; added = %v", created[0], fg.added[created[0]])
	}
}

// TestCreateDecomposedSubtasksTransitiveDependencyFailure asserts a failed link
// propagates down the chain: with 0 <- 1 <- 2 and the 0 -> 1 wiring failing,
// subtask 1 stays untriggered (direct failure) AND subtask 2 stays untriggered
// (its blocker 1 never got wired), while only subtask 0 gets the trigger label.
// The pointless 1 -> 2 network call is skipped entirely.
func TestCreateDecomposedSubtasksTransitiveDependencyFailure(t *testing.T) {
	fg := newFakeGitea()
	fg.labelsJSON = allLabelsJSON
	// The fake hands out issue numbers 1, 2, 3 in creation order; the failing
	// link is subtask B (#2) depending on blocker A (#1).
	fg.failDepBlocker = 1
	srv := httptest.NewServer(fg.handler())
	t.Cleanup(srv.Close)
	o := newDepTestOrchestrator(t, srv.URL)
	client, err := codegitea.NewClient(srv.URL, codegitea.SetToken("dummy-token"))
	if err != nil {
		t.Fatalf("client: %v", err)
	}

	subs := []decomposedSubtask{
		{Title: "A", Body: "a"},
		{Title: "B", Body: "b", DependsOn: []int{0}},
		{Title: "C", Body: "c", DependsOn: []int{1}},
	}
	created, err := o.createDecomposedSubtasks(context.Background(), client, "f", "r", 7, subs, labelAIAuto)
	if err == nil {
		t.Fatal("expected error when the dependency never lands")
	}
	if !strings.Contains(err.Error(), "B") || !strings.Contains(err.Error(), "#1") {
		t.Errorf("error must name the subtask and blocker, got: %v", err)
	}
	if len(created) != 3 || created[0] != 1 || created[1] != 2 || created[2] != 3 {
		t.Fatalf("created = %v, want [1 2 3]", created)
	}

	fg.mu.Lock()
	defer fg.mu.Unlock()
	// Only the failing A <- B link is attempted (initial + 2 retries); the
	// transitively blocked B -> C pair is skipped without a network call.
	if len(fg.depsAdded) != 3 {
		t.Errorf("dependency attempts = %d, want 3 (only A <- B, retried)", len(fg.depsAdded))
	}
	for _, dep := range fg.depsAdded {
		if dep.issue != created[1] || dep.blocker != created[0] {
			t.Errorf("unexpected dependency call %+v, want issue=%d blocker=%d", dep, created[1], created[0])
		}
	}
	// Trigger label: only A (no dependencies) gets it; B fails directly and C
	// fails transitively through its unwired blocker.
	if !slices.Contains(fg.added[created[0]], 9) {
		t.Errorf("subtask A (#%d) missing trigger label; added = %v", created[0], fg.added[created[0]])
	}
	if slices.Contains(fg.added[created[1]], 9) {
		t.Errorf("subtask B (#%d) got trigger label despite unwired dependency; added = %v", created[1], fg.added[created[1]])
	}
	if slices.Contains(fg.added[created[2]], 9) {
		t.Errorf("subtask C (#%d) got trigger label despite transitively unwired blocker; added = %v", created[2], fg.added[created[2]])
	}
}

// ---- buildDecomposeBrief ----

func TestBuildDecomposeBrief(t *testing.T) {
	brief := buildDecomposeBrief(42, "Big task", "Do everything.", "f/r", "scout ctx", "plan text", "partial coder out", "conv text")
	for _, want := range []string{
		"Issue #42: Big task",
		"JSON array",
		"decomposition-only request",
		"do NOT call any tools",
		"workspace partially edited or non-compiling",
		"ONLY a strictly valid JSON array",
		"Repository: f/r",
		"conv text",
		"scout ctx",
		"plan text",
		"partial coder out",
	} {
		if !strings.Contains(brief, want) {
			t.Errorf("brief missing %q", want)
		}
	}
	if strings.Contains(brief, "search_codebase") {
		t.Error("decomposition brief must not instruct the architect to explore with code-search")
	}
	// Static prefix (instructions + repo context) must come before task data so
	// the KV-cacheable prefix stays byte-identical across tasks of one repo.
	if strings.Index(brief, "Repository: f/r") > strings.Index(brief, "Issue #42") {
		t.Error("repo context must precede task data in the brief")
	}
}

func TestBuildDecomposeRetryBrief(t *testing.T) {
	base := buildDecomposeBrief(42, "Big task", "Do everything.", "f/r", "scout ctx", "plan text", "partial coder out", "conv text")
	retry := buildDecomposeRetryBrief(base, errors.New("decode subtasks: boom"))
	for _, want := range []string{
		base,
		"previous response was rejected",
		"Do NOT call any tools",
		"decode subtasks: boom",
		"Return ONLY a strictly valid JSON array",
	} {
		if !strings.Contains(retry, want) {
			t.Errorf("retry brief missing %q", want)
		}
	}
}

// ---- processIssue auto-decomposition branch (shouldAutoDecompose) ----

// writeFakeOpencode writes a fake opencode binary playing every pipeline role:
// scout and the regular architect return canned text; the architect's decompose
// run (recognized by the "hit its stage timeout" marker unique to
// buildDecomposeBrief) returns decomposeOut verbatim; coder sleeps far longer
// than the test AgentTimeout, so it is killed with errAgentTimeout.
func writeFakeOpencode(t *testing.T, decomposeOut string) string {
	t.Helper()
	return writeFakeOpencodeSequence(t, decomposeOut)
}

// writeFakeOpencodeSequence is writeFakeOpencode with a different decomposition
// response per invocation (1-based); extra invocations repeat the last response.
func writeFakeOpencodeSequence(t *testing.T, decomposeOutputs ...string) string {
	t.Helper()
	if len(decomposeOutputs) == 0 {
		t.Fatal("writeFakeOpencodeSequence requires at least one output")
	}
	bin := filepath.Join(t.TempDir(), "opencode-fake")
	state := filepath.Join(filepath.Dir(bin), "decompose-call")
	var cases strings.Builder
	for i, out := range decomposeOutputs {
		fmt.Fprintf(&cases, "          %d) printf '%%s\\n' '%s' ;;\n", i+1, out)
	}
	fmt.Fprintf(&cases, "          *) printf '%%s\\n' '%s' ;;\n", decomposeOutputs[len(decomposeOutputs)-1])
	script := `#!/bin/sh
agent=""
brief=""
prev=""
for a in "$@"; do
  [ "$prev" = "--agent" ] && agent="$a"
  brief="$a"
  prev="$a"
done
case "$agent" in
  scout) echo "scout context" ;;
  architect)
    case "$brief" in
      *"hit its stage timeout"*)
        n=0
        if [ -f "` + state + `" ]; then n=$(cat "` + state + `"); fi
        n=$((n+1))
        printf '%s' "$n" > "` + state + `"
        case "$n" in
` + cases.String() + `        esac ;;
      *) echo "design plan" ;;
    esac ;;
  coder*) sleep 30 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake opencode script: %v", err)
	}
	return bin
}

// newDecomposePipelineServer serves a bare git repo over dumb HTTP (so
// prepareWorkspace can clone f/r.git) and the fake Gitea API under /api/v1 on
// one server, returning its URL.
func newDecomposePipelineServer(t *testing.T, fg *fakeGitea) string {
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
	runTestGit(t, bare, "update-server-info")

	api := fg.handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/v1/") {
			api.ServeHTTP(w, r)
			return
		}
		http.FileServer(http.Dir(root)).ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

// counterValue reads one counter series from the default registry; a series
// that does not exist yet (pre-initialized only when its first task starts)
// reads as 0.
func counterValue(t *testing.T, name string, labels map[string]string) float64 {
	t.Helper()
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	for _, f := range families {
		if f.GetName() != name {
			continue
		}
		for _, m := range f.GetMetric() {
			match := true
			for _, l := range m.GetLabel() {
				if want, ok := labels[l.GetName()]; ok && l.GetValue() != want {
					match = false
					break
				}
			}
			if match {
				return m.GetCounter().GetValue()
			}
		}
	}
	return 0
}

// TestProcessIssueAutoDecompose covers the shouldAutoDecompose branch inside
// processIssue: a coder timeout on a fresh issue hands the task to the
// architect. Valid decomposition JSON removes ai-in-progress, adds
// ai-decomposed, deletes the workspace and counts
// tasks_total{status="decomposed"}; invalid architect output sends the task
// through markFailed instead.
func TestProcessIssueAutoDecompose(t *testing.T) {
	const decomposedJSON = `[{"title":"A","body":"a","depends_on":[]},{"title":"B","body":"b","depends_on":[0]}]`

	t.Run("valid decomposition", func(t *testing.T) {
		fg := newFakeGitea()
		fg.labelsJSON = allLabelsJSON
		o := newDepTestOrchestrator(t, newDecomposePipelineServer(t, fg))
		o.cfg.ScoutAgent = defaultScoutAgent
		o.cfg.ArchitectAgent = defaultArchitectAgent
		o.cfg.MaxReviewLoops = 1         // run the iteration loop once: scout → architect → coder
		o.cfg.AgentTimeout = time.Second // coder sleeps far longer -> errAgentTimeout
		o.cfg.OpenCodeBin = writeFakeOpencode(t, decomposedJSON)

		before := counterValue(t, "ai_factory_tasks_total", map[string]string{"repo": "r", "status": "decomposed"})
		outcome, err := o.processIssue(context.Background(), task{key: "f/r#7", owner: "f", repo: "r", index: 7, title: "title", body: "body"})
		if err != nil {
			t.Fatalf("processIssue: %v", err)
		}
		if outcome != outcomeCompleted {
			t.Errorf("outcome = %d, want outcomeCompleted", outcome)
		}

		fg.mu.Lock()
		defer fg.mu.Unlock()
		if !slices.Contains(fg.removed[7], 2) {
			t.Errorf("ai-in-progress (2) not removed from issue 7; removed = %v", fg.removed[7])
		}
		if !slices.Contains(fg.added[7], 12) {
			t.Errorf("ai-decomposed (12) not added to issue 7; added = %v", fg.added[7])
		}
		if len(fg.createdIssues) != 2 {
			t.Fatalf("subtasks created = %d, want 2", len(fg.createdIssues))
		}
		for _, iss := range fg.createdIssues {
			if len(iss.labels) != 1 || iss.labels[0] != 12 {
				t.Errorf("subtask #%d creation labels = %v, want only ai-decomposed (12)", iss.number, iss.labels)
			}
		}
		if after := counterValue(t, "ai_factory_tasks_total", map[string]string{"repo": "r", "status": "decomposed"}); after-before != 1 {
			t.Errorf("tasks_total{status=decomposed} delta = %v, want 1", after-before)
		}
		if _, err := os.Stat(workspaceDir(o.cfg.WorkspacesDir, "r", 7)); !os.IsNotExist(err) {
			t.Errorf("workspace not removed after decomposition (stat err = %v)", err)
		}
	})

	t.Run("invalid architect JSON fails the issue", func(t *testing.T) {
		fg := newFakeGitea()
		fg.labelsJSON = allLabelsJSON
		o := newDepTestOrchestrator(t, newDecomposePipelineServer(t, fg))
		o.cfg.ScoutAgent = defaultScoutAgent
		o.cfg.ArchitectAgent = defaultArchitectAgent
		o.cfg.MaxReviewLoops = 1
		o.cfg.AgentTimeout = time.Second
		o.cfg.OpenCodeBin = writeFakeOpencode(t, "not a json array")

		outcome, err := o.processIssue(context.Background(), task{key: "f/r#7", owner: "f", repo: "r", index: 7, title: "title", body: "body"})
		if err != nil {
			t.Fatalf("processIssue: %v", err)
		}
		if outcome != outcomeFailed {
			t.Errorf("outcome = %d, want outcomeFailed", outcome)
		}

		fg.mu.Lock()
		defer fg.mu.Unlock()
		if len(fg.createdIssues) != 0 {
			t.Errorf("subtasks created despite invalid JSON: %v", fg.createdIssues)
		}
		if !slices.Contains(fg.added[7], 4) {
			t.Errorf("ai-failed (4) not added to issue 7; added = %v", fg.added[7])
		}
	})
	t.Run("pseudo-tool output is retried once and succeeds", func(t *testing.T) {
		fg := newFakeGitea()
		fg.labelsJSON = allLabelsJSON
		o := newDepTestOrchestrator(t, newDecomposePipelineServer(t, fg))
		o.cfg.ScoutAgent = defaultScoutAgent
		o.cfg.ArchitectAgent = defaultArchitectAgent
		o.cfg.MaxReviewLoops = 1
		o.cfg.AgentTimeout = time.Second
		o.cfg.OpenCodeBin = writeFakeOpencodeSequence(t,
			"[assistant tool call: shell]\ncommand: cd orchestrator && go build ./...",
			decomposedJSON,
		)
		outcome, err := o.processIssue(context.Background(), task{key: "f/r#7", owner: "f", repo: "r", index: 7, title: "title", body: "body"})
		if err != nil {
			t.Fatalf("processIssue: %v", err)
		}
		if outcome != outcomeCompleted {
			t.Errorf("outcome = %d, want outcomeCompleted", outcome)
		}
		fg.mu.Lock()
		defer fg.mu.Unlock()
		if len(fg.createdIssues) != 2 {
			t.Fatalf("subtasks created = %d, want 2", len(fg.createdIssues))
		}
		if !slices.Contains(fg.added[7], 12) {
			t.Errorf("ai-decomposed (12) not added to issue 7; added = %v", fg.added[7])
		}
	})
}
