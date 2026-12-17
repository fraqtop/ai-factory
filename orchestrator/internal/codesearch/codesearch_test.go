package codesearch

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"
)

func TestNewEmbedderDefaults(t *testing.T) {
	e := NewEmbedder("", nil)
	if e.URL != DefaultOllamaURL {
		t.Errorf("URL = %q, want %q", e.URL, DefaultOllamaURL)
	}
	if e.Model != EmbeddingModel {
		t.Errorf("Model = %q, want %q", e.Model, EmbeddingModel)
	}
	if e.Client == nil {
		t.Error("Client = nil, want default client")
	}
}

func TestEmbed(t *testing.T) {
	embedding := make([]float32, EmbeddingDim)
	embedding[0] = 0.25
	embedding[len(embedding)-1] = -0.5

	tests := []struct {
		name       string
		status     int
		body       string
		wantErr    error
		wantErrMsg string
		want       []float32
	}{
		{
			name:   "valid response",
			status: http.StatusOK,
			body:   embeddingResponse(t, embedding),
			want:   embedding,
		},
		{
			name:       "http error",
			status:     http.StatusBadGateway,
			body:       "upstream unavailable",
			wantErrMsg: "ollama returned 502: upstream unavailable",
		},
		{
			name:    "empty response",
			status:  http.StatusOK,
			body:    `{"data":[]}`,
			wantErr: ErrNoEmbedding,
		},
		{
			name:       "wrong dimension",
			status:     http.StatusOK,
			body:       embeddingResponse(t, []float32{0.1, 0.2}),
			wantErr:    ErrUnexpectedEmbeddingDim,
			wantErrMsg: "got 2, want 1024",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodPost {
					t.Errorf("method = %s, want POST", r.Method)
				}
				if got := r.Header.Get("Content-Type"); got != "application/json" {
					t.Errorf("Content-Type = %q, want application/json", got)
				}
				var req struct {
					Model string `json:"model"`
					Input string `json:"input"`
				}
				if err := json.UnmarshalRead(r.Body, &req); err != nil {
					t.Errorf("decode request: %v", err)
				}
				if req.Model != EmbeddingModel {
					t.Errorf("model = %q, want %q", req.Model, EmbeddingModel)
				}
				if req.Input != "find parseCursor" {
					t.Errorf("input = %q, want %q", req.Input, "find parseCursor")
				}
				w.WriteHeader(tt.status)
				_, _ = w.Write([]byte(tt.body))
			}))
			defer srv.Close()

			e := NewEmbedder(srv.URL, srv.Client())
			got, err := e.Embed(t.Context(), "find parseCursor")
			if tt.wantErr != nil || tt.wantErrMsg != "" {
				if err == nil {
					t.Fatalf("Embed() error = nil, want error containing %q", tt.wantErrMsg)
				}
				if tt.wantErr != nil && !errors.Is(err, tt.wantErr) {
					t.Fatalf("Embed() error = %v, want %v", err, tt.wantErr)
				}
				if tt.wantErrMsg != "" && !strings.Contains(err.Error(), tt.wantErrMsg) {
					t.Errorf("Embed() error = %q, want substring %q", err, tt.wantErrMsg)
				}
				return
			}
			if err != nil {
				t.Fatalf("Embed() error = %v", err)
			}
			if len(got) != len(tt.want) {
				t.Fatalf("embedding length = %d, want %d", len(got), len(tt.want))
			}
			for i := range tt.want {
				if got[i] != tt.want[i] {
					t.Errorf("embedding[%d] = %v, want %v", i, got[i], tt.want[i])
				}
			}
		})
	}
}

func TestEmbedRejectsUninitializedEmbedder(t *testing.T) {
	var e *Embedder
	if _, err := e.Embed(t.Context(), "query"); err == nil {
		t.Fatal("Embed() on nil embedder returned nil error")
	}
}

func embeddingResponse(t *testing.T, embedding []float32) string {
	t.Helper()
	body, err := json.Marshal(struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}{Data: []struct {
		Embedding []float32 `json:"embedding"`
	}{{Embedding: embedding}}})
	if err != nil {
		t.Fatalf("marshal response: %v", err)
	}
	return string(body)
}

func TestClampLimit(t *testing.T) {
	tests := []struct {
		in   int
		want int
	}{
		{in: -5, want: 1},
		{in: 0, want: 1},
		{in: 1, want: 1},
		{in: 8, want: 8},
		{in: 50, want: 50},
		{in: 51, want: 50},
		{in: 1000, want: 50},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprint(tt.in), func(t *testing.T) {
			if got := ClampLimit(tt.in); got != tt.want {
				t.Errorf("ClampLimit(%d) = %d, want %d", tt.in, got, tt.want)
			}
		})
	}
}

func TestSearchValidation(t *testing.T) {
	if _, err := Search(t.Context(), nil, nil, "store", 8); err == nil {
		t.Error("Search() with nil pool returned nil error")
	}
	pool := new(pgxpool.Pool)
	if _, err := Search(t.Context(), pool, nil, "store", 8); !errors.Is(err, ErrUnexpectedEmbeddingDim) {
		t.Errorf("Search() with wrong embedding dimension error = %v, want %v", err, ErrUnexpectedEmbeddingDim)
	}
	embedding := make([]float32, EmbeddingDim)
	if _, err := Search(t.Context(), pool, embedding, "store", 0); err == nil {
		t.Error("Search() with limit 0 returned nil error")
	}
	if _, err := Search(t.Context(), pool, embedding, "store", MaxLimit+1); err == nil {
		t.Error("Search() with limit above max returned nil error")
	}
}

func TestFormatResults(t *testing.T) {
	if got := FormatResults(nil); got != "Ничего не найдено." {
		t.Errorf("FormatResults(nil) = %q, want %q", got, "Ничего не найдено.")
	}
	got := FormatResults([]Result{
		{
			RepoName:   "store",
			FilePath:   "order-service/internal/consumer/consumer.go",
			SymbolName: "OffsetTracker.seen",
			Content:    "func (t *OffsetTracker) seen(offset int64) {}",
			Similarity: 0.6571,
		},
	})
	for _, want := range []string{
		"Найдено 1 фрагмент(ов):",
		"1. [store] order-service/internal/consumer/consumer.go :: OffsetTracker.seen  (similarity: 0.6571)",
		"func (t *OffsetTracker) seen(offset int64) {}",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("FormatResults() missing %q:\n%s", want, got)
		}
	}
}
