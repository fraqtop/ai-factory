package main

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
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
	srv := echoServer(t, http.StatusOK, "APPROVE")
	defer srv.Close()
	got := parseVerdictWithFallback(context.Background(), srv.URL, "some long reviewer comment mentioning approve")
	if got != vApproved {
		t.Fatalf("parseVerdictWithFallback = %v, want %v", got, vApproved)
	}
}

func TestParseVerdictWithFallbackFailsBackLocally(t *testing.T) {
	// Fast role returns an error: the verdict must fall back to the local parse
	// of the raw reviewer output, which here clearly requests changes.
	srv := echoServer(t, http.StatusBadGateway, "")
	defer srv.Close()
	got := parseVerdictWithFallback(context.Background(), srv.URL, "REQUEST CHANGES the naming")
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
