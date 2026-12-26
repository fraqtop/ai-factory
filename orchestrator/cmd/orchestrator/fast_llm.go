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
	summarySystemPrompt = "You write a concise summary of a code change for a human scanning a pull request. Reply in Russian with 3-5 short bullet points (each on its own line starting with «- ») covering: what changed, the verification/review status (including any remaining reviewer nits), and what a human reviewer should check. Keep code, file paths, identifiers and commands verbatim. No headers, no code fences, no preamble."
	commitSystemPrompt  = "You write a concise conventional-commit style subject line of at most 70 characters describing the change below. Reply with only the commit message, no quotes."
	// compactFailureSystemPrompt digests long CI / fast-gate failure logs so the
	// coder feedback surfaces failing tests instead of build noise.
	compactFailureSystemPrompt = "You condense a CI or linter failure log. Reply with 5-10 concise plain-text lines that preserve every failing test name, every file:line reference and every error message verbatim, dropping repetitive build chatter. No markdown, no commentary."
	// stageFailureSystemPrompt turns a stage error into 1-2 short Russian
	// sentences for the issue comment.
	stageFailureSystemPrompt = "You explain why a code-pipeline stage failed. Reply with 1-2 short plain Russian sentences naming the concrete failure cause. No stack dumps, no secrets, no markdown."
	// condenseFeedbackSystemPrompt merges long human review discussions into a
	// compact numbered edit list for the coder.
	condenseFeedbackSystemPrompt = "You condense human code-review feedback. Reply with a compact numbered list of concrete edit requests, merging repeated discussion threads into single items. Preserve every file path and line reference verbatim. No commentary."
)

// failureLogCompactThreshold is the rune length above which a CI / fast-gate
// failure log is worth condensing through the fast role; shorter logs are
// already small enough to embed verbatim.
const failureLogCompactThreshold = 1200

// fastGatewayDisabled reports whether the cloud fast role is unavailable: an
// empty or "off" gateway URL. Helpers use it to skip the network entirely —
// disabled must mean zero HTTP calls, matching fastllm's own disable rules.
func fastGatewayDisabled(gatewayURL string) bool {
	s := strings.TrimSpace(gatewayURL)
	return s == "" || strings.EqualFold(s, "off")
}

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

// hasExplicitVerdict reports whether the reviewer's output carries an explicit
// verdict marker (REQUEST CHANGES / APPROVE WITH NITS / APPROVE, case-
// insensitive). Output without one is a step-limit cutoff fragment: the local
// keyword parser would silently read it as REQUEST CHANGES, so processIssue
// re-runs the reviewer once instead of sending the fragment to the coder.
func hasExplicitVerdict(out string) bool {
	upper := strings.ToUpper(out)
	return strings.Contains(upper, "REQUEST CHANGES") ||
		strings.Contains(upper, "APPROVE WITH NITS") ||
		strings.Contains(upper, "APPROVE")
}

// reviewerVerdictRetryNote is appended to the reviewer brief on the single
// retry after an output without an explicit verdict marker: it forbids tool
// calls and demands a final Verdict: line judged from the diff already embedded
// in the brief.
const reviewerVerdictRetryNote = "\n\nYour previous response did not contain an explicit verdict line. Do NOT call any tools — judge from the diff already embedded above and end your response with exactly one final line: `Verdict: APPROVE`, `Verdict: APPROVE WITH NITS` or `Verdict: REQUEST CHANGES`."

// summarizeChangeForHumans asks the fast role for a short Russian bullet summary
// of the change for a human scanning the PR, optionally incorporating the
// reviewer's remaining nits. It is best-effort: on any failure or a disabled
// gateway it returns "" so the PR body falls back to its pre-summary layout.
func summarizeChangeForHumans(ctx context.Context, gatewayURL, title, body, coderReport string, reviewerOutput ...string) string {
	if fastGatewayDisabled(gatewayURL) {
		return ""
	}
	prompt := fmt.Sprintf(
		"Issue title: %s\n\nIssue description:\n%s\n\nCoder implementation report:\n%s",
		title, body, coderReport)
	if len(reviewerOutput) > 0 && strings.TrimSpace(reviewerOutput[0]) != "" {
		prompt += "\n\nReviewer output:\n" + reviewerOutput[0]
	}
	prompt += "\n\nSummarize what was changed and why for a human reviewer."
	out, ok := callFastLLM(ctx, gatewayURL, summarySystemPrompt, prompt)
	if !ok {
		return ""
	}
	return strings.TrimSpace(out)
}

// compactFailureLog condenses a long CI / fast-gate failure log through the fast
// role so failing tests, file:line references and error messages stay visible
// instead of being buried under build noise. Logs of at most
// failureLogCompactThreshold runes pass through untouched with zero HTTP calls;
// on any failure or a blank reply the raw log is returned unchanged (fail-open).
func compactFailureLog(ctx context.Context, gatewayURL, rawLog string) string {
	if fastGatewayDisabled(gatewayURL) || len([]rune(rawLog)) <= failureLogCompactThreshold {
		return rawLog
	}
	out, ok := callFastLLM(ctx, gatewayURL, compactFailureSystemPrompt, rawLog)
	if !ok {
		return rawLog
	}
	if out = strings.TrimSpace(out); out == "" {
		return rawLog
	}
	return out
}

// summarizeStageFailure asks the fast role for 1-2 short Russian sentences naming
// the concrete cause of a stage failure, for the issue comment. The secret is
// masked BEFORE any truncation or network call so tokens never leave the host.
// Returns "" on a disabled gateway, empty input, any failure or a blank reply.
func summarizeStageFailure(ctx context.Context, gatewayURL, secret, errText string) string {
	if fastGatewayDisabled(gatewayURL) {
		return ""
	}
	errText = strings.TrimSpace(errText)
	if errText == "" {
		return ""
	}
	masked := maskSecret(errText, secret)
	out, ok := callFastLLM(ctx, gatewayURL, stageFailureSystemPrompt, masked)
	if !ok {
		return ""
	}
	return strings.TrimSpace(out)
}

// condenseHumanFeedback merges a long human review thread into a compact
// numbered list of concrete edits through the fast role, so later comments
// survive the maxFeedbackRunes/2 ceiling in composeCoderFeedback. Feedback of
// at most maxFeedbackRunes/2 runes passes through untouched with zero HTTP
// calls; on any failure or a blank reply the input is returned unchanged
// (fail-open) and composeCoderFeedback still enforces the hard ceiling.
func condenseHumanFeedback(ctx context.Context, gatewayURL, humanFeedback string) string {
	if fastGatewayDisabled(gatewayURL) || len([]rune(humanFeedback)) <= maxFeedbackRunes/2 {
		return humanFeedback
	}
	out, ok := callFastLLM(ctx, gatewayURL, condenseFeedbackSystemPrompt, humanFeedback)
	if !ok {
		return humanFeedback
	}
	if out = strings.TrimSpace(out); out == "" {
		return humanFeedback
	}
	return out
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
