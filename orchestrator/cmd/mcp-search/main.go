// Command mcp-search is an MCP server that provides semantic search over the
// code_chunks table using embeddings from a local Ollama server.
//
// It runs over stdio and exposes a single tool, search_codebase, which embeds
// the user query with bge-m3, finds the nearest neighbours in PostgreSQL
// (pgvector) and returns the matching code chunks.
package main

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	pgxvector "github.com/pgvector/pgvector-go"
)

const (
	defaultOllamaURL   = "http://127.0.0.1:11434/v1/embeddings"
	defaultDatabaseURL = "postgres://factory:factory_secret_password@localhost:5432/factory_db"
	embeddingModel     = "bge-m3"
	embeddingDim       = 1024
	defaultLimit       = 8
)

func main() {
	ollamaURL := flag.String("ollama-url", defaultOllamaURL, "Ollama embeddings endpoint")
	dbURL := flag.String("database-url", defaultDatabaseURL, "PostgreSQL connection URL")
	flag.Parse()

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	cfg, err := pgxpool.ParseConfig(*dbURL)
	if err != nil {
		slog.Error("parse database config", "error", err)
		os.Exit(1)
	}
	// Economical limits for constrained-RAM environments: cap the pool and let
	// idle connections drain after a minute so PostgreSQL holds no extra memory.
	cfg.MaxConns = 4
	cfg.MinConns = 0
	cfg.MaxConnIdleTime = 1 * time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		slog.Error("create connection pool", "error", err)
		os.Exit(1)
	}
	defer pool.Close()

	if err := pool.Ping(ctx); err != nil {
		slog.Error("ping database", "error", err)
		os.Exit(1)
	}

	client := &http.Client{Timeout: 5 * time.Minute}

	s := server.NewMCPServer("code-search", "1.0.0")
	tool := mcp.NewTool("search_codebase",
		mcp.WithDescription("Семантический поиск по фрагментам кода в базе code_chunks. Принимает запрос на русском или английском, эмбеддит его через bge-m3 и возвращает наиболее релевантные фрагменты с оценкой сходства."),
		mcp.WithString("query", mcp.Required(), mcp.Description("Поисковый запрос на русском или английском.")),
		mcp.WithString("repo", mcp.Description("Имя репозитория для фильтрации результатов (опционально).")),
		mcp.WithNumber("limit", mcp.Description("Максимальное количество результатов (по умолчанию 8).")),
	)
	s.AddTool(tool, func(ctx context.Context, request mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		query, err := request.RequireString("query")
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("missing or invalid \"query\": %v", err)), nil
		}
		repo := request.GetString("repo", "")
		limit := int(request.GetFloat("limit", defaultLimit))
		if limit <= 0 {
			limit = 1
		}
		if limit > 50 {
			limit = 50
		}

		embedding, err := embed(ctx, client, *ollamaURL, embeddingModel, query)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("embedding failed: %v", err)), nil
		}

		results, err := search(ctx, pool, embedding, repo, limit)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("search failed: %v", err)), nil
		}
		return mcp.NewToolResultText(formatResults(repo, results)), nil
	})

	if err := server.ServeStdio(s); err != nil {
		slog.Error("mcp-search failed", "error", err)
		os.Exit(1)
	}
}

// embed returns the bge-m3 embedding for text via an OpenAI-compatible endpoint.
func embed(ctx context.Context, client *http.Client, url, model, text string) ([]float32, error) {
	body, err := json.Marshal(struct {
		Model string `json:"model"`
		Input string `json:"input"`
	}{Model: model, Input: text})
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := client.Do(req)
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
		return nil, fmt.Errorf("ollama returned no embedding")
	}
	if got := len(out.Data[0].Embedding); got != embeddingDim {
		return nil, fmt.Errorf("unexpected embedding dimension: got %d, want %d", got, embeddingDim)
	}
	return out.Data[0].Embedding, nil
}

// search runs the nearest-neighbour query over code_chunks. When repo is empty
// the repository filter is omitted.
func search(ctx context.Context, pool *pgxpool.Pool, embedding []float32, repo string, limit int) ([]searchResult, error) {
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

	var results []searchResult
	for rows.Next() {
		var r searchResult
		if err := rows.Scan(&r.RepoName, &r.FilePath, &r.SymbolName, &r.Content, &r.Similarity); err != nil {
			return nil, fmt.Errorf("scan: %w", err)
		}
		results = append(results, r)
	}
	return results, rows.Err()
}

type searchResult struct {
	RepoName   string
	FilePath   string
	SymbolName string
	Content    string
	Similarity float64
}

// formatResults renders the search results as human-readable text.
func formatResults(repo string, results []searchResult) string {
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
