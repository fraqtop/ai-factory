package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func newTestGateway(t *testing.T, cfg Config) *gateway {
	t.Helper()
	applyDefaults(&cfg)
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

func TestNoRetryOn400(t *testing.T) {
	var hits int
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusBadRequest)
		io.WriteString(w, `{"error":"bad request"}`)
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
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("status = %d, want 400", resp.StatusCode)
	}
	if hits != 1 {
		t.Errorf("upstream hits = %d, want 1 (no retry)", hits)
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
