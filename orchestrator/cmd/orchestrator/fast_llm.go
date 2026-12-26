package main

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"ai-factory/internal/fastllm"
)

var commitSubjectRe = regexp.MustCompile(`^(feat|fix|refactor|test|docs|chore|perf)(\([a-z0-9_.-]+\))?: .+$`)

// Fast-LLM integration for the cloud-only "fast" role (Groq + gemini-3-5-flash-
// lite). Everything here is best-effort and fail-open: on any failure the helper
// returns ok=false / a blank / the generic fallback, so an unavailable gateway
// never changes the pipeline's behaviour beyond falling back to the pre-existing
// local logic.

const (
	verdictSystemPrompt = "You classify a code reviewer's verdict. Reply with exactly one of: APPROVE, APPROVE WITH NITS, REQUEST CHANGES. No explanation."
	summarySystemPrompt = "You write a concise, plain-text, one-paragraph summary of a code change for a human scanning a pull request. No headers, no markup, 2-4 sentences."
	commitSystemPrompt  = "You write a concise conventional-commit style subject line of at most 70 characters describing the change below. Reply with only the commit message, no quotes."
)

// callFastLLM is the orchestrator's single funnel to the shared fast-LLM helper.
// It binds the gateway URL from config so the fail-open policy and the cloud-only
// "fast" role live in exactly one place. On any failure it returns
// (fastllm.DeterministicDefault, false); callers pick the local fallback.
func callFastLLM(ctx context.Context, gatewayURL, system, prompt string) (string, bool) {
	return fastllm.Call(ctx, gatewayURL, system, prompt)
}

// parseVerdictWithFallback normalizes the reviewer's free-form output to a
// verdict using the cloud fast role, and falls back to the local keyword parser
// when the gateway is unavailable or the call fails. The fallback is the
// pre-existing behaviour, so an unavailable gateway never changes the outcome.
func parseVerdictWithFallback(ctx context.Context, gatewayURL, raw string) verdict {
	upper := strings.ToUpper(raw)
	switch {
	case strings.Contains(upper, "REQUEST CHANGES"):
		return vRequestChanges
	case strings.Contains(upper, "APPROVE WITH NITS"):
		return vApprovedNits
	case strings.Contains(upper, "APPROVE"):
		return vApproved
	}
	if strings.TrimSpace(raw) == "" {
		return vRequestChanges
	}
	out, ok := callFastLLM(ctx, gatewayURL, verdictSystemPrompt, raw)
	if !ok {
		return vRequestChanges
	}
	switch strings.ToUpper(strings.TrimSpace(out)) {
	case "APPROVE":
		return vApproved
	case "APPROVE WITH NITS":
		return vApprovedNits
	default:
		return vRequestChanges
	}
}

// summarizeChangeForHumans asks the fast role for a short human-readable summary
// of the change. It is best-effort: on any failure it returns "" so the PR body
// falls back to its pre-existing layout without a summary line.
func summarizeChangeForHumans(ctx context.Context, gatewayURL, title, body, coderReport string) string {
	if gatewayURL == "" {
		return ""
	}
	prompt := fmt.Sprintf(
		"Issue title: %s\n\nIssue description:\n%s\n\nCoder implementation report:\n%s\n\nSummarize what was changed and why for a human.",
		title, body, coderReport)
	out, ok := callFastLLM(ctx, gatewayURL, summarySystemPrompt, prompt)
	if !ok {
		return ""
	}
	return strings.TrimSpace(out)
}

// generateCommitMessage asks the fast role for a commit subject from the staged
// diff. On any failure it returns the generic "feat: implement #N" so the coder
// commit always succeeds.
func generateCommitMessage(ctx context.Context, gatewayURL string, index int64, diff string) string {
	generic := fmt.Sprintf("feat: implement #%d", index)
	if gatewayURL == "" {
		return generic
	}
	prompt := "Write a conventional-commit subject line (<=70 chars, no quotes, optional feat/fix/chore prefix) for this diff:\n\n" + strings.TrimSpace(diff)
	out, ok := callFastLLM(ctx, gatewayURL, commitSystemPrompt, prompt)
	if !ok {
		return generic
	}
	msg := strings.TrimSpace(out)
	if msg == "" {
		return generic
	}
	// Keep only the first line: a commit subject is one line.
	if i := strings.IndexByte(msg, '\n'); i >= 0 {
		msg = strings.TrimSpace(msg[:i])
	}
	if msg == "" || len(msg) > 72 || !commitSubjectRe.MatchString(msg) {
		return generic
	}
	return msg
}
