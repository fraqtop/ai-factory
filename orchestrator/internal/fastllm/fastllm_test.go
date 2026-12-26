package fastllm_test

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"ai-factory/internal/fastllm"
)

func jsonResponse(t *testing.T, status int, body string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = io.WriteString(w, body)
	}))
}

func TestCallDisabledEmptyURL(t *testing.T) {
	got, ok := fastllm.Call(context.Background(), "", "sys", "prompt")
	if ok || got != fastllm.DeterministicDefault {
		t.Fatalf("Call(empty) = (%q, %v), want (%q, false)", got, ok, fastllm.DeterministicDefault)
	}
}

func TestCallNon2xx(t *testing.T) {
	srv := jsonResponse(t, http.StatusBadGateway, `{"error":"boom"}`)
	defer srv.Close()
	got, ok := fastllm.Call(context.Background(), srv.URL, "sys", "prompt")
	if ok || got != fastllm.DeterministicDefault {
		t.Fatalf("Call(502) = (%q, %v), want (%q, false)", got, ok, fastllm.DeterministicDefault)
	}
}

func TestCallEmptyContent(t *testing.T) {
	// Valid JSON but no content in any choice.
	srv := jsonResponse(t, http.StatusOK, `{"choices":[{"message":{"content":""}}]}`)
	defer srv.Close()
	got, ok := fastllm.Call(context.Background(), srv.URL, "sys", "prompt")
	if ok || got != fastllm.DeterministicDefault {
		t.Fatalf("Call(empty content) = (%q, %v), want (%q, false)", got, ok, fastllm.DeterministicDefault)
	}
}

func TestCallMalformedJSON(t *testing.T) {
	srv := jsonResponse(t, http.StatusOK, `{not json`)
	defer srv.Close()
	if _, ok := fastllm.Call(context.Background(), srv.URL, "sys", "prompt"); ok {
		t.Fatal("Call(malformed) = ok=true, want false")
	}
}

func TestCallSuccessMessage(t *testing.T) {
	srv := jsonResponse(t, http.StatusOK, `{"choices":[{"message":{"role":"assistant","content":"hello world"}}]}`)
	defer srv.Close()
	got, ok := fastllm.Call(context.Background(), srv.URL, "sys", "prompt")
	if !ok || got != "hello world" {
		t.Fatalf("Call = (%q, %v), want (hello world, true)", got, ok)
	}
}

func TestCallDeltaFallback(t *testing.T) {
	// Non-streaming body carrying delta content should still be read.
	srv := jsonResponse(t, http.StatusOK, `{"choices":[{"delta":{"content":"from delta"}}]}`)
	defer srv.Close()
	got, ok := fastllm.Call(context.Background(), srv.URL, "sys", "prompt")
	if !ok || got != "from delta" {
		t.Fatalf("Call(delta) = (%q, %v), want (from delta, true)", got, ok)
	}
}

func TestCallSendsFastRoleNoToolsLowTemp(t *testing.T) {
	var (
		gotModel    string
		gotHasTools bool
		gotTemp     float64
		body        []byte
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ = io.ReadAll(r.Body)
		var req struct {
			Model       string  `json:"model"`
			Temperature float64 `json:"temperature"`
			Tools       *[]any  `json:"tools"`
		}
		_ = json.Unmarshal(body, &req)
		gotModel = req.Model
		gotHasTools = req.Tools != nil
		gotTemp = req.Temperature
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer srv.Close()

	if _, ok := fastllm.Call(context.Background(), srv.URL, "", "prompt"); !ok {
		t.Fatal("Call = ok=false, want true")
	}
	if gotModel != "fast" {
		t.Errorf("model = %q, want %q", gotModel, "fast")
	}
	if gotHasTools {
		t.Error("request included a tools field; fast role must omit it")
	}
	if gotTemp != fastllm.Temperature {
		t.Errorf("temperature = %v, want %v", gotTemp, fastllm.Temperature)
	}
}

func TestCallBodyStaysUnderCap(t *testing.T) {
	var maxBody int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		if len(b) > maxBody {
			maxBody = len(b)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"ok"}}]}`)
	}))
	defer srv.Close()

	big := strings.Repeat("x", 60000)
	got, ok := fastllm.Call(context.Background(), srv.URL, "sys", big)
	if !ok || got != "ok" {
		t.Fatalf("Call(big) = (%q, %v), want (ok, true)", got, ok)
	}
	if maxBody > fastllm.MaxRequestBodyBytes {
		t.Errorf("request body %d bytes exceeds cap %d", maxBody, fastllm.MaxRequestBodyBytes)
	}
}

func TestCallTimeout(t *testing.T) {
	orig := fastllm.Timeout
	fastllm.Timeout = 200 * time.Millisecond
	defer func() { fastllm.Timeout = orig }()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(500 * time.Millisecond)
		_, _ = io.WriteString(w, `{"choices":[{"message":{"content":"late"}}]}`)
	}))
	defer srv.Close()

	start := time.Now()
	if _, ok := fastllm.Call(context.Background(), srv.URL, "sys", "prompt"); ok {
		t.Fatal("Call(slow) = ok=true, want false (deadline must fail open)")
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("Call blocked %.3fs, ignoring the helper deadline", elapsed.Seconds())
	}
}

func TestExpandQueryReturnsOriginalOnFailure(t *testing.T) {
	srv := jsonResponse(t, http.StatusBadGateway, `{"error":"boom"}`)
	defer srv.Close()
	const q = "existing terms"
	if got := fastllm.ExpandQuery(context.Background(), srv.URL, q); got != q {
		t.Fatalf("ExpandQuery(failure) = %q, want unchanged %q", got, q)
	}
}

func TestExpandQueryReturnsOriginalWhenDisabled(t *testing.T) {
	if got := fastllm.ExpandQuery(context.Background(), "", "terms"); got != "terms" {
		t.Fatalf("ExpandQuery(disabled) = %q, want unchanged", got)
	}
}

func TestExpandQuerySuccess(t *testing.T) {
	srv := jsonResponse(t, http.StatusOK, `{"choices":[{"message":{"content":"terms one, terms two"}}]}`)
	defer srv.Close()
	got := fastllm.ExpandQuery(context.Background(), srv.URL, "terms one")
	if got != "terms one, terms two" {
		t.Fatalf("ExpandQuery = %q, want %q", got, "terms one, terms two")
	}
}
