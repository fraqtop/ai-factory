package main

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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
// The verification commands and the NO_CHANGES_REQUIRED protocol live in
// deploy/opencode/agents/coder.md, not in the brief.
func TestBuildCoderBriefNoGitSteps(t *testing.T) {
	brief := buildCoderBrief(3, "Add feature", "issue body", "design plan", "", "", defaultCoderAgent)
	for _, want := range []string{
		"do NOT run git commit or git push",
		"orchestrator",
		"Write your report in English",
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
	brief := buildReviewerBrief(9, "Fix the parser", "The parser panics on empty input.", "", "Diff stat:\n main.go | 2 +-\n", "", "", 1, false)
	for _, want := range []string{
		"Issue #9: Fix the parser",
		"The parser panics on empty input.",
		"Changes to review (git diff):",
		"main.go | 2 +-",
		"CI runner",
		"Do NOT run tests",
		"search_codebase",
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

// TestBuildReviewerBriefDesignIntentAndFindings asserts the reviewer receives
// the architect's design intent on every iteration and previous findings on
// re-review iterations only.
func TestBuildReviewerBriefDesignIntentAndFindings(t *testing.T) {
	first := buildReviewerBrief(9, "Fix parser", "Body", "Design intent marker", "diff", "", "earlier finding", 1, false)
	if !strings.Contains(first, "Design intent (architect plan") || !strings.Contains(first, "Design intent marker") {
		t.Error("reviewer brief must contain the design intent")
	}
	if strings.Contains(first, "Findings from the previous review iteration") {
		t.Error("iteration 1 must not carry previous findings")
	}
	second := buildReviewerBrief(9, "Fix parser", "Body", "Design intent marker", "diff", "", "Finding A: x.go:1 broken", 2, false)
	if !strings.Contains(second, "Findings from the previous review iteration") || !strings.Contains(second, "Finding A: x.go:1 broken") {
		t.Error("iteration > 1 must carry the previous iteration's findings")
	}
	noPlan := buildReviewerBrief(9, "Fix parser", "Body", "   ", "diff", "", "", 1, false)
	if !strings.Contains(noPlan, "no architect plan was produced") {
		t.Error("empty design plan must produce the fallback note")
	}
}

// TestBuildReviewerBriefRevisionScope asserts that the ai-revise brief drops the
// full issue body and scopes the review to the human feedback delta (issue #45
// incident: a full re-review of an already-approved branch burned the reviewer's
// step budget and produced an empty REQUEST CHANGES verdict).
func TestBuildReviewerBriefRevisionScope(t *testing.T) {
	brief := buildReviewerBrief(45, "Expand fast role", "FULL ISSUE BODY MARKER", "Human revision requests:\n- rename raw to rawLog", "Diff stat:\n fast_llm.go | 4 +-\n", "", "", 1, true)
	for _, want := range []string{
		"Issue #45: Expand fast role — REVISION TASK",
		"Human revision requests:",
		"Do not re-review the whole issue",
	} {
		if !strings.Contains(brief, want) {
			t.Errorf("revision brief must mention %q", want)
		}
	}
	if strings.Contains(brief, "FULL ISSUE BODY MARKER") {
		t.Error("revision brief must not embed the full issue body")
	}
	plain := buildReviewerBrief(45, "Expand fast role", "FULL ISSUE BODY MARKER", "", "diff", "", "", 1, false)
	if !strings.Contains(plain, "FULL ISSUE BODY MARKER") {
		t.Error("non-revision brief must embed the issue body")
	}
	if strings.Contains(plain, "REVISION TASK") {
		t.Error("non-revision brief must not carry the revision scope block")
	}
}

// TestBriefHandoffCaps asserts every large handoff embedded in a brief is
// bounded and marked with its truncation note.
func TestBriefHandoffCaps(t *testing.T) {
	bigScout := strings.Repeat("s", maxScoutContextRunes+500)
	arch := buildArchitectBrief(1, "T", "B", "repo", bigScout, "")
	if !strings.Contains(arch, scoutContextTruncatedNote) || strings.Contains(arch, bigScout) {
		t.Error("oversized scout context must be capped in the architect brief")
	}
	bigPlan := strings.Repeat("p", maxArchitectPlanRunes+500)
	coder := buildCoderBrief(1, "T", "B", bigPlan, "", "", defaultCoderAgent)
	if !strings.Contains(coder, planTruncatedNote) || strings.Contains(coder, bigPlan) {
		t.Error("oversized design plan must be capped in the coder brief")
	}
	reviewer := buildReviewerBrief(1, "T", "B", bigPlan, "diff", "", "", 1, false)
	if !strings.Contains(reviewer, planTruncatedNote) || strings.Contains(reviewer, bigPlan) {
		t.Error("oversized design plan must be capped in the reviewer brief")
	}
	bigFeedback := strings.Repeat("f", maxFeedbackRunes+500)
	coder = buildCoderBrief(1, "T", "B", "plan", bigFeedback, "", defaultCoderAgent)
	if !strings.Contains(coder, feedbackTruncatedNote) || strings.Contains(coder, bigFeedback) {
		t.Error("oversized transient feedback must be capped in the coder brief")
	}
	bigFindings := strings.Repeat("g", maxFeedbackRunes+500)
	reviewer = buildReviewerBrief(1, "T", "B", "plan", "diff", "", bigFindings, 2, false)
	if !strings.Contains(reviewer, findingsTruncatedNote) || strings.Contains(reviewer, bigFindings) {
		t.Error("oversized previous findings must be capped in the reviewer brief")
	}
}

// TestComposeCoderFeedback asserts human revision requests persist while the
// transient stage feedback stays a single latest block.
func TestComposeCoderFeedback(t *testing.T) {
	if got := composeCoderFeedback("", "  [reviewer] latest  "); got != "[reviewer] latest" {
		t.Errorf("feedback-only composition = %q", got)
	}
	if got := composeCoderFeedback("", ""); got != "" {
		t.Errorf("empty composition = %q, want empty", got)
	}
	got := composeCoderFeedback("fix API", "[reviewer] latest")
	for _, want := range []string{"[human-review]\nfix API", "[reviewer] latest"} {
		if !strings.Contains(got, want) {
			t.Errorf("composed feedback missing %q:\n%s", want, got)
		}
	}
	long := strings.Repeat("h", maxFeedbackRunes*2)
	got = composeCoderFeedback(long, "[reviewer] latest")
	if !strings.Contains(got, feedbackTruncatedNote) {
		t.Error("oversized human feedback must be capped")
	}
	if !strings.Contains(got, "[reviewer] latest") {
		t.Error("latest stage feedback must survive after capped human feedback")
	}
}

func envValue(env []string, key string) (string, int) {
	val := ""
	count := 0
	prefix := key + "="
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, prefix); ok {
			val = v
			count++
		}
	}
	return val, count
}

// TestOpencodeEnvHeadlessConfigAndPolicies asserts headless runs use the
// dedicated config dir, deny the bloating plugins, disable project config, and
// overwrite any inherited values for those variables.
func TestOpencodeEnvHeadlessConfigAndPolicies(t *testing.T) {
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "agents"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "opencode.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENCODE_HEADLESS_CONFIG_DIR", dir)
	t.Setenv("OPENCODE_CONFIG_DIR", "/old/config")
	t.Setenv("OPENCODE_CONFIG_CONTENT", `{"old":true}`)
	t.Setenv("OPENCODE_DISABLE_PROJECT_CONFIG", "0")

	env := opencodeEnv(headlessPoliciesContent)
	if v, n := envValue(env, "OPENCODE_DISABLE_PROJECT_CONFIG"); v != "1" || n != 1 {
		t.Errorf("OPENCODE_DISABLE_PROJECT_CONFIG = (%q, %d), want (\"1\", 1)", v, n)
	}
	if v, n := envValue(env, "OPENCODE_CONFIG_DIR"); v != dir || n != 1 {
		t.Errorf("OPENCODE_CONFIG_DIR = (%q, %d), want (%q, 1)", v, n, dir)
	}
	content, n := envValue(env, "OPENCODE_CONFIG_CONTENT")
	if n != 1 {
		t.Fatalf("OPENCODE_CONFIG_CONTENT count = %d, want 1", n)
	}
	for _, plugin := range []string{"context-mode", "arkive-compact", "@opencode-cockpit/subagents"} {
		if !strings.Contains(content, `"resource":"`+plugin+`"`) || !strings.Contains(content, `"action":"plugin.use"`) {
			t.Errorf("policies must deny %s, got %s", plugin, content)
		}
	}
}

// TestOpencodeEnvFallbackWhenHeadlessDirMissing asserts a safe fallback to the
// default config location (no OPENCODE_CONFIG_DIR override) when the headless
// dir has not been provisioned yet.
func TestOpencodeEnvFallbackWhenHeadlessDirMissing(t *testing.T) {
	t.Setenv("OPENCODE_HEADLESS_CONFIG_DIR", filepath.Join(t.TempDir(), "missing"))
	t.Setenv("OPENCODE_CONFIG_DIR", "/old/config")
	env := opencodeEnv(headlessPoliciesContent)
	if v, n := envValue(env, "OPENCODE_CONFIG_DIR"); n != 0 {
		t.Errorf("OPENCODE_CONFIG_DIR = (%q, %d), want absent on fallback", v, n)
	}
	if content, n := envValue(env, "OPENCODE_CONFIG_CONTENT"); n != 1 || !strings.Contains(content, "plugin.use") {
		t.Errorf("policies must still apply on fallback, got (%q, %d)", content, n)
	}
}

func TestOpencodeArgsIsolateProjectConfig(t *testing.T) {
	args := opencodeArgs("coder", "", "brief text")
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
	if env := opencodeEnv(headlessPoliciesContent); !slices.Contains(env, "OPENCODE_DISABLE_PROJECT_CONFIG=1") {
		t.Error("headless runs must disable project config discovery")
	}
}

// TestBuildArchitectBriefBudget guards the deduplication: the response-budget
// rules live exclusively in deploy/opencode/agents/architect.md and must not be
// duplicated back into the brief.
func TestBuildArchitectBriefBudget(t *testing.T) {
	brief := buildArchitectBrief(3, "Add feature", "issue body", "demo", "scout context", "")
	for _, moved := range []string{
		"300-600 words",
		"1000 words",
		"300-400 words",
		"do not paste whole files",
	} {
		if strings.Contains(brief, moved) {
			t.Errorf("architect brief must not duplicate the response budget %q (it lives in architect.md)", moved)
		}
	}
}

// TestBuildArchitectBriefExplorationBudget guards the deduplication of the
// issue #2 failure mode (the architect burned ~30 minutes and 51 tool calls
// circling an out-of-scope question): the exploration cap and the
// empirical-probing ban live exclusively in deploy/opencode/agents/architect.md
// and must not be duplicated back into the brief.
func TestBuildArchitectBriefExplorationBudget(t *testing.T) {
	brief := buildArchitectBrief(3, "Add feature", "issue body", "demo", "scout context", "")
	for _, moved := range []string{
		"Exploration budget:",
		"at most 10 tool calls",
		"prefer the scout brief and code-search",
		"never empirically verify behavior of external tools",
		"no fake servers, request capture, or experiments against them",
		"explicit assumption and risk in the design",
		"write the design with a stated assumption rather than continuing to explore",
	} {
		if strings.Contains(brief, moved) {
			t.Errorf("architect brief must not duplicate the exploration budget %q (it lives in architect.md)", moved)
		}
	}
}

// TestBriefHeadersStayCompact guards the deduplication from the other side: the
// static headers of the four role briefs must stay compact — role identification
// for the generic fallback agent, English-only output, the Code Mode search
// syntax and the primary safety rule. Detailed budgets and checklists live
// exclusively in deploy/opencode/agents/*.md, so the headers must remain well
// below the size of the old duplicated blocks (the architect and reviewer
// headers used to exceed 1400 bytes each).
func TestBriefHeadersStayCompact(t *testing.T) {
	headerBefore := func(s, marker string) string {
		if i := strings.Index(s, marker); i >= 0 {
			return s[:i]
		}
		return s
	}
	briefs := map[string]string{
		"scout":     headerBefore(buildScoutBrief(1, "T", "B", "", ""), "\n\nTask to investigate:"),
		"architect": headerBefore(buildArchitectBrief(1, "T", "B", "", "", ""), "\n\nTask:"),
		"coder":     headerBefore(buildCoderBrief(1, "T", "B", "", "", "", defaultCoderAgent), "\n\nTask:"),
		"reviewer":  headerBefore(buildReviewerBrief(1, "T", "B", "", "", "", "", 1, false), "\n\nTask:"),
	}
	for name, header := range briefs {
		if n := len(header); n >= 900 {
			t.Errorf("%s brief header must stay compact (< 900 bytes), got %d", name, n)
		}
	}
}

func TestBuildScoutBrief(t *testing.T) {
	brief := buildScoutBrief(3, "Add feature", "issue body", "demo", "")
	for _, want := range []string{
		"search_codebase",
		"Do not modify any files",
		"Do NOT run git commit or git push",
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
}

// TestAgentBriefsAreEnglish enforces that the orchestrator always sends agent
// instructions in English: the coder is tuned for English and loops on mixed
// languages. Issue title/body are task content and may be in any language; this
// test uses English placeholders so it checks the templates themselves.
func TestAgentBriefsAreEnglish(t *testing.T) {
	briefs := map[string]string{
		"scout":     buildScoutBrief(1, "Title", "Body", "demo", ""),
		"architect": buildArchitectBrief(1, "Title", "Body", "demo", "Scout context", ""),
		"decompose": buildDecomposeBrief(1, "Title", "Body", "demo", "", "Plan", "partial", ""),
		"coder":     buildCoderBrief(1, "Title", "Body", "Plan", "feedback", "", defaultCoderAgent),
		"reviewer":  buildReviewerBrief(1, "Title", "Body", "", "diff context", "", "", 1, false),
	}
	for name, brief := range briefs {
		if strings.ContainsFunc(brief, func(r rune) bool { return unicode.Is(unicode.Cyrillic, r) }) {
			t.Errorf("%s brief must not contain Cyrillic characters", name)
		}
	}
}

// TestAgentBriefsMentionCodeSearch enforces that every headless brief points
// agents at the code-search MCP tool and shows the exact Code Mode call form,
// since the tool is not exposed as a native top-level tool. It also forbids the
// bare search(...) hints: groq-gpt-oss models turn them into tool-call
// validation failures ("attempted to call tool 'search'").
func TestAgentBriefsMentionCodeSearch(t *testing.T) {
	// Decomposition is intentionally tool-free (it reasons from the handoff
	// context, not the broken workspace), so it is covered separately.
	briefs := map[string]string{
		"scout":     buildScoutBrief(1, "Title", "Body", "demo", ""),
		"architect": buildArchitectBrief(1, "Title", "Body", "demo", "Scout context", ""),
		"coder":     buildCoderBrief(1, "Title", "Body", "Plan", "feedback", "", defaultCoderAgent),
		"reviewer":  buildReviewerBrief(1, "Title", "Body", "", "diff context", "", "", 1, false),
	}
	for name, brief := range briefs {
		if !strings.Contains(brief, "search_codebase") {
			t.Errorf("%s brief must mention the code-search MCP tool", name)
		}
		if !strings.Contains(brief, `tools["code-search"].search_codebase`) {
			t.Errorf("%s brief must show the Code Mode call syntax", name)
		}
		if strings.Contains(brief, `search({ namespace:`) || strings.Contains(brief, `search("search_codebase")`) {
			t.Errorf("%s brief must not hint at a bare search tool", name)
		}
		if !strings.Contains(brief, "namespace discovery via the built-in search function is allowed") {
			t.Errorf("%s brief must allow in-execute namespace discovery (ban applies only to top-level calls)", name)
		}
	}
}

// TestAgentBriefsEmptyInputsOmitBareSearch checks that briefs built from empty
// context inputs (repo, conventions, scoutContext, designPlan, coderPartial)
// stay valid and never reintroduce a bare search( hint.
func TestAgentBriefsEmptyInputsOmitBareSearch(t *testing.T) {
	briefs := map[string]string{
		"scout":     buildScoutBrief(1, "Title", "Body", "", ""),
		"architect": buildArchitectBrief(1, "Title", "Body", "", "", ""),
		"coder":     buildCoderBrief(1, "Title", "Body", "", "", "", defaultCoderAgent),
		"reviewer":  buildReviewerBrief(1, "Title", "Body", "", "", "", "", 1, false),
	}
	for name, brief := range briefs {
		if strings.TrimSpace(brief) == "" {
			t.Errorf("%s brief must not be empty", name)
			continue
		}
		if !strings.Contains(brief, `tools["code-search"].search_codebase`) {
			t.Errorf("%s brief must still show the Code Mode call syntax", name)
		}
		if strings.Contains(brief, "search(") {
			t.Errorf("%s brief must not reintroduce a bare search( hint", name)
		}
	}
	decompose := buildDecomposeBrief(1, "Title", "Body", "", "", "", "", "")
	if strings.TrimSpace(decompose) == "" {
		t.Error("decompose brief must not be empty")
	}
	if strings.Contains(decompose, "search(") || strings.Contains(decompose, "search_codebase") {
		t.Error("decompose brief must not hint at any search tool")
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

// parseAgentFrontmatter extracts the YAML frontmatter block delimited by the
// first two --- lines. It is deliberately tolerant: empty input, a missing
// trailing newline, blank lines inside the block and an unterminated block are
// all handled without panicking (an unterminated block yields ok=false).
func parseAgentFrontmatter(content string) (frontmatter string, ok bool) {
	lines := strings.Split(content, "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return "", false
	}
	for i := 1; i < len(lines); i++ {
		if strings.TrimSpace(lines[i]) == "---" {
			return strings.Join(lines[1:i], "\n"), true
		}
	}
	return "", false
}

// frontmatterDenies reports whether the frontmatter permissions block denies
// the given action (a "- action: <name>" entry followed by "effect: deny").
func frontmatterDenies(frontmatter, action string) bool {
	current := ""
	for _, line := range strings.Split(frontmatter, "\n") {
		trimmed := strings.TrimSpace(line)
		if rest, ok := strings.CutPrefix(trimmed, "- action:"); ok {
			current = strings.TrimSpace(rest)
			continue
		}
		if current == action && trimmed == "effect: deny" {
			return true
		}
	}
	return false
}

// frontmatterSteps reads the steps cap from the frontmatter.
func frontmatterSteps(frontmatter string) (int, bool) {
	for _, line := range strings.Split(frontmatter, "\n") {
		if v, ok := strings.CutPrefix(strings.TrimSpace(line), "steps:"); ok {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil {
				return 0, false
			}
			return n, true
		}
	}
	return 0, false
}

// markdownSection returns the text between header and the next "## " heading.
func markdownSection(content, header string) string {
	i := strings.Index(content, header)
	if i < 0 {
		return ""
	}
	rest := content[i+len(header):]
	if j := strings.Index(rest, "\n## "); j >= 0 {
		return rest[:j]
	}
	return rest
}

// TestReadOnlyRolesDenyBashAndCapSteps guards the five read-only roles (scout,
// architect, architect-fallback, reviewer, reviewer-fallback) against
// shell-based bypasses (issue #41: the scout edited files via sed -i / git
// checkout / redirects despite edit: deny, then looped for 10+ minutes). All
// roles must deny bash in frontmatter, cap steps, keep their existing denies
// and model, and their Tools sections must point at execute / read / glob /
// grep only — no shell command instructions.
func TestReadOnlyRolesDenyBashAndCapSteps(t *testing.T) {
	roles := []struct {
		file  string
		model string
		steps int
	}{
		{"scout.md", "llm-gateway/scout", 15},
		{"architect.md", "llm-gateway/architect", 10},
		{"architect-fallback.md", "llm-gateway/architect-fallback", 20},
		{"reviewer.md", "llm-gateway/reviewer", 20},
		{"reviewer-fallback.md", "llm-gateway/reviewer-fallback", 20},
	}
	for _, role := range roles {
		t.Run(role.file, func(t *testing.T) {
			path := filepath.Join("..", "..", "..", "deploy", "opencode", "agents", role.file)
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read %s: %v", path, err)
			}
			content := string(raw)
			fm, ok := parseAgentFrontmatter(content)
			if !ok {
				t.Fatalf("%s: no --- delimited frontmatter block found", role.file)
			}
			if !strings.Contains(fm, "model: "+role.model) {
				t.Errorf("%s frontmatter must keep model: %s", role.file, role.model)
			}
			n, ok := frontmatterSteps(fm)
			if !ok || n < 1 || n > 20 {
				t.Errorf("%s steps must be a positive integer within [1, 20], got %d (ok=%v)", role.file, n, ok)
			}
			if n != role.steps {
				t.Errorf("%s frontmatter must define steps: %d, got %d", role.file, role.steps, n)
			}
			if !frontmatterDenies(fm, "bash") {
				t.Errorf("%s frontmatter permissions must deny action: bash", role.file)
			}
			for _, action := range []string{"edit", "subagent", "webfetch", "websearch"} {
				if !frontmatterDenies(fm, action) {
					t.Errorf("%s frontmatter permissions must keep %s: deny", role.file, action)
				}
			}
			tools := markdownSection(content, "## Tools")
			if tools == "" {
				t.Fatalf("%s has no ## Tools section", role.file)
			}
			for _, banned := range []string{"shell", "`rg`", "`find`", "git log", "git show", "git diff", "go list", "go doc"} {
				if strings.Contains(tools, banned) {
					t.Errorf("%s Tools section must not instruct shell commands (found %q)", role.file, banned)
				}
			}
			for _, want := range []string{"execute", "read", "glob", "grep"} {
				if !strings.Contains(tools, want) {
					t.Errorf("%s Tools section must list %s as an exploration tool", role.file, want)
				}
			}
			if !strings.Contains(content, `tools["code-search"].search_codebase`) {
				t.Errorf("%s must keep the exact Code Mode call syntax", role.file)
			}
			if !strings.Contains(content, "never call `search(...)` directly") {
				t.Errorf("%s must keep the ban on top-level search(...) calls", role.file)
			}
		})
	}
}

// TestParseAgentFrontmatterEdgeCases covers the tolerant frontmatter parser:
// empty/unterminated input must not panic, a missing trailing newline still
// parses, and a deny sitting after the closing --- must NOT be seen as a
// frontmatter permission.
func TestParseAgentFrontmatterEdgeCases(t *testing.T) {
	for _, in := range []string{"", "\n", "---\n", "no frontmatter\n", "---\nsteps: 15"} {
		parseAgentFrontmatter(in) // must not panic
	}
	fm, ok := parseAgentFrontmatter("---\nsteps: 15\n---\nbody without trailing newline")
	if !ok || !strings.Contains(fm, "steps: 15") {
		t.Error("frontmatter must parse when the file lacks a trailing newline")
	}
	fm, ok = parseAgentFrontmatter("---\n\nsteps: 15\n\n---\nbody\n")
	if !ok || !strings.Contains(fm, "steps: 15") {
		t.Error("blank lines inside the frontmatter block must not break parsing")
	}
	if !frontmatterDenies("---\n- action: bash\n  effect: deny\n---\n", "bash") {
		t.Error("bash deny inside the frontmatter block must be detected")
	}
	fm, ok = parseAgentFrontmatter("---\npermissions:\n---\n- action: bash\n  effect: deny\n")
	if !ok {
		t.Fatal("frontmatter with empty permissions must still parse")
	}
	if frontmatterDenies(fm, "bash") {
		t.Error("bash deny after the closing --- must not count as a frontmatter permission")
	}
}
