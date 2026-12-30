package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

func newTestGateway(t *testing.T, cfg Config) *gateway {
	t.Helper()
	// Тесты по умолчанию не ждут паузы между облачными запросами; тестам,
	// которым нужна пауза, выставлять CloudMinIntervalMs/MinIntervalMs явно.
	if cfg.CloudMinIntervalMs == 0 {
		cfg.CloudMinIntervalMs = -1
	}
	applyDefaults(&cfg)
	if err := resolveRoles(&cfg); err != nil {
		t.Fatalf("resolveRoles: %v", err)
	}
	gw, err := newGateway(cfg)
	if err != nil {
		t.Fatalf("newGateway: %v", err)
	}
	return gw
}

// echoUpstream — фейковый апстрим, который отвечает эхом полученной модели.
func echoUpstream(t *testing.T, model string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"model":%q,"path":%q}`, body["model"], r.URL.Path)
	}))
}

func TestHealthz(t *testing.T) {
	gw := newTestGateway(t, Config{})
	srv := httptest.NewServer(gw)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/healthz")
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "ok\n" {
		t.Fatalf("healthz: status=%d body=%q", resp.StatusCode, body)
	}
}

func TestUpstreamURLJoin(t *testing.T) {
	tests := []struct{ base, path, want string }{
		{"http://h/v1", "/v1/chat/completions", "http://h/v1/chat/completions"},
		{"http://h/v1/", "/v1/chat/completions", "http://h/v1/chat/completions"},
		// База с суффиксом /openai (Gemini OpenAI-compat): /v1 из пути убирается.
		{"http://h/openai", "/v1/chat/completions", "http://h/openai/chat/completions"},
		{"http://h/openai/v1", "/v1/chat/completions", "http://h/openai/v1/chat/completions"},
		{"http://h", "/v1/models", "http://h/v1/models"},
		// Версионная база (z.ai .../paas/v4): /v1 из пути убирается.
		{"https://api.z.ai/api/paas/v4", "/v1/chat/completions", "https://api.z.ai/api/paas/v4/chat/completions"},
		{"http://h/v2", "/v1/models", "http://h/v2/models"},
		// Префикс /v1 не отрезаем, если это не ровно /v1 или /v1/...
		{"http://h/openai", "/v1beta/foo", "http://h/openai/v1beta/foo"},
	}
	for _, tt := range tests {
		if got := upstreamURL(tt.base, tt.path); got != tt.want {
			t.Errorf("upstreamURL(%q, %q) = %q, want %q", tt.base, tt.path, got, tt.want)
		}
	}
}

func TestParseRetryAfter(t *testing.T) {
	if d, ok := parseRetryAfter("120"); !ok || d != 120*time.Second {
		t.Errorf("numeric: got %v %v", d, ok)
	}
	date := time.Now().Add(90 * time.Second).UTC().Format(http.TimeFormat)
	if d, ok := parseRetryAfter(date); !ok || d < 60*time.Second || d > 90*time.Second {
		t.Errorf("http-date: got %v %v", d, ok)
	}
	if _, ok := parseRetryAfter("garbage"); ok {
		t.Errorf("garbage should not parse")
	}
	if _, ok := parseRetryAfter(""); ok {
		t.Errorf("empty should not parse")
	}
}

func TestModelSubstitution(t *testing.T) {
	up := echoUpstream(t, "")
	defer up.Close()

	cfg := Config{
		Roles: map[string][]Target{
			"coder": {{Name: "t1", BaseURL: up.URL, Model: "real-model"}},
		},
	}
	gw := newTestGateway(t, cfg)
	srv := httptest.NewServer(gw)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"coder","messages":[]}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	var out map[string]any
	json.Unmarshal(body, &out)
	if out["model"] != "real-model" {
		t.Errorf("upstream got model %v, want real-model (body=%s)", out["model"], body)
	}
	if got := resp.Header.Get("X-Gateway-Model"); got != "real-model" {
		t.Errorf("X-Gateway-Model = %q", got)
	}
	if got := resp.Header.Get("X-Gateway-Upstream"); got != "t1" {
		t.Errorf("X-Gateway-Upstream = %q", got)
	}
}

func TestStripExtraContentForNonGemini(t *testing.T) {
	body := []byte(`{"model":"coder","messages":[` +
		`{"role":"user","content":"hi","reasoning_content":"old-user-thought","reasoning":"old-user"},` +
		`{"role":"assistant","content":"ok","reasoning_content":"thought","reasoning":"why","extra_content":{"google":{"thought_signature":"sig"}},"tool_calls":[{"id":"tc1","type":"function","function":{"name":"f","arguments":"{}"}}]}` +
		`]}`)

	// Не-Gemini цель: extra_content, reasoning_content и reasoning вырезаны,
	// остальные поля сохранены.
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		w.Write(b)
	}))
	defer up.Close()

	gw := newTestGateway(t, Config{Roles: map[string][]Target{"coder": {{Name: "groq", BaseURL: up.URL}}}})
	srv := httptest.NewServer(gw)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", bytes.NewReader(body))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(resp.Body)

	var out struct {
		Messages []map[string]json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(respBody, &out); err != nil {
		t.Fatalf("decode upstream body: %v (body=%s)", err, respBody)
	}
	if len(out.Messages) != 2 {
		t.Fatalf("messages count = %d, want 2", len(out.Messages))
	}
	for i, msg := range out.Messages {
		for _, key := range []string{"extra_content", "reasoning_content", "reasoning"} {
			if _, ok := msg[key]; ok {
				t.Errorf("message %d: %s must be removed for non-Gemini targets", i, key)
			}
		}
	}
	if string(out.Messages[0]["role"]) != `"user"` || string(out.Messages[0]["content"]) != `"hi"` {
		t.Errorf("message 0: role/content must be preserved (body=%s)", respBody)
	}
	if _, ok := out.Messages[1]["tool_calls"]; !ok {
		t.Error("message 1: tool_calls must be preserved")
	}

	// Gemini-цель: extra_content сохраняется без изменений, а reasoning_content
	// и reasoning вырезаются при substitute=true.
	gemini := Target{Name: "gemini", BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", Model: "gemini-4-hydrogen"}
	outBody, sent := prepareBody(body, "coder", gemini, true)
	var geminiOut struct {
		Messages []map[string]json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(outBody, &geminiOut); err != nil {
		t.Fatalf("decode Gemini body: %v (body=%s)", err, outBody)
	}
	if len(geminiOut.Messages) != 2 {
		t.Fatalf("Gemini messages count = %d, want 2", len(geminiOut.Messages))
	}
	if _, ok := geminiOut.Messages[1]["extra_content"]; !ok {
		t.Error("Gemini target: extra_content must be preserved")
	}
	for i, msg := range geminiOut.Messages {
		for _, key := range []string{"reasoning_content", "reasoning"} {
			if _, ok := msg[key]; ok {
				t.Errorf("Gemini message %d: %s must be removed when substitute=true", i, key)
			}
		}
	}
	if sent != "gemini-4-hydrogen" {
		t.Errorf("sent model = %q, want gemini-4-hydrogen", sent)
	}

	// Откат на цель с base_url (substitute=false): очистка extra_content и
	// reasoning-полей применяется независимо от substitute.
	outBody2, _ := prepareBody(body, "coder", Target{Name: "groq", BaseURL: up.URL}, false)
	if bytes.Contains(outBody2, []byte("extra_content")) {
		t.Error("non-Gemini target with substitute=false: extra_content must be removed")
	}
	if bytes.Contains(outBody2, []byte(`"reasoning_content"`)) || bytes.Contains(outBody2, []byte(`"reasoning"`)) {
		t.Error("non-Gemini target with substitute=false: reasoning fields must be removed")
	}

	// Цель без base_url и substitute=false: reasoning-поля сохраняются.
	outBody3, _ := prepareBody(body, "coder", Target{Name: "bare", BaseURL: ""}, false)
	if !bytes.Contains(outBody3, []byte(`"reasoning_content"`)) || !bytes.Contains(outBody3, []byte(`"reasoning"`)) {
		t.Error("target without base_url and substitute=false: reasoning fields must be preserved")
	}
}

func TestEnsureGeminiThoughtSignatures(t *testing.T) {
	body := []byte(`{"model":"coder","messages":[` +
		`{"role":"user","content":"hi"},` +
		`{"role":"assistant","content":"ok","extra_content":{"google":{"thought_signature":"msg-sig"}},"tool_calls":[` +
		`{"id":"tc1","type":"function","function":{"name":"f","arguments":"{}"}},` +
		`{"id":"tc2","type":"function","function":{"name":"g","arguments":"{}"},"extra_content":{"google":{"thought_signature":"real-sig"}}}` +
		`]}` +
		`]}`)
	gemini := Target{Name: "gemini", BaseURL: "https://generativelanguage.googleapis.com/v1beta/openai", Model: "gemini-4-hydrogen"}

	for _, substitute := range []bool{false, true} {
		outBody, _ := prepareBody(body, "coder", gemini, substitute)
		var out struct {
			Messages []map[string]json.RawMessage `json:"messages"`
		}
		if err := json.Unmarshal(outBody, &out); err != nil {
			t.Fatalf("substitute=%v: decode Gemini body: %v (body=%s)", substitute, err, outBody)
		}
		if len(out.Messages) != 2 {
			t.Fatalf("substitute=%v: messages count = %d, want 2", substitute, len(out.Messages))
		}
		// Обычное сообщение без tool_calls не меняется.
		if got := string(out.Messages[0]["content"]); got != `"hi"` {
			t.Errorf("substitute=%v: message 0 content = %s, want \"hi\"", substitute, got)
		}
		if _, ok := out.Messages[0]["extra_content"]; ok {
			t.Errorf("substitute=%v: message 0 extra_content must not be added", substitute)
		}
		var calls []struct {
			ID           string          `json:"id"`
			Function     json.RawMessage `json:"function"`
			ExtraContent struct {
				Google struct {
					ThoughtSignature string `json:"thought_signature"`
				} `json:"google"`
			} `json:"extra_content"`
		}
		if err := json.Unmarshal(out.Messages[1]["tool_calls"], &calls); err != nil {
			t.Fatalf("substitute=%v: decode tool_calls: %v", substitute, err)
		}
		if len(calls) != 2 {
			t.Fatalf("substitute=%v: tool_calls count = %d, want 2", substitute, len(calls))
		}
		// Вызов без extra_content получает заглушку thought_signature.
		if calls[0].ID != "tc1" || string(calls[0].Function) != `{"name":"f","arguments":"{}"}` {
			t.Errorf("substitute=%v: first tool_call fields changed: id=%q function=%s", substitute, calls[0].ID, calls[0].Function)
		}
		if calls[0].ExtraContent.Google.ThoughtSignature != geminiSkipThoughtSignature {
			t.Errorf("substitute=%v: first tool_call thought_signature = %q, want %q", substitute, calls[0].ExtraContent.Google.ThoughtSignature, geminiSkipThoughtSignature)
		}
		// Реальная подпись Gemini сохраняется без изменений.
		if calls[1].ExtraContent.Google.ThoughtSignature != "real-sig" {
			t.Errorf("substitute=%v: second tool_call thought_signature = %q, want real-sig", substitute, calls[1].ExtraContent.Google.ThoughtSignature)
		}
	}

	// Не-Gemini цель по-прежнему вырезает extra_content.
	nonGemini := Target{Name: "groq", BaseURL: "https://api.groq.com/openai/v1"}
	outBody, _ := prepareBody(body, "coder", nonGemini, false)
	var out struct {
		Messages []map[string]json.RawMessage `json:"messages"`
	}
	if err := json.Unmarshal(outBody, &out); err != nil {
		t.Fatalf("decode non-Gemini body: %v (body=%s)", err, outBody)
	}
	if _, ok := out.Messages[1]["extra_content"]; ok {
		t.Error("non-Gemini target: message extra_content must be removed")
	}
	if bytes.Contains(outBody, []byte("skip_thought_signature_validator")) {
		t.Error("non-Gemini target: thought_signature stub must not be added")
	}
}

func TestClampMaxTokens(t *testing.T) {
	tests := []struct {
		name   string
		body   string
		capVal int
		want   map[string]int // ожидаемые числовые значения после clamp; nil — изменений нет
	}{
		{name: "cap_zero_noop", body: `{"max_completion_tokens":32768,"max_tokens":16385}`, capVal: 0},
		{name: "cap_negative_noop", body: `{"max_completion_tokens":32768,"max_tokens":16385}`, capVal: -1},
		{name: "below_cap_unchanged", body: `{"max_completion_tokens":1024,"max_tokens":1024}`, capVal: 16384},
		{name: "equal_cap_unchanged", body: `{"max_completion_tokens":16384,"max_tokens":16384}`, capVal: 16384},
		{name: "above_cap_clamped", body: `{"max_completion_tokens":16385,"max_tokens":32768}`, capVal: 16384, want: map[string]int{"max_completion_tokens": 16384, "max_tokens": 16384}},
		{name: "malformed_types_ignored", body: `{"max_completion_tokens":"16384","max_tokens":true,"extra":null}`, capVal: 16384},
		{name: "missing_keys_noop", body: `{"messages":[{"role":"user"}]}`, capVal: 16384},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var m map[string]json.RawMessage
			if err := json.Unmarshal([]byte(tt.body), &m); err != nil {
				t.Fatalf("unmarshal body: %v", err)
			}
			changed := clampMaxTokens(m, tt.capVal)
			if tt.want == nil {
				if changed {
					t.Error("clampMaxTokens reported a change, want none")
				}
				return
			}
			if !changed {
				t.Fatalf("clampMaxTokens reported no change, want clamped values %v", tt.want)
			}
			for key, wantVal := range tt.want {
				var got int
				if err := json.Unmarshal(m[key], &got); err != nil {
					t.Errorf("%s: unmarshal clamped value: %v", key, err)
					continue
				}
				if got != wantVal {
					t.Errorf("%s = %d, want %d", key, got, wantVal)
				}
			}
		})
	}
}

func TestPrepareBodyClampsMaxTokens(t *testing.T) {
	body := []byte(`{"model":"x","max_completion_tokens":32768,"max_tokens":16385}`)
	local := Target{BaseURL: "http://local/v1"}

	// Без cap тело проходит без перекодировки.
	out, _ := prepareBody(body, "x", local, false)
	if !bytes.Equal(out, body) {
		t.Errorf("no cap: body changed: %s", out)
	}

	// С cap оба поля урезаются до потолка.
	out, _ = prepareBody(body, "x", Target{BaseURL: "http://local/v1", MaxCompletionTokensCap: 16384}, false)
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatalf("unmarshal clamped body: %v (body=%s)", err, out)
	}
	if m["max_completion_tokens"] != float64(16384) || m["max_tokens"] != float64(16384) {
		t.Errorf("clamped = %v/%v, want 16384/16384", m["max_completion_tokens"], m["max_tokens"])
	}
}

func TestNewGatewayHeaderTimeouts(t *testing.T) {
	gw, err := newGateway(Config{HeaderTimeoutSec: 25, ProxyURL: "http://127.0.0.1:9"})
	if err != nil {
		t.Fatalf("newGateway: %v", err)
	}
	direct := gw.direct.Transport.(*http.Transport)
	if direct.ResponseHeaderTimeout < 90*time.Second {
		t.Errorf("direct ResponseHeaderTimeout = %v, want >= 90s (grace для холодной загрузки локальных целей)", direct.ResponseHeaderTimeout)
	}
	proxy := gw.proxy.Transport.(*http.Transport)
	if proxy.ResponseHeaderTimeout != 25*time.Second {
		t.Errorf("proxy ResponseHeaderTimeout = %v, want 25s (настроенный header_timeout_sec)", proxy.ResponseHeaderTimeout)
	}
}

func TestUnknownRoleGoesToDefaultTargetWithoutSubstitution(t *testing.T) {
	up := echoUpstream(t, "")
	defer up.Close()

	cfg := Config{
		DefaultTarget: Target{Name: "def", BaseURL: up.URL},
		Roles:         map[string][]Target{"coder": {{Name: "t1", BaseURL: "http://127.0.0.1:1/v1"}}},
	}
	gw := newTestGateway(t, cfg)
	srv := httptest.NewServer(gw)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"unknown-role","messages":[]}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)

	var out map[string]any
	json.Unmarshal(body, &out)
	if out["model"] != "unknown-role" {
		t.Errorf("default target must not substitute model, got %v", out["model"])
	}
	if got := resp.Header.Get("X-Gateway-Upstream"); got != "def" {
		t.Errorf("X-Gateway-Upstream = %q, want def", got)
	}
}

func TestFailoverOnRetryableStatuses(t *testing.T) {
	okUp := echoUpstream(t, "")
	defer okUp.Close()

	tests := []struct {
		name   string
		status int
		body   string
	}{
		{"429", http.StatusTooManyRequests, `{"error":"rate limited"}`},
		{"402", http.StatusPaymentRequired, `{"error":"quota"}`},
		{"503", http.StatusServiceUnavailable, `{"error":"boom"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(tt.status)
				io.WriteString(w, tt.body)
			}))
			defer bad.Close()

			cfg := Config{Roles: map[string][]Target{"coder": {
				{Name: "bad", BaseURL: bad.URL},
				{Name: "good", BaseURL: okUp.URL},
			}}}
			gw := newTestGateway(t, cfg)
			srv := httptest.NewServer(gw)
			defer srv.Close()

			resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
				strings.NewReader(`{"model":"coder"}`))
			if err != nil {
				t.Fatalf("post: %v", err)
			}
			defer resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("status = %d, want 200 after failover", resp.StatusCode)
			}
			if got := resp.Header.Get("X-Gateway-Upstream"); got != "good" {
				t.Errorf("X-Gateway-Upstream = %q, want good", got)
			}
		})
	}
}

func TestBadRequestAndPayloadTooLargeFailover(t *testing.T) {
	// Единственная цель: 400 возвращается клиенту, cooldown = default_cooldown_sec.
	var hits int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"bad request"}`)
	}))
	defer up.Close()

	cfg := Config{Roles: map[string][]Target{"coder": {{Name: "t1", BaseURL: up.URL}}}}
	gw := newTestGateway(t, cfg)

	var logBuf bytes.Buffer
	log.SetOutput(&logBuf)
	defer log.SetOutput(os.Stderr)

	srv := httptest.NewServer(gw)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"coder"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
	if hits != 1 {
		t.Errorf("upstream hits = %d, want 1", hits)
	}
	key := targetKey(cfg.Roles["coder"][0])
	if !gw.cooldown.active(key) {
		t.Error("cooldown not set on target")
	}
	gw.cooldown.mu.Lock()
	deadline := gw.cooldown.until[key]
	gw.cooldown.mu.Unlock()
	if d := time.Until(deadline); d < 50*time.Second || d > 61*time.Second {
		t.Errorf("cooldown = %v, want ~%s (default_cooldown_sec)", d, 60*time.Second)
	}
	if out := logBuf.String(); !strings.Contains(out, "skip role=coder target=t1") || !strings.Contains(out, "status=400") {
		t.Errorf("log missing skip line for 400 (got: %s)", out)
	} else {
		var skipLine string
		for line := range strings.SplitSeq(out, "\n") {
			if strings.Contains(line, "skip role=coder target=t1") && strings.Contains(line, "status=400") {
				skipLine = line
				break
			}
		}
		if !strings.Contains(skipLine, "err=") || !strings.Contains(skipLine, "bad request") {
			t.Errorf("skip 400 log line missing err fragment with upstream error (got: %s)", skipLine)
		}
	}

	// Две цели: первая отвечает 400/413, вторая — 200 OK; шлюз переключается
	// на вторую: 400 ставит первой cooldown, 413 — нет (цель слишком мала для
	// этой сессии и для следующего запроса) и серию ошибок не сбрасывает.
	for _, status := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var badHits int
			bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				badHits++
				w.WriteHeader(status)
				io.WriteString(w, `{"error":"rejected"}`)
			}))
			defer bad.Close()
			okUp := echoUpstream(t, "")
			defer okUp.Close()

			cfg := Config{Roles: map[string][]Target{"coder": {
				{Name: "bad", BaseURL: bad.URL},
				{Name: "good", BaseURL: okUp.URL},
			}}}
			gw := newTestGateway(t, cfg)
			srv := httptest.NewServer(gw)
			defer srv.Close()

			post := func() *http.Response {
				t.Helper()
				resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
					strings.NewReader(`{"model":"coder"}`))
				if err != nil {
					t.Fatalf("post: %v", err)
				}
				return resp
			}

			resp := post()
			defer resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("status = %d, want 200 after failover", resp.StatusCode)
			}
			if got := resp.Header.Get("X-Gateway-Upstream"); got != "good" {
				t.Errorf("X-Gateway-Upstream = %q, want good", got)
			}
			if badHits != 1 {
				t.Errorf("bad target hits = %d, want 1", badHits)
			}

			badKey := targetKey(cfg.Roles["coder"][0])
			if status == http.StatusBadRequest {
				// Cooldown на первой цели активен: повторный запрос сразу идёт
				// во вторую цель без обращения к первой.
				if !gw.cooldown.active(badKey) {
					t.Error("cooldown not set on first target for 400")
				}
				resp2 := post()
				defer resp2.Body.Close()
				if resp2.StatusCode != 200 {
					t.Errorf("second status = %d, want 200", resp2.StatusCode)
				}
				if badHits != 1 {
					t.Errorf("bad target hit again despite cooldown: hits = %d", badHits)
				}
				return
			}

			// 413: cooldown не ставится, серия ошибок не трогается — второй
			// запрос снова обращается к первой цели и снова failover'ится.
			gw.cooldown.mu.Lock()
			gw.cooldown.streak[badKey] = 2
			gw.cooldown.mu.Unlock()
			if gw.cooldown.active(badKey) {
				t.Error("413 must not set cooldown on first target")
			}
			resp2 := post()
			defer resp2.Body.Close()
			if resp2.StatusCode != 200 {
				t.Errorf("second status = %d, want 200", resp2.StatusCode)
			}
			if badHits != 2 {
				t.Errorf("bad target hits = %d, want 2 (413 sets no cooldown)", badHits)
			}
			gw.cooldown.mu.Lock()
			streak := gw.cooldown.streak[badKey]
			gw.cooldown.mu.Unlock()
			if streak != 2 {
				t.Errorf("streak = %d, want 2 (413 must not reset it)", streak)
			}
		})
	}
}

func TestAuthStatusFailoverAndCooldown(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			var badHits int
			bad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				badHits++
				w.WriteHeader(status)
				io.WriteString(w, `{"error":"auth failed"}`)
			}))
			defer bad.Close()
			okUp := echoUpstream(t, "")
			defer okUp.Close()

			cfg := Config{Roles: map[string][]Target{"coder": {
				{Name: "bad", BaseURL: bad.URL},
				{Name: "good", BaseURL: okUp.URL},
			}}}
			gw := newTestGateway(t, cfg)
			srv := httptest.NewServer(gw)
			defer srv.Close()

			post := func() *http.Response {
				t.Helper()
				resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
					strings.NewReader(`{"model":"coder"}`))
				if err != nil {
					t.Fatalf("post: %v", err)
				}
				return resp
			}

			resp := post()
			defer resp.Body.Close()
			if resp.StatusCode != 200 {
				t.Fatalf("status = %d, want 200 after failover", resp.StatusCode)
			}
			if got := resp.Header.Get("X-Gateway-Upstream"); got != "good" {
				t.Errorf("X-Gateway-Upstream = %q, want good", got)
			}
			if badHits != 1 {
				t.Errorf("bad target hits = %d, want 1", badHits)
			}

			// Cooldown на первой цели активен: повторный запрос сразу идёт
			// во вторую цель без обращения к первой.
			if !gw.cooldown.active(targetKey(cfg.Roles["coder"][0])) {
				t.Error("cooldown not set on first target")
			}
			resp2 := post()
			defer resp2.Body.Close()
			if resp2.StatusCode != 200 {
				t.Errorf("second status = %d, want 200", resp2.StatusCode)
			}
			if badHits != 1 {
				t.Errorf("bad target hit again despite cooldown: hits = %d", badHits)
			}
		})
	}
}

func TestDeadTargetFailover(t *testing.T) {
	dead404 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"error":"model removed"}`)
	}))
	defer dead404.Close()
	dead410 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusGone)
		io.WriteString(w, `{"error":"model deprecated"}`)
	}))
	defer dead410.Close()
	okUp := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		io.WriteString(w, `{"model":"ok-model"}`)
	}))
	defer okUp.Close()

	cfg := Config{Roles: map[string][]Target{"coder": {
		{Name: "dead404", BaseURL: dead404.URL},
		{Name: "dead410", BaseURL: dead410.URL},
		{Name: "ok", BaseURL: okUp.URL, Model: "ok-model"},
	}}}
	gw := newTestGateway(t, cfg)

	var logBuf bytes.Buffer
	log.SetOutput(&logBuf)
	defer log.SetOutput(os.Stderr)

	srv := httptest.NewServer(gw)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"coder"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "ok-model") {
		t.Fatalf("status=%d body=%s, want 200 от ok-цели", resp.StatusCode, body)
	}
	if got := resp.Header.Get("X-Gateway-Upstream"); got != "ok" {
		t.Errorf("X-Gateway-Upstream = %q, want ok", got)
	}

	out := logBuf.String()
	for _, want := range []string{
		"dead role=coder target=dead404", "status=404",
		"dead role=coder target=dead410", "status=410",
		"route role=coder target=ok",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %q (got: %s)", want, out)
		}
	}
	for i, name := range []string{"dead404", "dead410"} {
		if !gw.cooldown.active(targetKey(cfg.Roles["coder"][i])) {
			t.Errorf("%s не в quota cooldown", name)
		}
	}
}

func TestFreeUsageLimitErrorCooldown(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"code":"FreeUsageLimitError","message":"free limit"}}`)
	}))
	defer up.Close()

	cfg := Config{Roles: map[string][]Target{"coder": {{Name: "t1", BaseURL: up.URL}}}}
	gw := newTestGateway(t, cfg)
	srv := httptest.NewServer(gw)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"coder"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()

	key := targetKey(Target{Name: "t1", BaseURL: up.URL})
	if !gw.cooldown.active(key) {
		t.Fatal("cooldown not set after FreeUsageLimitError")
	}
	gw.cooldown.mu.Lock()
	remaining := time.Until(gw.cooldown.until[key])
	gw.cooldown.mu.Unlock()
	if remaining < 1700*time.Second || remaining > 1800*time.Second {
		t.Errorf("cooldown remaining = %v, want ~1800s", remaining)
	}
}

func TestRetryAfterHeaderCooldown(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":"rate limited"}`)
	}))
	defer up.Close()

	cfg := Config{Roles: map[string][]Target{"coder": {{Name: "t1", BaseURL: up.URL}}}}
	gw := newTestGateway(t, cfg)
	srv := httptest.NewServer(gw)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"coder"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()

	key := targetKey(Target{Name: "t1", BaseURL: up.URL})
	gw.cooldown.mu.Lock()
	remaining := time.Until(gw.cooldown.until[key])
	gw.cooldown.mu.Unlock()
	if remaining < 25*time.Second || remaining > 30*time.Second {
		t.Errorf("cooldown remaining = %v, want ~30s from Retry-After", remaining)
	}
}

func TestCooldownSkip(t *testing.T) {
	aHits, bHits := 0, 0
	a := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		aHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer a.Close()
	b := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer b.Close()

	cfg := Config{Roles: map[string][]Target{"coder": {
		{Name: "a", BaseURL: a.URL},
		{Name: "b", BaseURL: b.URL},
	}}}
	gw := newTestGateway(t, cfg)
	gw.cooldown.set(targetKey(Target{Name: "a", BaseURL: a.URL}), time.Hour)
	srv := httptest.NewServer(gw)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"coder"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	if got := resp.Header.Get("X-Gateway-Upstream"); got != "b" {
		t.Errorf("X-Gateway-Upstream = %q, want b (a in cooldown)", got)
	}
	if aHits != 0 || bHits != 1 {
		t.Errorf("hits a=%d b=%d, want a=0 b=1", aHits, bHits)
	}
}

// TestCooldownAndRateLimitPruning фиксирует очистку истёкших записей:
// cooldownStore.active удаляет просроченный дедлайн (и пустую серию ошибок,
// но не ненулевую), rateLimiter.wait пересчитывает устаревший слот —
// map не растёт вечно для целей, которые больше не используются.
func TestCooldownAndRateLimitPruning(t *testing.T) {
	c := newCooldownStore()
	c.set("plain", time.Hour)
	c.setError("streaky", time.Second, time.Minute)
	c.mu.Lock()
	past := time.Now().Add(-time.Second)
	c.until["plain"] = past
	c.until["streaky"] = past
	c.mu.Unlock()

	if c.active("plain") || c.active("streaky") {
		t.Error("expired cooldown must not be active")
	}
	c.mu.Lock()
	if _, ok := c.until["plain"]; ok {
		t.Error("expired cooldown entry not pruned")
	}
	if _, ok := c.until["streaky"]; ok {
		t.Error("expired cooldown entry not pruned")
	}
	if c.streak["plain"] != 0 {
		t.Errorf("streak[plain] = %d, want 0", c.streak["plain"])
	}
	if c.streak["streaky"] != 1 {
		t.Errorf("streak[streaky] = %d, want 1 (error streak survives pruning)", c.streak["streaky"])
	}
	c.mu.Unlock()

	rl := newRateLimiter()
	rl.nextAllowed["t1"] = past
	if err := rl.wait(context.Background(), "t1", 50*time.Millisecond); err != nil {
		t.Fatalf("wait: %v", err)
	}
	rl.mu.Lock()
	next := rl.nextAllowed["t1"]
	rl.mu.Unlock()
	if d := time.Until(next); d < 0 || d > 2*time.Second {
		t.Errorf("stale slot not recomputed: next allowed in %v", d)
	}
}

func TestTargetMaxBodyBytesSkipWithoutCooldown(t *testing.T) {
	// Цель с max_body_bytes пропускает тяжёлый запрос без сетевого вызова
	// и без cooldown; следующий компактный запрос обслуживается этой же целью.
	var firstHits, secondHits int
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		firstHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer first.Close()
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		secondHits++
		w.WriteHeader(http.StatusOK)
	}))
	defer second.Close()

	cfg := Config{Roles: map[string][]Target{"scout": {
		{Name: "first", BaseURL: first.URL, MaxBodyBytes: 64},
		{Name: "second", BaseURL: second.URL},
	}}}
	gw := newTestGateway(t, cfg)
	srv := httptest.NewServer(gw)
	defer srv.Close()

	// Тяжёлый запрос (> 64 байт): сразу вторая цель, первая без cooldown.
	big := `{"model":"scout","messages":[{"role":"user","content":"` + strings.Repeat("x", 200) + `"}]}`
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(big))
	if err != nil {
		t.Fatalf("post big: %v", err)
	}
	resp.Body.Close()
	if firstHits != 0 {
		t.Errorf("firstHits = %d, want 0 (body over max_body_bytes)", firstHits)
	}
	if secondHits != 1 {
		t.Errorf("secondHits = %d, want 1", secondHits)
	}
	if got := resp.Header.Get("X-Gateway-Upstream"); got != "second" {
		t.Errorf("X-Gateway-Upstream = %q, want second", got)
	}
	if gw.cooldown.active(targetKey(Target{Name: "first", BaseURL: first.URL})) {
		t.Error("first target must not be in cooldown after max_body_bytes skip")
	}

	// Компактный запрос (<= 64 байт): обслуживается первой целью.
	resp2, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"scout"}`))
	if err != nil {
		t.Fatalf("post small: %v", err)
	}
	resp2.Body.Close()
	if firstHits != 1 {
		t.Errorf("firstHits = %d, want 1 after compact request", firstHits)
	}
	if got := resp2.Header.Get("X-Gateway-Upstream"); got != "first" {
		t.Errorf("X-Gateway-Upstream = %q, want first", got)
	}
}

func TestSSEFlush(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		fmt.Fprint(w, "chunk1\n")
		flusher.Flush()
		time.Sleep(200 * time.Millisecond)
		fmt.Fprint(w, "chunk2\n")
		flusher.Flush()
	}))
	defer up.Close()

	cfg := Config{Roles: map[string][]Target{"coder": {{Name: "t1", BaseURL: up.URL}}}}
	gw := newTestGateway(t, cfg)
	srv := httptest.NewServer(gw)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"coder","stream":true}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	defer resp.Body.Close()

	chunks := make(chan string, 2)
	go func() {
		scanner := bufio.NewScanner(resp.Body)
		for scanner.Scan() {
			chunks <- scanner.Text()
		}
		close(chunks)
	}()
	start := time.Now()
	first := <-chunks
	if elapsed := time.Since(start); elapsed > 150*time.Millisecond {
		t.Errorf("first chunk arrived after %v, streaming not incremental", elapsed)
	}
	second := <-chunks
	if first != "chunk1" || second != "chunk2" {
		t.Errorf("chunks = %q, %q", first, second)
	}
}

func TestAuthorizationFromEnv(t *testing.T) {
	var gotAuth string
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		w.WriteHeader(http.StatusOK)
	}))
	defer up.Close()

	t.Setenv("TEST_GATEWAY_KEY", "secret123")
	cfg := Config{Roles: map[string][]Target{"coder": {{Name: "t1", BaseURL: up.URL, APIKeyEnv: "TEST_GATEWAY_KEY"}}}}
	gw := newTestGateway(t, cfg)
	srv := httptest.NewServer(gw)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"coder"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	if gotAuth != "Bearer secret123" {
		t.Errorf("Authorization = %q, want Bearer secret123", gotAuth)
	}
}

// deadURL — адрес, на который соединение гарантированно отказано.
func deadURL(t *testing.T) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	u := srv.URL
	srv.Close()
	return u
}

func TestNetworkErrorFailoverAndAllFailed(t *testing.T) {
	okUp := echoUpstream(t, "")
	defer okUp.Close()
	dead := deadURL(t)

	// Сетевая ошибка первой цели — переход ко второй.
	cfg := Config{Roles: map[string][]Target{"coder": {
		{Name: "dead", BaseURL: dead},
		{Name: "good", BaseURL: okUp.URL},
	}}}
	gw := newTestGateway(t, cfg)
	srv := httptest.NewServer(gw)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"coder"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != 200 {
		t.Fatalf("status = %d, want 200 after network-error failover (body=%s)", resp.StatusCode, body)
	}
	if got := resp.Header.Get("X-Gateway-Upstream"); got != "good" {
		t.Errorf("X-Gateway-Upstream = %q, want good", got)
	}
	if !gw.cooldown.active(targetKey(Target{Name: "dead", BaseURL: dead})) {
		t.Error("cooldown not set after network error")
	}

	// Все цели недоступны — 502 с JSON-ошибкой.
	cfgAll := Config{Roles: map[string][]Target{"coder": {{Name: "dead1", BaseURL: dead}}}}
	gwAll := newTestGateway(t, cfgAll)
	srvAll := httptest.NewServer(gwAll)
	defer srvAll.Close()

	resp2, err := http.Post(srvAll.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"coder"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	body2, _ := io.ReadAll(resp2.Body)
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusBadGateway {
		t.Errorf("status = %d, want 502 when all targets fail (body=%s)", resp2.StatusCode, body2)
	}
	var out map[string]any
	if err := json.Unmarshal(body2, &out); err != nil {
		t.Fatalf("all-failed body is not JSON: %v (%s)", err, body2)
	}
}

func TestClientCancelNoCooldown(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}))
	defer up.Close()

	cfg := Config{Roles: map[string][]Target{"coder": {{Name: "t1", BaseURL: up.URL}}}}
	gw := newTestGateway(t, cfg)
	srv := httptest.NewServer(gw)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"coder"}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()

	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		resp.Body.Close()
		t.Fatal("expected request to fail after client cancel")
	}
	key := targetKey(Target{Name: "t1", BaseURL: up.URL})
	if gw.cooldown.active(key) {
		t.Error("cooldown must not be set when the client cancelled the context")
	}
}

func TestCloudMinIntervalWait(t *testing.T) {
	// 1. Облачная цель (use_proxy: true) с min_interval_ms: 80 — два подряд
	// запроса стартуют на апстриме с интервалом не меньше ~70 мс.
	var mu sync.Mutex
	var starts []time.Time
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		starts = append(starts, time.Now())
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, `{"model":"m"}`)
	}))
	defer up.Close()

	gw := newTestGateway(t, Config{
		Roles: map[string][]Target{
			"coder": {{Name: "cloud", BaseURL: up.URL, UseProxy: true, MinIntervalMs: 80}},
		},
	})
	srv := httptest.NewServer(gw)
	defer srv.Close()

	for i := 0; i < 2; i++ {
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"model":"coder"}`))
		if err != nil {
			t.Fatalf("post %d: %v", i, err)
		}
		resp.Body.Close()
	}

	mu.Lock()
	gap := starts[1].Sub(starts[0])
	mu.Unlock()
	if gap < 70*time.Millisecond {
		t.Errorf("gap between upstream starts = %v, want >= ~70ms (min_interval_ms: 80)", gap)
	}

	// 2. Локальная цель (use_proxy: false) при cloud_min_interval_ms: 200 —
	// пауза не добавляется.
	var mu2 sync.Mutex
	var starts2 []time.Time
	up2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu2.Lock()
		starts2 = append(starts2, time.Now())
		mu2.Unlock()
		io.WriteString(w, `{"model":"m"}`)
	}))
	defer up2.Close()

	gw2 := newTestGateway(t, Config{
		CloudMinIntervalMs: 200,
		Roles: map[string][]Target{
			"coder": {{Name: "local", BaseURL: up2.URL}},
		},
	})
	srv2 := httptest.NewServer(gw2)
	defer srv2.Close()

	for i := 0; i < 2; i++ {
		resp, err := http.Post(srv2.URL+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"model":"coder"}`))
		if err != nil {
			t.Fatalf("local post %d: %v", i, err)
		}
		resp.Body.Close()
	}

	mu2.Lock()
	gap2 := starts2[1].Sub(starts2[0])
	mu2.Unlock()
	if gap2 > 150*time.Millisecond {
		t.Errorf("local target gap = %v, want no pause (cloud_min_interval_ms не применяется к use_proxy: false)", gap2)
	}

	// 3. Отмена контекста клиента во время ожидания прерывает wait сразу —
	// без обращения к апстриму и без cooldown.
	var hitsMu sync.Mutex
	hits := 0
	up3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hitsMu.Lock()
		hits++
		hitsMu.Unlock()
		io.WriteString(w, `{"model":"m"}`)
	}))
	defer up3.Close()

	gw3 := newTestGateway(t, Config{
		Roles: map[string][]Target{
			"coder": {{Name: "cloud3", BaseURL: up3.URL, UseProxy: true, MinIntervalMs: 2000}},
		},
	})
	srv3 := httptest.NewServer(gw3)
	defer srv3.Close()

	resp, err := http.Post(srv3.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"coder"}`))
	if err != nil {
		t.Fatalf("first post: %v", err)
	}
	resp.Body.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv3.URL+"/v1/chat/completions",
		strings.NewReader(`{"model":"coder"}`))
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	resp2, err := http.DefaultClient.Do(req)
	if err == nil {
		resp2.Body.Close()
		t.Fatal("expected request to fail after client cancel during rate-limit wait")
	}

	hitsMu.Lock()
	n := hits
	hitsMu.Unlock()
	if n != 1 {
		t.Errorf("upstream hits = %d, want 1 (отменённый запрос не должен доходить до апстрима)", n)
	}
	key3 := targetKey(Target{Name: "cloud3", BaseURL: up3.URL})
	if gw3.cooldown.active(key3) {
		t.Error("cooldown must not be set when the client cancelled during rate-limit wait")
	}
}

func TestDefaultCooldownOn429WithoutRetryAfter(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":"rate limited"}`)
	}))
	defer up.Close()

	cfg := Config{Roles: map[string][]Target{"coder": {{Name: "t1", BaseURL: up.URL}}}}
	gw := newTestGateway(t, cfg)
	srv := httptest.NewServer(gw)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"coder"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()

	key := targetKey(Target{Name: "t1", BaseURL: up.URL})
	gw.cooldown.mu.Lock()
	remaining := time.Until(gw.cooldown.until[key])
	gw.cooldown.mu.Unlock()
	if remaining < 55*time.Second || remaining > 60*time.Second {
		t.Errorf("cooldown remaining = %v, want ~60s (default_cooldown_sec)", remaining)
	}
}

// TestDailyQuota429Cooldown покрывает маркеры дневной квоты в теле 429
// ("requests per day" / "PerDay"): долгий quota_cooldown_sec вместо
// минутного повтора, плюс фрагмент ошибки в skip-логе. Пустое тело без
// Retry-After остаётся на default_cooldown_sec.
func TestDailyQuota429Cooldown(t *testing.T) {
	cases := []struct {
		name        string
		body        string
		wantMin     time.Duration
		wantMax     time.Duration
		snippetWant string
	}{
		{"requests per day", `{"error":{"message":"quota exceeded: requests per day"}}`, 21500 * time.Second, 21600 * time.Second, "requests per day"},
		{"PerDay", `{"error":{"message":"RESOURCE_EXHAUSTED PerDay"}}`, 21500 * time.Second, 21600 * time.Second, "PerDay"},
		{"empty body default", ``, 55 * time.Second, 60 * time.Second, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(http.StatusTooManyRequests)
				io.WriteString(w, tc.body)
			}))
			defer up.Close()

			cfg := Config{Roles: map[string][]Target{"coder": {{Name: "t1", BaseURL: up.URL}}}}
			gw := newTestGateway(t, cfg)

			var logBuf bytes.Buffer
			log.SetOutput(&logBuf)
			defer log.SetOutput(os.Stderr)

			srv := httptest.NewServer(gw)
			defer srv.Close()

			resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
				strings.NewReader(`{"model":"coder"}`))
			if err != nil {
				t.Fatalf("post: %v", err)
			}
			resp.Body.Close()

			key := targetKey(Target{Name: "t1", BaseURL: up.URL})
			gw.cooldown.mu.Lock()
			remaining := time.Until(gw.cooldown.until[key])
			gw.cooldown.mu.Unlock()
			if remaining < tc.wantMin || remaining > tc.wantMax {
				t.Errorf("cooldown remaining = %v, want in [%v, %v]", remaining, tc.wantMin, tc.wantMax)
			}

			skipLine := ""
			for line := range strings.SplitSeq(logBuf.String(), "\n") {
				if strings.Contains(line, "skip role=coder target=t1") && strings.Contains(line, "status=429") {
					skipLine = line
					break
				}
			}
			if skipLine == "" {
				t.Fatalf("log missing 429 skip line (got: %s)", logBuf.String())
			}
			if !strings.Contains(skipLine, "err=") {
				t.Errorf("429 skip line missing err= (got: %s)", skipLine)
			}
			if tc.snippetWant != "" && !strings.Contains(skipLine, tc.snippetWant) {
				t.Errorf("429 skip line missing snippet %q (got: %s)", tc.snippetWant, skipLine)
			}
		})
	}
}

// TestDailyQuota429SnippetCollapse проверяет, что многострочное тело 429
// схлопывается в одну строку лога и обрезается до maxErrorSnippetRunes.
func TestDailyQuota429SnippetCollapse(t *testing.T) {
	body := "quota\nexceeded\nrequests per day\n" + strings.Repeat("x", 300)
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, body)
	}))
	defer up.Close()

	cfg := Config{Roles: map[string][]Target{"coder": {{Name: "t1", BaseURL: up.URL}}}}
	gw := newTestGateway(t, cfg)

	var logBuf bytes.Buffer
	log.SetOutput(&logBuf)
	defer log.SetOutput(os.Stderr)

	srv := httptest.NewServer(gw)
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"coder"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()

	skipLine := ""
	for line := range strings.SplitSeq(logBuf.String(), "\n") {
		if strings.Contains(line, "skip role=coder target=t1") && strings.Contains(line, "status=429") {
			skipLine = line
			break
		}
	}
	if skipLine == "" {
		t.Fatalf("log missing 429 skip line (got: %s)", logBuf.String())
	}
	if !strings.Contains(skipLine, "quota exceeded requests per day") {
		t.Errorf("multi-line body not collapsed into one line (got: %s)", skipLine)
	}
	i := strings.Index(skipLine, `err="`)
	if i < 0 {
		t.Fatalf("skip line missing err= fragment (got: %s)", skipLine)
	}
	rest := skipLine[i+len(`err="`):]
	end := strings.LastIndex(rest, `"`)
	if end < 0 {
		t.Fatalf("skip line err= fragment not closed (got: %s)", skipLine)
	}
	snippet := rest[:end]
	if n := len([]rune(snippet)); n != maxErrorSnippetRunes {
		t.Errorf("snippet = %d runes, want exactly %d", n, maxErrorSnippetRunes)
	}
}

// TestDailyQuota429Concurrent стреляет параллельными запросами в апстрим с
// дневной квотой 429: состояние cooldown делится чисто (проверяется под -race).
func TestDailyQuota429Concurrent(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusTooManyRequests)
		io.WriteString(w, `{"error":{"message":"requests per day quota exceeded"}}`)
	}))
	defer up.Close()

	cfg := Config{Roles: map[string][]Target{"coder": {{Name: "t1", BaseURL: up.URL}}}}
	gw := newTestGateway(t, cfg)
	srv := httptest.NewServer(gw)
	defer srv.Close()

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
				strings.NewReader(`{"model":"coder"}`))
			if err == nil {
				resp.Body.Close()
			}
		}()
	}
	wg.Wait()

	key := targetKey(Target{Name: "t1", BaseURL: up.URL})
	if !gw.cooldown.active(key) {
		t.Error("cooldown not set after concurrent daily-quota 429s")
	}
}

func TestModelsList(t *testing.T) {
	cfg := Config{
		DefaultTarget: Target{Name: "def", BaseURL: "http://127.0.0.1:1/v1"},
		Roles: map[string][]Target{
			"scout":     {{Name: "s1", BaseURL: "http://127.0.0.1:1/v1"}},
			"coder":     {{Name: "c1", BaseURL: "http://127.0.0.1:1/v1"}},
			"architect": {{Name: "a1", BaseURL: "http://127.0.0.1:1/v1"}},
		},
	}
	gw := newTestGateway(t, cfg)
	srv := httptest.NewServer(gw)
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/v1/models")
	if err != nil {
		t.Fatalf("GET/v1/models: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	var out struct {
		Object string       `json:"object"`
		Data   []modelEntry `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("decode: %v", err)
	}
	if out.Object != "list" {
		t.Errorf("object = %q, want list", out.Object)
	}
	got := make([]string, 0, len(out.Data))
	for _, m := range out.Data {
		got = append(got, m.ID)
	}
	want := []string{"architect", "coder", "scout"}
	if !slices.Equal(got, want) {
		t.Errorf("models = %v, want %v", got, want)
	}
}

func TestResolveRolesStringRefs(t *testing.T) {
	cfg := Config{
		Targets: map[string]Target{
			"shared": {BaseURL: "http://a/v1", Model: "m1"},
			"other":  {Name: "explicit", BaseURL: "http://b/v1", Model: "m2"},
		},
		Roles: map[string][]Target{
			"scout":    {{Name: "shared"}},
			"reviewer": {{Name: "shared"}, {Name: "inline-only", BaseURL: "http://c/v1"}},
		},
		DefaultTarget: Target{Name: "other"},
	}
	if err := resolveRoles(&cfg); err != nil {
		t.Fatalf("resolveRoles: %v", err)
	}
	wantShared := Target{Name: "shared", BaseURL: "http://a/v1", Model: "m1"}
	if got := cfg.Roles["scout"][0]; got != wantShared {
		t.Errorf("scout[0] = %+v, want %+v", got, wantShared)
	}
	if got := cfg.Roles["reviewer"][0]; got != wantShared {
		t.Errorf("reviewer[0] = %+v, want %+v", got, wantShared)
	}
	if got := cfg.Roles["reviewer"][1]; got.Name != "inline-only" || got.BaseURL != "http://c/v1" {
		t.Errorf("inline target changed: %+v", got)
	}
	if got := cfg.DefaultTarget; got.Name != "explicit" || got.BaseURL != "http://b/v1" {
		t.Errorf("default_target = %+v", got)
	}
	if cfg.Targets["shared"].Name != "shared" {
		t.Errorf("targets[shared].Name = %q, want shared (из ключа карты)", cfg.Targets["shared"].Name)
	}
}

func TestLoadConfigTargetsAndRefs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	data := `{
		"listen": "127.0.0.1:0",
		"default_target": "rtx",
		"targets": {
			"cloud": {"base_url": "http://cloud/v1", "model": "cm", "use_proxy": true},
			"rtx": {"base_url": "http://rtx/v1", "model": "rm"}
		},
		"roles": {
			"scout": ["cloud", "rtx"],
			"coder": [{"name": "inline", "base_url": "http://inline/v1", "model": "im"}]
		}
	}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	wantScout := []Target{
		{Name: "cloud", BaseURL: "http://cloud/v1", Model: "cm", UseProxy: true},
		{Name: "rtx", BaseURL: "http://rtx/v1", Model: "rm"},
	}
	if !slices.Equal(cfg.Roles["scout"], wantScout) {
		t.Errorf("scout = %+v, want %+v", cfg.Roles["scout"], wantScout)
	}
	if got := cfg.Roles["coder"][0]; got.Name != "inline" || got.BaseURL != "http://inline/v1" || got.Model != "im" {
		t.Errorf("coder[0] = %+v", got)
	}
	if got := cfg.DefaultTarget; got.Name != "rtx" || got.BaseURL != "http://rtx/v1" {
		t.Errorf("default_target = %+v", got)
	}
}

func TestLoadConfigMaxCompletionTokensCap(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	data := `{
		"default_target": "rtx",
		"targets": {
			"groq": {"base_url": "http://groq/v1", "model": "gm", "max_completion_tokens_cap": 16384},
			"rtx": {"base_url": "http://rtx/v1", "model": "rm"}
		},
		"roles": {
			"scout": ["groq"],
			"fallback": ["groq", "rtx"]
		}
	}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	if got := cfg.Roles["scout"][0].MaxCompletionTokensCap; got != 16384 {
		t.Errorf("scout[0].MaxCompletionTokensCap = %d, want 16384 (cap должен резолвиться через строковую ссылку)", got)
	}
	if got := cfg.Roles["fallback"][0].MaxCompletionTokensCap; got != 16384 {
		t.Errorf("fallback[0].MaxCompletionTokensCap = %d, want 16384", got)
	}
	if got := cfg.Roles["fallback"][1].MaxCompletionTokensCap; got != 0 {
		t.Errorf("fallback[1].MaxCompletionTokensCap = %d, want 0 (цель без cap)", got)
	}
}

func TestSharedCooldownAcrossRoles(t *testing.T) {
	sharedHits := 0
	shared := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sharedHits++
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer shared.Close()
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer other.Close()

	cfg := Config{
		Targets: map[string]Target{
			"shared": {BaseURL: shared.URL},
			"other":  {BaseURL: other.URL},
		},
		Roles: map[string][]Target{
			"scout":    {{Name: "shared"}},
			"reviewer": {{Name: "shared"}, {Name: "other"}},
		},
	}
	gw := newTestGateway(t, cfg)
	srv := httptest.NewServer(gw)
	defer srv.Close()

	post := func(role string) *http.Response {
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"model":"`+role+`"}`))
		if err != nil {
			t.Fatalf("post %s: %v", role, err)
		}
		resp.Body.Close()
		return resp
	}
	if resp := post("scout"); resp.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("scout status = %d, want 429", resp.StatusCode)
	}
	resp := post("reviewer")
	if got := resp.Header.Get("X-Gateway-Upstream"); got != "other" {
		t.Errorf("reviewer upstream = %q, want other (shared в cooldown)", got)
	}
	if sharedHits != 1 {
		t.Errorf("shared hits = %d, want 1", sharedHits)
	}
}

func TestLoadConfigUnknownTargetRef(t *testing.T) {
	write := func(content string) string {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Run("role", func(t *testing.T) {
		path := write(`{"roles": {"scout": ["nope"]}}`)
		_, err := loadConfig(path)
		if err == nil || !strings.Contains(err.Error(), "scout") || !strings.Contains(err.Error(), "nope") {
			t.Errorf("err = %v, want ошибку с scout и nope", err)
		}
	})
	t.Run("default_target", func(t *testing.T) {
		path := write(`{"default_target": "ghost"}`)
		_, err := loadConfig(path)
		if err == nil || !strings.Contains(err.Error(), "default_target") || !strings.Contains(err.Error(), "ghost") {
			t.Errorf("err = %v, want ошибку с default_target и ghost", err)
		}
	})
	t.Run("empty_ref", func(t *testing.T) {
		path := write(`{"roles": {"scout": [""]}}`)
		_, err := loadConfig(path)
		if err == nil || !strings.Contains(err.Error(), "scout") {
			t.Errorf("err = %v, want ошибку с именем роли scout", err)
		}
	})
	t.Run("null_target", func(t *testing.T) {
		path := write(`{"roles": {"scout": [null]}}`)
		_, err := loadConfig(path)
		if err == nil || !strings.Contains(err.Error(), "null") {
			t.Errorf("err = %v, want ошибку про null", err)
		}
	})
	t.Run("fallback_unknown_ref", func(t *testing.T) {
		path := write(`{"roles": {"fallback": ["nope"]}}`)
		_, err := loadConfig(path)
		if err == nil || !strings.Contains(err.Error(), "fallback") || !strings.Contains(err.Error(), "nope") {
			t.Errorf("err = %v, want ошибку с fallback и nope", err)
		}
	})
	t.Run("fallback_empty_ref", func(t *testing.T) {
		path := write(`{"roles": {"fallback": [""]}}`)
		_, err := loadConfig(path)
		if err == nil || !strings.Contains(err.Error(), "fallback") {
			t.Errorf("err = %v, want ошибку с именем роли fallback", err)
		}
	})
	t.Run("fallback_null_target", func(t *testing.T) {
		path := write(`{"roles": {"fallback": [null]}}`)
		_, err := loadConfig(path)
		if err == nil || !strings.Contains(err.Error(), "null") {
			t.Errorf("err = %v, want ошибку про null", err)
		}
	})
}

func TestLoadConfigInlineBackwardCompat(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.json")
	data := `{
		"default_target": {"name": "def", "base_url": "http://def/v1"},
		"roles": {
			"coder": [
				{"name": "a", "base_url": "http://a/v1", "model": "ma", "use_proxy": true},
				{"name": "b", "base_url": "http://b/v1"}
			]
		}
	}`
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig: %v", err)
	}
	want := []Target{
		{Name: "a", BaseURL: "http://a/v1", Model: "ma", UseProxy: true},
		{Name: "b", BaseURL: "http://b/v1"},
	}
	if !slices.Equal(cfg.Roles["coder"], want) {
		t.Errorf("coder = %+v, want %+v", cfg.Roles["coder"], want)
	}
	if cfg.DefaultTarget != (Target{Name: "def", BaseURL: "http://def/v1"}) {
		t.Errorf("default_target = %+v", cfg.DefaultTarget)
	}
	if len(cfg.Targets) != 0 {
		t.Errorf("targets = %+v, want пусто", cfg.Targets)
	}
}

func TestErrorCooldownBackoffAndReset(t *testing.T) {
	// Прогрессия backoff: 15s → 60s → 240s → 300s → 300s.
	c := newCooldownStore()
	for i, want := range []time.Duration{15 * time.Second, 60 * time.Second, 240 * time.Second, 300 * time.Second, 300 * time.Second} {
		if got := c.setError("k", 15*time.Second, 300*time.Second); got != want {
			t.Errorf("setError #%d = %s, want %s", i+1, got, want)
		}
	}
	// reset сбрасывает серию — следующий setError снова возвращает base.
	c.reset("k")
	if got := c.setError("k", 15*time.Second, 300*time.Second); got != 15*time.Second {
		t.Errorf("после reset setError = %s, want 15s", got)
	}

	// HTTP: сетевая ошибка → streak=1; HTTP 503 → фиксированный cooldown и
	// сброс серии; успех цели → streak сброшен; отмена контекста клиентом
	// streak не увеличивает.
	var mu sync.Mutex
	hits := 0
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits++
		n := hits
		mu.Unlock()
		switch n {
		case 1:
			// Первый запрос рвём на уровне соединения — сетевая ошибка.
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					conn.Close()
				}
			}
		case 2:
			w.WriteHeader(http.StatusServiceUnavailable)
			io.WriteString(w, `{"error":"unavailable"}`)
		default:
			w.WriteHeader(http.StatusOK)
			io.WriteString(w, `{"model":"ok-model"}`)
		}
	}))
	defer up.Close()

	cfg := Config{Roles: map[string][]Target{"coder": {{Name: "t1", BaseURL: up.URL}}}}
	gw := newTestGateway(t, cfg) // MaxErrorCooldownSec не задан → дефолт 300
	if gw.cfg.MaxErrorCooldownSec != defaultMaxErrorCooldownSec {
		t.Fatalf("MaxErrorCooldownSec = %d, want default %d", gw.cfg.MaxErrorCooldownSec, defaultMaxErrorCooldownSec)
	}
	key := targetKey(cfg.Roles["coder"][0])

	srv := httptest.NewServer(gw)
	defer srv.Close()

	streak := func() int {
		gw.cooldown.mu.Lock()
		defer gw.cooldown.mu.Unlock()
		return gw.cooldown.streak[key]
	}

	// 1) сетевая ошибка: 502 клиенту, streak=1.
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"coder"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadGateway {
		t.Errorf("status = %d, want 502", resp.StatusCode)
	}
	if st := streak(); st != 1 {
		t.Errorf("streak = %d, want 1", st)
	}

	// Снимаем дедлайн cooldown, чтобы цель снова стала доступна.
	clearDeadline := func() {
		gw.cooldown.mu.Lock()
		delete(gw.cooldown.until, key)
		gw.cooldown.mu.Unlock()
	}
	clearDeadline()

	// 2) HTTP 503: фиксированный error_cooldown_sec (15s), не backoff,
	// и сброс накопленной серии сетевых ошибок.
	resp, err = http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"coder"}`))
	if err != nil {
		t.Fatalf("post 2: %v", err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusServiceUnavailable {
		t.Errorf("status = %d, want 503", resp.StatusCode)
	}
	if st := streak(); st != 0 {
		t.Errorf("streak после 503 = %d, want 0 (set сбрасывает серию)", st)
	}
	gw.cooldown.mu.Lock()
	remaining := time.Until(gw.cooldown.until[key])
	gw.cooldown.mu.Unlock()
	if remaining <= 14*time.Second || remaining > 15*time.Second {
		t.Errorf("cooldown после 503 = %s, want фиксированные 15s", remaining)
	}

	clearDeadline()

	// 3) успех цели: 200, streak сброшен.
	resp, err = http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"coder"}`))
	if err != nil {
		t.Fatalf("post 3: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "ok-model") {
		t.Fatalf("status=%d body=%s, want 200 ok-model", resp.StatusCode, body)
	}
	if st := streak(); st != 0 {
		t.Errorf("streak после успеха = %d, want 0", st)
	}

	// 4) отмена контекста клиентом: streak не растёт, апстрим не дёргается.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions",
		strings.NewReader(`{"model":"coder"}`))
	gw.ServeHTTP(httptest.NewRecorder(), req)
	if st := streak(); st != 0 {
		t.Errorf("streak после отмены контекста = %d, want 0", st)
	}
	mu.Lock()
	h := hits
	mu.Unlock()
	if h != 3 {
		t.Errorf("upstream hits = %d, want 3 (отмена не должна доставлять запрос)", h)
	}
}

// metricsValue извлекает значение серии по префиксу строки (имя метрики
// с лейблами, без завершающего пробела и значения).
func metricsValue(t *testing.T, body, prefix string) float64 {
	t.Helper()
	for line := range strings.SplitSeq(body, "\n") {
		if rest, ok := strings.CutPrefix(line, prefix+" "); ok {
			v, err := strconv.ParseFloat(rest, 64)
			if err != nil {
				t.Fatalf("parse metric %q: %v", line, err)
			}
			return v
		}
	}
	t.Fatalf("metric not found: %s", prefix)
	return 0
}

func TestMetricsEndpoint(t *testing.T) {
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		flusher := w.(http.Flusher)
		fmt.Fprint(w, "chunk1\n")
		flusher.Flush()
		time.Sleep(150 * time.Millisecond)
		fmt.Fprint(w, "chunk2\n")
		flusher.Flush()
	}))
	defer up.Close()

	cfg := Config{
		Roles: map[string][]Target{"coder": {{Name: "t1", BaseURL: up.URL, Model: "m1"}}},
		Targets: map[string]Target{
			"t1":     {Name: "t1", BaseURL: up.URL, Model: "m1"},
			"unused": {Name: "unused", BaseURL: "http://127.0.0.1:1", Model: "m-unused"},
		},
	}
	gw := newTestGateway(t, cfg)
	srv := httptest.NewServer(gw)
	defer srv.Close()

	getMetrics := func() string {
		t.Helper()
		resp, err := http.Get(srv.URL + "/metrics")
		if err != nil {
			t.Fatalf("GET /metrics: %v", err)
		}
		defer resp.Body.Close()
		if ct := resp.Header.Get("Content-Type"); ct != "text/plain; version=0.0.4; charset=utf-8" {
			t.Errorf("Content-Type = %q, want text/plain; version=0.0.4; charset=utf-8", ct)
		}
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}

	// До любых запросов: нулевые серии для всех целей targets, включая
	// ни разу не вызывавшуюся.
	before := getMetrics()
	for _, prefix := range []string{
		`llm_gateway_request_duration_seconds_sum{target="t1",model="m1"}`,
		`llm_gateway_request_duration_seconds_sum{target="unused",model="m-unused"}`,
		`llm_gateway_requests_total{target="t1",model="m1"}`,
		`llm_gateway_requests_total{target="unused",model="m-unused"}`,
	} {
		if v := metricsValue(t, before, prefix); v != 0 {
			t.Errorf("%s = %v до запросов, want 0", prefix, v)
		}
	}

	// Потоковый запрос через шлюз: засчитывается полное время передачи тела.
	resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
		strings.NewReader(`{"model":"coder"}`))
	if err != nil {
		t.Fatalf("post: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()
	if !bytes.Contains(body, []byte("chunk2")) {
		t.Fatalf("stream body = %q, want chunk2", body)
	}

	after := getMetrics()
	if v := metricsValue(t, after, `llm_gateway_requests_total{target="t1",model="m1"}`); v != 1 {
		t.Errorf("requests_total t1 = %v, want 1", v)
	}
	if v := metricsValue(t, after, `llm_gateway_request_duration_seconds_sum{target="t1",model="m1"}`); v < 0.1 {
		t.Errorf("duration_sum t1 = %v, want >= 0.1 (полное время стрима ~150ms)", v)
	}
	if v := metricsValue(t, after, `llm_gateway_requests_total{target="unused",model="m-unused"}`); v != 0 {
		t.Errorf("requests_total unused = %v, want 0", v)
	}
}

func TestActiveEndpoint(t *testing.T) {
	release := make(chan struct{})
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release // блокируем апстрим до сигнала теста
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"ok":true}`)
	}))
	defer up.Close()

	cfg := Config{Roles: map[string][]Target{"coder": {{Name: "t1", BaseURL: up.URL, Model: "m1"}}}}
	gw := newTestGateway(t, cfg)
	srv := httptest.NewServer(gw)
	defer srv.Close()

	getActive := func() ([]activeEntry, string) {
		t.Helper()
		resp, err := http.Get(srv.URL + "/active")
		if err != nil {
			t.Fatalf("GET /active: %v", err)
		}
		defer resp.Body.Close()
		if resp.StatusCode != 200 {
			t.Fatalf("GET /active: status = %d, want 200", resp.StatusCode)
		}
		if ct := resp.Header.Get("Content-Type"); ct != "application/json" {
			t.Errorf("Content-Type = %q, want application/json", ct)
		}
		body, _ := io.ReadAll(resp.Body)
		var out []activeEntry
		if err := json.Unmarshal(body, &out); err != nil {
			t.Fatalf("decode /active: %v (body=%q)", err, body)
		}
		return out, strings.TrimSpace(string(body))
	}

	// Простаивающий шлюз: ровно [].
	if entries, raw := getActive(); len(entries) != 0 || raw != "[]" {
		t.Fatalf("idle /active = %s, want []", raw)
	}

	// Зависший запрос к апстриму: одна запись с ожидаемыми полями.
	errc := make(chan error, 1)
	go func() {
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json",
			strings.NewReader(`{"model":"coder"}`))
		if err == nil {
			_, err = io.Copy(io.Discard, resp.Body)
			resp.Body.Close()
		}
		errc <- err
	}()

	var entries []activeEntry
	for i := 0; i < 200; i++ {
		entries, _ = getActive()
		if len(entries) == 1 {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if len(entries) != 1 {
		t.Fatalf("/active during request = %+v, want 1 entry", entries)
	}
	e := entries[0]
	if e.Role != "coder" || e.Target != "t1" || e.Model != "m1" {
		t.Errorf("entry = %+v, want role=coder target=t1 model=m1", e)
	}
	if e.ElapsedMs < 0 {
		t.Errorf("elapsed_ms = %d, want >= 0", e.ElapsedMs)
	}

	close(release)
	if err := <-errc; err != nil {
		t.Fatalf("post: %v", err)
	}
	// После завершения ответа апстрима: снова [].
	if entries, raw := getActive(); len(entries) != 0 || raw != "[]" {
		t.Fatalf("/active after request = %s, want []", raw)
	}
}

func TestLoadConfigExampleCanonical(t *testing.T) {
	path := filepath.Join("..", "..", "..", "deploy", "llm-gateway", "config.example.json")
	cfg, err := loadConfig(path)
	if err != nil {
		t.Fatalf("loadConfig(example): %v", err)
	}
	cf, ok := cfg.Targets["cf-glm-4-7-flash"]
	if !ok {
		t.Fatal("target cf-glm-4-7-flash missing")
	}
	if cf.Model != "@cf/zai-org/glm-4.7-flash" || cf.APIKeyEnv != "CLOUDFLARE_API_TOKEN" || !cf.UseProxy {
		t.Errorf("cf-glm-4-7-flash = %+v", cf)
	}
	for _, role := range []string{"scout", "architect", "reviewer", "fallback"} {
		found := false
		for _, tgt := range cfg.Roles[role] {
			if tgt.Name == "cf-glm-4-7-flash" {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("role %s missing cf-glm-4-7-flash", role)
		}
	}
	var revNames []string
	for _, tgt := range cfg.Roles["reviewer"] {
		revNames = append(revNames, tgt.Name)
	}
	if len(revNames) == 0 || revNames[0] != "cf-glm-4-7-flash" {
		t.Errorf("roles.reviewer must lead with cf-glm-4-7-flash, got %v", revNames)
	}
	if len(revNames) < 2 || revNames[len(revNames)-2] != "omlx-node1" || revNames[len(revNames)-1] != "rtx-scout" {
		t.Errorf("roles.reviewer must keep omlx-node1 immediately before rtx-scout, got %v", revNames)
	}
	for _, name := range []string{"groq-qwen3-8-27b", "groq-gpt-oss-120b", "groq-gpt-oss-20b"} {
		if got := cfg.Targets[name].MaxBodyBytes; got != 34000 {
			t.Errorf("%s max_body_bytes = %d, want 34000", name, got)
		}
	}
	for _, name := range []string{"groq-gpt-oss-120b", "groq-gpt-oss-20b"} {
		if _, ok := cfg.Targets[name]; !ok {
			t.Errorf("target %s missing", name)
		}
		inFast := false
		for _, tgt := range cfg.Roles["fast"] {
			if tgt.Name == name {
				inFast = true
				break
			}
		}
		if !inFast {
			t.Errorf("role fast missing %s", name)
		}
		for _, role := range []string{"scout", "fallback", "architect", "reviewer"} {
			for _, tgt := range cfg.Roles[role] {
				if tgt.Name == name {
					t.Errorf("role %s must not contain %s (no tool calling)", role, name)
				}
			}
		}
	}
	if got := cfg.Targets["groq-qwen3-8-27b"].MaxCompletionTokensCap; got != 16384 {
		t.Errorf("groq-qwen3-8-27b max_completion_tokens_cap = %d, want 16384", got)
	}
}
