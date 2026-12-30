// Package fastllm is a stdlib-only HTTP helper that calls the gateway's cloud-
// only "fast" role (Groq + gemini-3-5-flash-lite, no local RTX/OMLX targets) for
// cheap, low-latency, deterministic tasks: summaries, verdict normalization,
// search-query expansion and commit messages.
//
// It is fail-open: any failure — a blank gateway URL, network error, timeout,
// non-2xx status, empty body, malformed JSON or empty content — returns
// DeterministicDefault with ok=false, so callers may fall back to local logic.
// It never panics and never touches the local nodes.
package fastllm

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"strings"
	"time"
)

// Timeout bounds a single request end-to-end. It is a var so tests can shrink
// it; production uses the 8-second deadline.
var Timeout = 8 * time.Second

const (
	// MaxRequestBodyBytes caps the JSON request body so Groq's ~34000-byte
	// prompt+completion limit is never hit. It guards only the outgoing
	// request; responses get their own, larger cap (maxResponseBodyBytes).
	MaxRequestBodyBytes = 34000

	// maxResponseBodyBytes caps the JSON response body read from the gateway.
	// It is separate from MaxRequestBodyBytes so a legitimate large answer is
	// not truncated by the request-side guard.
	maxResponseBodyBytes = 128 << 10

	// Temperature is pinned low for cheap, deterministic tasks.
	Temperature = 0.1

	// DefaultSystem is used when the caller passes a blank system prompt.
	DefaultSystem = "You are a fast, cheap assistant in a code factory. Reply concisely and exactly as asked, with no preamble."

	// DeterministicDefault is returned (with ok=false) on any failure so callers
	// always receive a usable, non-empty string.
	DeterministicDefault = "OK"

	// searchSystemPrompt guides search-query expansion.
	searchSystemPrompt = "You expand a short user query into concise English search terms for finding relevant source code. Factual only, no prose, no trailing punctuation."

	// maxInputRunes caps each message content before marshalling so the JSON body
	// stays well under MaxRequestBodyBytes even after JSON escaping.
	maxInputRunes = 6000
)

// fastTransport is shared across calls so each request reuses pooled
// connections instead of allocating a fresh transport (and leaking idle ones).
var fastTransport = func() *http.Transport {
	if t, ok := http.DefaultTransport.(*http.Transport); ok {
		return t.Clone()
	}
	return &http.Transport{}
}()

// chatCompletionsURL turns a gateway base URL into the chat-completions
// endpoint. A blank or "off" value disables the helper (returns "").
func chatCompletionsURL(raw string) string {
	s := strings.TrimSpace(raw)
	for {
		trimmed := strings.TrimSpace(strings.TrimRight(s, "/"))
		if trimmed == s {
			break
		}
		s = trimmed
	}
	if s == "" || strings.EqualFold(s, "off") {
		return ""
	}
	switch {
	case strings.HasSuffix(s, "/chat/completions"):
		return s
	case strings.HasSuffix(s, "/v1"):
		return s + "/chat/completions"
	default:
		return s + "/v1/chat/completions"
	}
}

// Call sends a chat-completions request to the gateway at gatewayURL using the
// cloud-only "fast" role. system and prompt become the system and user
// messages. It returns the assistant text and ok=true on success. On any
// failure it returns (DeterministicDefault, false) — it never panics and never
// touches the local nodes.
//
// A blank gatewayURL disables the call outright (returns the default): the
// caller is never asked to touch the network when the gateway is unavailable.
func Call(ctx context.Context, gatewayURL, system, prompt string) (text string, ok bool) {
	endpoint := chatCompletionsURL(gatewayURL)
	if endpoint == "" {
		return DeterministicDefault, false
	}
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()

	sys := strings.TrimSpace(system)
	if sys == "" {
		sys = DefaultSystem
	}

	messages := []map[string]string{{"role": "system", "content": sys}}
	messages = append(messages, map[string]string{"role": "user", "content": truncateRunes(prompt, maxInputRunes)})

	body, err := json.Marshal(struct {
		Model       string              `json:"model"`
		Temperature float64             `json:"temperature"`
		Messages    []map[string]string `json:"messages"`
	}{
		Model:       "fast",
		Temperature: Temperature,
		Messages:    messages,
	})
	if err != nil {
		return DeterministicDefault, false
	}
	// Hard guard: even after the rune cap, escaping could push the body over the
	// upstream limit — give up rather than trip an HTTP 413 and cooldown a target.
	if len(body) > MaxRequestBodyBytes {
		return DeterministicDefault, false
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return DeterministicDefault, false
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := (&http.Client{Timeout: Timeout, Transport: fastTransport}).Do(req)
	if err != nil {
		return DeterministicDefault, false
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return DeterministicDefault, false
	}

	var out struct {
		Choices []struct {
			Message struct {
				Content string `json:"content"`
			} `json:"message"`
			Delta struct {
				Content string `json:"content"`
			} `json:"delta"`
		} `json:"choices"`
	}
	if err := json.UnmarshalRead(io.LimitReader(resp.Body, maxResponseBodyBytes), &out); err != nil {
		return DeterministicDefault, false
	}

	var b strings.Builder
	for _, c := range out.Choices {
		content := strings.TrimSpace(c.Message.Content)
		if content == "" {
			content = strings.TrimSpace(c.Delta.Content)
		}
		if content != "" {
			b.WriteString(content)
			b.WriteByte('\n')
		}
	}
	result := strings.TrimSpace(b.String())
	if result == "" {
		return DeterministicDefault, false
	}
	return result, true
}

// ExpandQuery returns an expanded version of query for code search, using the
// cloud fast role. On any failure — or when gatewayURL is empty — it returns
// query unchanged, so search degrades gracefully to the original terms.
func ExpandQuery(ctx context.Context, gatewayURL, query string) string {
	if strings.TrimSpace(query) == "" {
		return query
	}
	out, ok := Call(ctx, gatewayURL, searchSystemPrompt,
		"Expand into concise code-search keywords (comma-separated):\n"+query)
	if !ok || strings.TrimSpace(out) == "" {
		return query
	}
	return strings.TrimSpace(out)
}

func truncateRunes(s string, n int) string {
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return strings.TrimRight(string(r[:n]), " \t\n")
}
