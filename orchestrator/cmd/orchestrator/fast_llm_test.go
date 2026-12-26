package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func echoServer(t *testing.T, status int, content string) *httptest.Server {
	t.Helper()
	body := fmt.Sprintf(`{"choices":[{"message":{"content":%q}}]}`, content)
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		if status == http.StatusOK {
			_, _ = io.WriteString(w, body)
		}
	}))
}

func TestParseVerdictWithFallbackDisabledUsesLocal(t *testing.T) {
	// Gateway disabled: must behave exactly like the local parser.
	got := parseVerdictWithFallback(context.Background(), "", "Please APPROVE WITH NITS")
	if got != vApprovedNits {
		t.Fatalf("parseVerdictWithFallback(disabled) = %v, want %v", got, vApprovedNits)
	}
}

func TestParseVerdictWithFallbackUsesFastRole(t *testing.T) {
	var path string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"APPROVE"}}]}`)
	}))
	defer srv.Close()
	got := parseVerdictWithFallback(context.Background(), srv.URL, "some long reviewer comment with no clear marker")
	if got != vApproved {
		t.Fatalf("parseVerdictWithFallback = %v, want %v", got, vApproved)
	}
	if path != "/v1/chat/completions" {
		t.Fatalf("fast role path = %q, want /v1/chat/completions", path)
	}
}

func TestParseVerdictWithFallbackExplicitMarkersSkipNetwork(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"APPROVE"}}]}`)
	}))
	defer srv.Close()

	cases := []struct {
		raw  string
		want verdict
	}{
		{"REQUEST CHANGES: fix naming", vRequestChanges},
		{"APPROVE WITH NITS", vApprovedNits},
		{"APPROVE", vApproved},
		{"Please APPROVE this", vApproved},
	}
	for _, tc := range cases {
		if got := parseVerdictWithFallback(context.Background(), srv.URL, tc.raw); got != tc.want {
			t.Errorf("parseVerdictWithFallback(%q) = %v, want %v", tc.raw, got, tc.want)
		}
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("explicit markers made %d HTTP requests, want 0", got)
	}
}

func TestParseVerdictWithFallbackNormalizesExactMatch(t *testing.T) {
	cases := []struct {
		content string
		want    verdict
	}{
		{"APPROVE", vApproved},
		{" approve \n", vApproved},
		{"APPROVE WITH NITS", vApprovedNits},
		{"approve with nits", vApprovedNits},
		{"REQUEST CHANGES", vRequestChanges},
		{"MAYBE", vRequestChanges},
		{"looks fine", vRequestChanges},
		{"", vRequestChanges},
	}
	for _, tc := range cases {
		srv := echoServer(t, http.StatusOK, tc.content)
		got := parseVerdictWithFallback(context.Background(), srv.URL, "reviewer comment with no explicit verdict marker")
		srv.Close()
		if got != tc.want {
			t.Errorf("parseVerdictWithFallback(output=%q) = %v, want %v", tc.content, got, tc.want)
		}
	}
}

func TestParseVerdictWithFallbackMalformedJSON(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{not json`)
	}))
	defer srv.Close()
	got := parseVerdictWithFallback(context.Background(), srv.URL, "reviewer comment with no verdict marker")
	if got != vRequestChanges {
		t.Fatalf("parseVerdictWithFallback(malformed) = %v, want %v", got, vRequestChanges)
	}
}

func TestParseVerdictWithFallbackEmptyRawSkipsNetwork(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"APPROVE"}}]}`)
	}))
	defer srv.Close()

	for _, raw := range []string{"", "   ", "\n\t"} {
		if got := parseVerdictWithFallback(context.Background(), srv.URL, raw); got != vRequestChanges {
			t.Errorf("parseVerdictWithFallback(%q) = %v, want %v", raw, got, vRequestChanges)
		}
	}
	if got := hits.Load(); got != 0 {
		t.Fatalf("empty raw made %d HTTP requests, want 0", got)
	}
}

func TestParseVerdictWithFallbackFailureReturnsRequestChanges(t *testing.T) {
	srv := echoServer(t, http.StatusBadGateway, "")
	defer srv.Close()
	got := parseVerdictWithFallback(context.Background(), srv.URL, "ambiguous reviewer comment")
	if got != vRequestChanges {
		t.Fatalf("parseVerdictWithFallback(failure) = %v, want %v", got, vRequestChanges)
	}
}

func TestGenerateCommitMessageDisabledGeneric(t *testing.T) {
	got := generateCommitMessage(context.Background(), "", 7, "some diff")
	if got != "feat: implement #7" {
		t.Fatalf("generateCommitMessage(disabled) = %q, want %q", got, "feat: implement #7")
	}
}

func TestGenerateCommitMessageFromDiffFirstLine(t *testing.T) {
	srv := echoServer(t, http.StatusOK, "feat: add cache with ttl\n\nsecond line ignored")
	defer srv.Close()
	got := generateCommitMessage(context.Background(), srv.URL, 7, "diff body")
	if got != "feat: add cache with ttl" {
		t.Fatalf("generateCommitMessage = %q, want first line only", got)
	}
}

func TestGenerateCommitMessageAcceptsScopedSubject(t *testing.T) {
	srv := echoServer(t, http.StatusOK, "feat(gateway): clamp groq max tokens")
	defer srv.Close()
	got := generateCommitMessage(context.Background(), srv.URL, 7, "diff body")
	if got != "feat(gateway): clamp groq max tokens" {
		t.Fatalf("generateCommitMessage = %q, want scoped subject", got)
	}
}

func TestGenerateCommitMessageLengthBoundary(t *testing.T) {
	valid72 := "feat: " + strings.Repeat("a", 66)
	if len(valid72) != 72 {
		t.Fatalf("test setup: valid72 len = %d", len(valid72))
	}
	invalid73 := valid72 + "a"
	if len(invalid73) != 73 {
		t.Fatalf("test setup: invalid73 len = %d", len(invalid73))
	}

	srv := echoServer(t, http.StatusOK, valid72)
	got := generateCommitMessage(context.Background(), srv.URL, 7, "diff body")
	srv.Close()
	if got != valid72 {
		t.Fatalf("generateCommitMessage(72 chars) = %q, want accepted", got)
	}

	srv = echoServer(t, http.StatusOK, invalid73)
	got = generateCommitMessage(context.Background(), srv.URL, 7, "diff body")
	srv.Close()
	if got != "feat: implement #7" {
		t.Fatalf("generateCommitMessage(73 chars) = %q, want generic", got)
	}
}

func TestGenerateCommitMessageRejectsMalformed(t *testing.T) {
	outputs := []string{
		"",
		"   ",
		"update: something",
		"feat:no space",
		`"feat: quoted"`,
		"```feat: fenced```",
		"```\nfeat: fenced\n```",
		"feat: " + strings.Repeat("x", 68),
	}
	for _, out := range outputs {
		srv := echoServer(t, http.StatusOK, out)
		got := generateCommitMessage(context.Background(), srv.URL, 9, "diff body")
		srv.Close()
		if got != "feat: implement #9" {
			t.Errorf("generateCommitMessage(output=%q) = %q, want generic", out, got)
		}
	}
}

func TestGenerateCommitMessageFailsBackToGeneric(t *testing.T) {
	srv := echoServer(t, http.StatusBadGateway, "")
	defer srv.Close()
	got := generateCommitMessage(context.Background(), srv.URL, 9, "diff body")
	if got != "feat: implement #9" {
		t.Fatalf("generateCommitMessage(failure) = %q, want generic", got)
	}
}

func TestSummarizeDisabledReturnsEmpty(t *testing.T) {
	if got := summarizeChangeForHumans(context.Background(), "", "t", "b", "r"); got != "" {
		t.Fatalf("summarizeChangeForHumans(disabled) = %q, want empty", got)
	}
}

func TestSummarizeReturnsText(t *testing.T) {
	srv := echoServer(t, http.StatusOK, "Changed the cache layer and added ttl support.")
	defer srv.Close()
	got := summarizeChangeForHumans(context.Background(), srv.URL, "t", "b", "r")
	if !strings.Contains(got, "cache") {
		t.Fatalf("summarizeChangeForHumans = %q, want cache mention", got)
	}
}

func TestBuildPRBodyNoSummaryIsLegacyLayout(t *testing.T) {
	got := buildPRBody(1, "title", "body", "plan", "report", "review")
	if !strings.HasPrefix(got, "Closes #1\n") {
		t.Errorf("buildPRBody must start with Closes #1, got prefix %q", got[:min(len(got), 20)])
	}
	if strings.Contains(got, "A SUMMARY") {
		t.Errorf("6-arg buildPRBody must not add a summary line: %q", got)
	}
	for _, want := range []string{"title", "body", "plan", "report", "review"} {
		if !strings.Contains(got, want) {
			t.Errorf("buildPRBody missing %q", want)
		}
	}
}

func TestBuildPRBodyWithSummaryInsertsInline(t *testing.T) {
	got := buildPRBody(1, "title", "body", "plan", "report", "review", "A SUMMARY LINE")
	if !strings.Contains(got, "A SUMMARY LINE") {
		t.Fatalf("buildPRBody must include the summary inline: %q", got)
	}
	// The summary must appear before the design-plan section header (🏗️, U+1F3D7).
	summaryAt := strings.Index(got, "A SUMMARY LINE")
	deptAt := strings.Index(got, string(rune(0x1F3D7)))
	if deptAt < 0 || summaryAt < 0 || summaryAt > deptAt {
		t.Errorf("summary must appear before the design section; got=%q", got)
	}
}

// captureFastServer returns a gateway server that records the request body and
// replies with the given assistant content.
func captureFastServer(t *testing.T, content string, body *[]byte) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body != nil {
			*body, _ = io.ReadAll(r.Body)
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"content":%q}}]}`, content)
	}))
}

func TestCompactFailureLogDisabledSkipsNetwork(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	raw := strings.Repeat("noise\n", 400) // > 1200 runes
	for _, gw := range []string{"", "off", "  "} {
		if got := compactFailureLog(context.Background(), gw, raw); got != raw {
			t.Errorf("compactFailureLog(%q): got %q, want raw unchanged", gw, got)
		}
	}
	_ = srv // never dialed: disabled must mean zero HTTP calls
	if got := hits.Load(); got != 0 {
		t.Errorf("disabled gateway made %d HTTP requests, want 0", got)
	}
}

func TestCompactFailureLogShortRawSkipsNetwork(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	raw := strings.Repeat("a", 1200) // exactly at the threshold
	if got := compactFailureLog(context.Background(), srv.URL, raw); got != raw {
		t.Errorf("compactFailureLog(1200 runes): got %q, want raw unchanged", got)
	}
	if got := hits.Load(); got != 0 {
		t.Errorf("HTTP requests at exact threshold = %d, want 0", got)
	}
}

func TestCompactFailureLogCondensesLongRaw(t *testing.T) {
	srv := captureFastServer(t, "failing test: TestX at foo_test.go:12\nerror: boom", nil)
	defer srv.Close()
	raw := strings.Repeat("a", 1201) // one rune over the threshold
	got := compactFailureLog(context.Background(), srv.URL, raw)
	if !strings.Contains(got, "TestX") {
		t.Fatalf("compactFailureLog(1201 runes) = %q, want the digested log", got)
	}
}

func TestCompactFailureLogFailOpen(t *testing.T) {
	srv := echoServer(t, http.StatusBadGateway, "")
	defer srv.Close()
	raw := strings.Repeat("a", 1201)
	if got := compactFailureLog(context.Background(), srv.URL, raw); got != raw {
		t.Errorf("compactFailureLog(failure): got %q, want raw unchanged", got)
	}
}

func TestCompactFailureLogEmptyRaw(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	if got := compactFailureLog(context.Background(), srv.URL, ""); got != "" {
		t.Errorf("compactFailureLog(empty) = %q, want empty", got)
	}
	if got := hits.Load(); got != 0 {
		t.Errorf("empty raw made %d HTTP requests, want 0", got)
	}
}

func TestSummarizeStageFailureMasksSecretBeforeSend(t *testing.T) {
	var body []byte
	srv := captureFastServer(t, "Причина: агент не смог запуститься из-за ошибки сборки.", &body)
	defer srv.Close()
	secret := "s3cr3t-token"
	got := summarizeStageFailure(context.Background(), srv.URL, secret, "run agent: token "+secret+" boom")
	if got == "" {
		t.Fatal("summarizeStageFailure = empty, want the fast-role reason")
	}
	if strings.Contains(string(body), secret) {
		t.Error("raw secret left the host in the request body")
	}
	if !strings.Contains(string(body), "***") {
		t.Error("request body must carry the masked secret ***")
	}
}

func TestSummarizeStageFailureEmptyInputs(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	if got := summarizeStageFailure(context.Background(), "", "tok", "boom"); got != "" {
		t.Errorf("summarizeStageFailure(disabled) = %q, want empty", got)
	}
	if got := summarizeStageFailure(context.Background(), srv.URL, "tok", ""); got != "" {
		t.Errorf("summarizeStageFailure(empty errText) = %q, want empty", got)
	}
	if got := summarizeStageFailure(context.Background(), srv.URL, "tok", "   \n"); got != "" {
		t.Errorf("summarizeStageFailure(blank errText) = %q, want empty", got)
	}
	if got := hits.Load(); got != 0 {
		t.Errorf("empty/disabled inputs made %d HTTP requests, want 0", got)
	}
}

func TestSummarizeStageFailureFailsOpen(t *testing.T) {
	srv := echoServer(t, http.StatusBadGateway, "")
	defer srv.Close()
	if got := summarizeStageFailure(context.Background(), srv.URL, "", "boom"); got != "" {
		t.Errorf("summarizeStageFailure(failure) = %q, want empty", got)
	}
}

func TestCondenseHumanFeedbackBoundary(t *testing.T) {
	srv := captureFastServer(t, "1. исправь foo.go:12", nil)
	defer srv.Close()
	exact := strings.Repeat("ф", maxFeedbackRunes/2) // exactly 3000 runes
	if got := condenseHumanFeedback(context.Background(), srv.URL, exact); got != exact {
		t.Errorf("condenseHumanFeedback(exact 3000 runes): got %q, want unchanged", got)
	}
	long := strings.Repeat("ф", maxFeedbackRunes/2+1) // 3001 runes
	got := condenseHumanFeedback(context.Background(), srv.URL, long)
	if !strings.Contains(got, "foo.go:12") {
		t.Errorf("condenseHumanFeedback(3001 runes) = %q, want the condensed list", got)
	}
}

func TestCondenseHumanFeedbackDisabledSkipsNetwork(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()
	long := strings.Repeat("ф", maxFeedbackRunes)
	for _, gw := range []string{"", "off"} {
		if got := condenseHumanFeedback(context.Background(), gw, long); got != long {
			t.Errorf("condenseHumanFeedback(%q): got %q, want unchanged", gw, got)
		}
	}
	_ = srv // never dialed: disabled must mean zero HTTP calls
	if got := hits.Load(); got != 0 {
		t.Errorf("disabled gateway made %d HTTP requests, want 0", got)
	}
}

func TestSummarizeChangeForHumansIncludesReviewerOutput(t *testing.T) {
	var body []byte
	srv := captureFastServer(t, "- изменён кэш\n- проверь foo.go:12", &body)
	defer srv.Close()
	got := summarizeChangeForHumans(context.Background(), srv.URL, "t", "b", "r", "nit: rename x in foo.go:12")
	if !strings.Contains(got, "изменён кэш") {
		t.Errorf("summarizeChangeForHumans = %q, want the summary", got)
	}
	if !strings.Contains(string(body), "rename x in foo.go:12") {
		t.Error("request body must carry the reviewer output when passed")
	}
	// Variadic call without reviewer output: no reviewer section in the prompt.
	body = nil
	if got := summarizeChangeForHumans(context.Background(), srv.URL, "t", "b", "r"); got == "" {
		t.Error("summarizeChangeForHumans without reviewerOutput must still summarize")
	}
	if strings.Contains(string(body), "Reviewer output") {
		t.Error("prompt must not carry a reviewer section when reviewerOutput is absent")
	}
}

func TestBuildPRBodyCollapsibleSections(t *testing.T) {
	got := buildPRBody(1, "title", "body", "plan", "report", "review")
	if !strings.Contains(got, "<details>") || !strings.Contains(got, "</details>") {
		t.Errorf("buildPRBody must wrap agent sections in <details>...</details>: %q", got)
	}
	if !strings.Contains(got, "<summary>Развернуть полный отчёт</summary>") {
		t.Errorf("buildPRBody must carry a <summary> line: %q", got)
	}
	// Each agentPRSectionHeaders heading must stay verbatim on its own line so
	// buildUpstreamPRBody keeps stripping the sections.
	for _, h := range agentPRSectionHeaders {
		if !strings.Contains(got, "\n"+h+"\n") {
			t.Errorf("buildPRBody must keep heading %q on its own line: %q", h, got)
		}
	}
	// The inline summary stays immediately before the first collapsible section.
	got2 := buildPRBody(1, "title", "body", "plan", "report", "review", "SUM")
	if at, d := strings.Index(got2, "SUM"), strings.Index(got2, "<details>"); at < 0 || d < 0 || at > d {
		t.Errorf("summary must precede the first <details>: %q", got2)
	}
}
