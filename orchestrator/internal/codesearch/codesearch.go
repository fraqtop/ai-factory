// Package codesearch contains the embedding and pgvector retrieval logic shared
// by the code-search MCP server and the retrieval evaluation harness.
package codesearch

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	pgxvector "github.com/pgvector/pgvector-go"
)

const (
	DefaultOllamaURL   = "http://127.0.0.1:11434/v1/embeddings"
	DefaultDatabaseURL = "postgres://factory:factory_secret_password@localhost:5432/factory_db"
	EmbeddingModel     = "bge-m3"
	EmbeddingDim       = 1024
	DefaultLimit       = 8
	MaxLimit           = 50
)

// ErrNoEmbedding is returned when the embedding endpoint succeeds but supplies
// no vector for the input text.
var ErrNoEmbedding = errors.New("no embedding returned")

// ErrUnexpectedEmbeddingDim is returned when the embedding vector does not match
// the dimension of the code_chunks.embedding column.
var ErrUnexpectedEmbeddingDim = errors.New("unexpected embedding dimension")

// Embedder calls an OpenAI-compatible embeddings endpoint.
type Embedder struct {
	URL    string
	Model  string
	Client *http.Client
}

// NewEmbedder returns an Embedder with sensible defaults filled in.
func NewEmbedder(url string, client *http.Client) *Embedder {
	if url == "" {
		url = DefaultOllamaURL
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Minute}
	}
	return &Embedder{
		URL:    url,
		Model:  EmbeddingModel,
		Client: client,
	}
}

// Embed returns the embedding for text.
func (e *Embedder) Embed(ctx context.Context, text string) ([]float32, error) {
	if e == nil || e.Client == nil {
		return nil, errors.New("embedder is not initialized")
	}
	body, err := json.Marshal(struct {
		Model string `json:"model"`
		Input string `json:"input"`
	}{Model: e.Model, Input: text})
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.URL, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.Client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ollama request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("ollama returned %d: %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var out struct {
		Data []struct {
			Embedding []float32 `json:"embedding"`
		} `json:"data"`
	}
	if err := json.UnmarshalRead(resp.Body, &out); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	if len(out.Data) == 0 || len(out.Data[0].Embedding) == 0 {
		return nil, ErrNoEmbedding
	}
	if got := len(out.Data[0].Embedding); got != EmbeddingDim {
		return nil, fmt.Errorf("%w: got %d, want %d", ErrUnexpectedEmbeddingDim, got, EmbeddingDim)
	}
	return out.Data[0].Embedding, nil
}

// Result is a single code chunk returned by a similarity search.
type Result struct {
	RepoName   string
	FilePath   string
	SymbolName string
	Content    string
	Similarity float64
}

// Search runs the nearest-neighbour query over code_chunks. When repo is empty
// the repository filter is omitted. limit must be between 1 and MaxLimit.
func Search(ctx context.Context, pool *pgxpool.Pool, embedding []float32, repo string, limit int) ([]Result, error) {
	if pool == nil {
		return nil, errors.New("search pool is nil")
	}
	if limit < 1 || limit > MaxLimit {
		return nil, fmt.Errorf("search limit must be between 1 and %d, got %d", MaxLimit, limit)
	}
	if len(embedding) != EmbeddingDim {
		return nil, fmt.Errorf("%w: got %d, want %d", ErrUnexpectedEmbeddingDim, len(embedding), EmbeddingDim)
	}
	var (
		sql  string
		args []any
	)
	if repo != "" {
		sql = `SELECT repo_name, file_path, symbol_name, content, 1 - (embedding <=> $1) AS similarity
FROM code_chunks
WHERE repo_name = $2
ORDER BY embedding <=> $1
LIMIT $3`
		args = []any{pgxvector.NewVector(embedding), repo, limit}
	} else {
		sql = `SELECT repo_name, file_path, symbol_name, content, 1 - (embedding <=> $1) AS similarity
FROM code_chunks
ORDER BY embedding <=> $1
LIMIT $2`
		args = []any{pgxvector.NewVector(embedding), limit}
	}
	rows, err := pool.Query(ctx, sql, args...)
	if err != nil {
		return nil, fmt.Errorf("query: %w", err)
	}
	defer rows.Close()
	results := make([]Result, 0, limit)
	for rows.Next() {
		var r Result
		if err := rows.Scan(&r.RepoName, &r.FilePath, &r.SymbolName, &r.Content, &r.Similarity); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		results = append(results, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate results: %w", err)
	}
	return results, nil
}

// ClampLimit applies the MCP tool's limit policy: non-positive limits become 1
// and limits above MaxLimit are capped at MaxLimit.
func ClampLimit(limit int) int {
	return max(1, min(limit, MaxLimit))
}

// FormatResults renders the search results as human-readable text for the MCP tool.
func FormatResults(results []Result) string {
	if len(results) == 0 {
		return "Ничего не найдено."
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Найдено %d фрагмент(ов):\n\n", len(results))
	for i, r := range results {
		fmt.Fprintf(&b, "%d. [%s] %s :: %s  (similarity: %.4f)\n", i+1, r.RepoName, r.FilePath, r.SymbolName, r.Similarity)
		b.WriteString(r.Content)
		b.WriteString("\n\n")
	}
	return b.String()
}
