package main

import (
	"context"
	"errors"
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"

	codegitea "code.gitea.io/sdk/gitea"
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

	t.Run("rejects more than 6 subtasks", func(t *testing.T) {
		items := make([]string, 0, 7)
		for i := range 7 {
			items = append(items, fmt.Sprintf(`{"title":"T%d","body":"b","depends_on":[]}`, i))
		}
		if _, err := parseDecomposedSubtasks("[" + strings.Join(items, ",") + "]"); err == nil {
			t.Fatal("expected error for 7 subtasks")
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
		// Trigger label (ai-auto = id 9) plus ai-decomposed (id 12) on every subtask.
		hasTrigger, hasDecomposed := false, false
		for _, id := range iss.labels {
			switch id {
			case 9:
				hasTrigger = true
			case 12:
				hasDecomposed = true
			}
		}
		if !hasTrigger || !hasDecomposed {
			t.Errorf("subtask %d labels = %v, want ai-auto (9) and ai-decomposed (12)", i, iss.labels)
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
		hasReady, hasDecomposed := false, false
		for _, id := range iss.labels {
			switch id {
			case 1: // ai-ready
				hasReady = true
			case 12: // ai-decomposed
				hasDecomposed = true
			}
		}
		if !hasReady || !hasDecomposed {
			t.Errorf("subtask %d labels = %v, want ai-ready (1) fallback and ai-decomposed (12)", i, iss.labels)
		}
	}
}

// ---- buildDecomposeBrief ----

func TestBuildDecomposeBrief(t *testing.T) {
	brief := buildDecomposeBrief(42, "Big task", "Do everything.", "f/r", "scout ctx", "plan text", "partial coder out", "conv text")
	for _, want := range []string{
		"Issue #42: Big task",
		"JSON array",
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
	// Static prefix (instructions + repo context) must come before task data so
	// the KV-cacheable prefix stays byte-identical across tasks of one repo.
	if strings.Index(brief, "Repository: f/r") > strings.Index(brief, "Issue #42") {
		t.Error("repo context must precede task data in the brief")
	}
}
