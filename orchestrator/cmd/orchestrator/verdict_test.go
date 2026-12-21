package main

import (
	"errors"
	"slices"
	"strings"
	"testing"
	"unicode"
)

func TestParseVerdict(t *testing.T) {
	tests := []struct {
		name string
		out  string
		want verdict
	}{
		{"plain approve", "Code looks good. VERDICT: APPROVE", vApproved},
		{"approve with nits, lowercase", "verdict: approve with nits", vApprovedNits},
		{"request changes", "REQUEST CHANGES: fix the error handling in main.go", vRequestChanges},
		{"both verdicts present - request changes wins", "I would APPROVE this, but REQUEST CHANGES is needed first", vRequestChanges},
		{"approve with nits checked before approve", "APPROVE WITH NITS", vApprovedNits},
		{"unrecognised output is conservative", "looks fine to me", vRequestChanges},
		{"empty output", "", vRequestChanges},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := parseVerdict(tt.out); got != tt.want {
				t.Errorf("parseVerdict(%q) = %v, want %v", tt.out, got, tt.want)
			}
		})
	}
}

func TestVerdictApproved(t *testing.T) {
	if !vApproved.approved() || !vApprovedNits.approved() {
		t.Error("APPROVE and APPROVE WITH NITS must be approved")
	}
	if vRequestChanges.approved() {
		t.Error("REQUEST CHANGES must not be approved")
	}
}

// TestBuildCoderBriefIncludesFeedback is a regression guard for review finding M1:
// reviewer feedback must reach the coder brief on subsequent iterations.
func TestBuildCoderBriefIncludesFeedback(t *testing.T) {
	brief := buildCoderBrief(7, "Add login", "Issue body", "Design plan text", "[reviewer] fix nil check\n[ci] test failed", "", defaultCoderAgent)
	for _, want := range []string{"Issue #7", "Add login", "Design plan text", "[reviewer] fix nil check", "[ci] test failed"} {
		if !strings.Contains(brief, want) {
			t.Errorf("coder brief must contain %q", want)
		}
	}
}

func TestBuildCoderBriefNoFeedback(t *testing.T) {
	brief := buildCoderBrief(7, "Add login", "Issue body", "Design plan text", "", "", defaultCoderAgent)
	if strings.Contains(brief, "Feedback and errors from previous iterations") {
		t.Error("empty feedback must not produce the feedback section")
	}
}

func TestCoderProducedChanges(t *testing.T) {
	treeA := "aaaa1111"
	treeB := "bbbb2222"
	tests := []struct {
		name   string
		before string
		after  string
		want   bool
	}{
		{"same tree -> false", treeA, treeA, false},
		{"different tree -> true", treeA, treeB, true},
		{"whitespace-only trees -> false", "  \n\t\n", "   \n", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := coderProducedChanges(tt.before, tt.after); got != tt.want {
				t.Errorf("coderProducedChanges(%q, %q) = %v, want %v",
					tt.before, tt.after, got, tt.want)
			}
		})
	}
}

// TestBuildArchitectBriefNoGitSteps guards against the root cause: the architect
// must not instruct git commit/push, which the orchestrator owns.
func TestBuildArchitectBriefNoGitSteps(t *testing.T) {
	brief := buildArchitectBrief(3, "Add feature", "issue body", "demo", "", "")
	for _, want := range []string{
		"must NOT contain git commit / git push",
		"orchestrator",
		"Write your response in English",
	} {
		if !strings.Contains(brief, want) {
			t.Errorf("architect brief must mention %q", want)
		}
	}
}

// TestBuildCoderBriefNoGitSteps guards against the root cause: the coder must
// leave changes in the working tree for the orchestrator to commit and push.
func TestBuildCoderBriefNoGitSteps(t *testing.T) {
	brief := buildCoderBrief(3, "Add feature", "issue body", "design plan", "", "", defaultCoderAgent)
	for _, want := range []string{
		"do NOT run git commit or git push",
		"orchestrator",
		"Write your report in English",
		"go test -timeout 30s ./...",
		"NO_CHANGES_REQUIRED",
	} {
		if !strings.Contains(brief, want) {
			t.Errorf("coder brief must mention %q", want)
		}
	}
}

func TestNoChangesRequired(t *testing.T) {
	tests := []struct {
		name   string
		report string
		want   bool
	}{
		{"marker line", "NO_CHANGES_REQUIRED\nAll tests pass.", true},
		{"status line", "Status: NO_CHANGES_REQUIRED", true},
		{"case insensitive", "no_changes_required", true},
		{"normal report", "Implemented the fix.", false},
		{"empty report", "", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := noChangesRequired(tt.report); got != tt.want {
				t.Errorf("noChangesRequired(%q) = %v, want %v", tt.report, got, tt.want)
			}
		})
	}
}

func TestNoChangesNeedsReview(t *testing.T) {
	if !noChangesNeedsReview(nil, "coder report text") {
		t.Error("successful coder run with a report must be treated as a no-changes outcome, not a failure")
	}
	if noChangesNeedsReview(nil, "  \n") {
		t.Error("successful coder run with an empty report is still a failure")
	}
	if noChangesNeedsReview(errors.New("opencode timeout"), "coder report text") {
		t.Error("a coder execution error is a failure even when partial output exists")
	}
}

func TestFormatCoderReportComment(t *testing.T) {
	got := formatCoderReportComment("  hello  ")
	if !strings.Contains(got, "Отчёт кодера") || !strings.HasSuffix(got, "hello") {
		t.Errorf("unexpected formatted report: %q", got)
	}

	long := strings.Repeat("ж", maxReportCommentChars+50)
	got = formatCoderReportComment(long)
	if !strings.Contains(got, "отчёт обрезан") {
		t.Error("oversized report must be truncated with a note")
	}
	if n := strings.Count(got, "ж"); n != maxReportCommentChars {
		t.Errorf("truncated report has %d runes, want %d", n, maxReportCommentChars)
	}
}

func TestBuildReviewerBrief(t *testing.T) {
	brief := buildReviewerBrief(9, "Fix the parser", "The parser panics on empty input.", "Diff stat:\n main.go | 2 +-\n", "", 1)
	for _, want := range []string{
		"Issue #9: Fix the parser",
		"The parser panics on empty input.",
		"Changes to review (git diff):",
		"main.go | 2 +-",
		"CI runner",
		"Do NOT run tests",
		"file:line",
		"APPROVE WITH NITS",
		"REQUEST CHANGES",
		"search_codebase",
		"300-500 words",
		"Write the entire review in English",
	} {
		if !strings.Contains(brief, want) {
			t.Errorf("reviewer brief must mention %q", want)
		}
	}
	if strings.Contains(brief, "go test ./...") {
		t.Error("reviewer must not be instructed to run tests")
	}
	if strings.Contains(brief, "sparingly") || strings.Contains(brief, "at most 3-4 calls") {
		t.Error("reviewer must be instructed to verify call sites with search_codebase, not to avoid it")
	}
	if strings.Contains(brief, "Iteration 1") {
		t.Error("first iteration must not carry the re-review focus note")
	}
}

func TestOpencodeArgsIsolateProjectConfig(t *testing.T) {
	args := opencodeArgs("coder", "brief text")
	if args[0] != "run" {
		t.Errorf("first arg = %q, want run", args[0])
	}
	if !slices.Contains(args, "--standalone") {
		t.Error("headless runs must use --standalone so env flags reach a private server")
	}
	idx := slices.Index(args, "--agent")
	if idx < 0 || idx+1 >= len(args) || args[idx+1] != "coder" {
		t.Errorf("args must select the coder agent: %v", args)
	}
	if args[len(args)-1] != "brief text" {
		t.Errorf("brief must be the last argument: %v", args)
	}
}

func TestOpencodeEnvDisablesProjectConfig(t *testing.T) {
	if env := opencodeEnv(); !slices.Contains(env, "OPENCODE_DISABLE_PROJECT_CONFIG=1") {
		t.Error("headless runs must disable project config discovery")
	}
}

func TestBuildArchitectBriefBudget(t *testing.T) {
	brief := buildArchitectBrief(3, "Add feature", "issue body", "demo", "scout context", "")
	for _, want := range []string{
		"300-600 words",
		"1000 words",
		"300-400 words",
		"do not paste whole files",
	} {
		if !strings.Contains(brief, want) {
			t.Errorf("architect brief must mention %q", want)
		}
	}
}

// TestBuildArchitectBriefExplorationBudget guards against the issue #2 failure:
// the architect burned ~30 minutes and 51 tool calls circling an out-of-scope
// question. The brief must cap exploration and forbid empirical verification of
// external tools, turning unknowns into stated assumptions instead.
func TestBuildArchitectBriefExplorationBudget(t *testing.T) {
	brief := buildArchitectBrief(3, "Add feature", "issue body", "demo", "scout context", "")
	for _, want := range []string{
		"Exploration budget:",
		"at most 20 tool calls",
		"prefer the scout brief and code-search",
		"never empirically verify behavior of external tools",
		"no fake servers, request capture, or experiments against them",
		"explicit assumption and risk in the design",
		"write the design with a stated assumption rather than continuing to explore",
	} {
		if !strings.Contains(brief, want) {
			t.Errorf("architect brief must mention %q", want)
		}
	}
}

func TestBuildScoutBrief(t *testing.T) {
	brief := buildScoutBrief(3, "Add feature", "issue body", "demo", "")
	for _, want := range []string{
		"search_codebase",
		"Do not modify any files",
		"Do NOT run git commit or git push",
		"file:line",
		"in English",
	} {
		if !strings.Contains(brief, want) {
			t.Errorf("scout brief must mention %q", want)
		}
	}
}

func TestBuildArchitectBriefIncludesScoutContext(t *testing.T) {
	brief := buildArchitectBrief(3, "Add feature", "issue body", "demo", "scout-context-marker", "")
	if !strings.Contains(brief, "scout-context-marker") {
		t.Error("architect brief must include the scout context")
	}
	empty := buildArchitectBrief(3, "Add feature", "issue body", "demo", "  \n", "")
	if !strings.Contains(empty, "No scout context is available") {
		t.Error("architect brief must explain when scout context is empty")
	}
}

func TestBuildCoderBriefEmptyPlan(t *testing.T) {
	brief := buildCoderBrief(4, "Quick fix", "issue body", "  \n\t\n", "", "", defaultCoderAgent)
	if !strings.Contains(brief, "No architect plan is required") {
		t.Error("empty design plan must be replaced with the direct-implementation note")
	}
	if !strings.Contains(brief, "*.test") {
		t.Error("coder brief must warn against committing build artifacts")
	}
}

// TestAgentBriefsAreEnglish enforces that the orchestrator always sends agent
// instructions in English: the coder is tuned for English and loops on mixed
// languages. Issue title/body are task content and may be in any language; this
// test uses English placeholders so it checks the templates themselves.
func TestAgentBriefsAreEnglish(t *testing.T) {
	briefs := map[string]string{
		"scout":     buildScoutBrief(1, "Title", "Body", "demo", ""),
		"architect": buildArchitectBrief(1, "Title", "Body", "demo", "Scout context", ""),
		"coder":     buildCoderBrief(1, "Title", "Body", "Plan", "feedback", "", defaultCoderAgent),
		"reviewer":  buildReviewerBrief(1, "Title", "Body", "diff context", "", 1),
	}
	for name, brief := range briefs {
		if strings.ContainsFunc(brief, func(r rune) bool { return unicode.Is(unicode.Cyrillic, r) }) {
			t.Errorf("%s brief must not contain Cyrillic characters", name)
		}
	}
}

// TestAgentBriefsMentionCodeSearch enforces that every headless brief points
// agents at the code-search MCP tool and shows the exact Code Mode call form,
// since the tool is not exposed as a native top-level tool.
func TestAgentBriefsMentionCodeSearch(t *testing.T) {
	briefs := map[string]string{
		"scout":     buildScoutBrief(1, "Title", "Body", "demo", ""),
		"architect": buildArchitectBrief(1, "Title", "Body", "demo", "Scout context", ""),
		"coder":     buildCoderBrief(1, "Title", "Body", "Plan", "feedback", "", defaultCoderAgent),
		"reviewer":  buildReviewerBrief(1, "Title", "Body", "diff context", "", 1),
	}
	for name, brief := range briefs {
		if !strings.Contains(brief, "search_codebase") {
			t.Errorf("%s brief must mention the code-search MCP tool", name)
		}
		if !strings.Contains(brief, `tools["code-search"].search_codebase`) {
			t.Errorf("%s brief must show the Code Mode call syntax", name)
		}
	}
}

func TestAppendMissingLines(t *testing.T) {
	tests := []struct {
		name     string
		existing string
		lines    []string
		want     string
	}{
		{
			name:     "empty existing appends all",
			existing: "",
			lines:    []string{"a", "b"},
			want:     "a\nb\n",
		},
		{
			name:     "preserves existing and skips duplicates",
			existing: "# comment\n*.test\n",
			lines:    []string{"*.test", "bin/"},
			want:     "# comment\n*.test\nbin/\n",
		},
		{
			name:     "adds newline when existing lacks one",
			existing: "bin/",
			lines:    []string{"dist/"},
			want:     "bin/\ndist/\n",
		},
		{
			name:     "ignores surrounding whitespace when deduplicating",
			existing: "  bin/  \n",
			lines:    []string{"bin/"},
			want:     "  bin/  \n",
		},
		{
			name:     "nothing to add is a no-op",
			existing: "a\nb\n",
			lines:    []string{"a", "b"},
			want:     "a\nb\n",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := appendMissingLines(tt.existing, tt.lines); got != tt.want {
				t.Errorf("appendMissingLines(%q, %v) = %q, want %q", tt.existing, tt.lines, got, tt.want)
			}
		})
	}
}
