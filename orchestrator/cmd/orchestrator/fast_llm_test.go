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
