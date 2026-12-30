// Command mcp-search is an MCP server that provides semantic search over the
// code_chunks table using embeddings from a local Ollama server.
//
// It runs over stdio and exposes a single tool, search_codebase, which embeds
// the user query with bge-m3, finds the nearest neighbours in PostgreSQL
// (pgvector) and returns the matching code chunks.
package main

import (
	"context"
	"flag"
	"fmt"
	"log/slog"
	"math"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"ai-factory/internal/codesearch"
	"ai-factory/internal/fastllm"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
)

func main() {
	gatewayDefault := "http://127.0.0.1:8318"
	if v, ok := os.LookupEnv("LLM_GATEWAY_URL"); ok {
		if v == "" || strings.EqualFold(v, "off") {
			gatewayDefault = ""
		} else {
			gatewayDefault = v
		}
	}
	ollamaURL := flag.String("ollama-url", codesearch.DefaultOllamaURL, "Ollama embeddings endpoint")
	dbURL := flag.String("database-url", codesearch.DefaultDatabaseURL, "PostgreSQL connection URL")
	llmGatewayURL := flag.String("llm-gateway-url", gatewayDefault, "LLM gateway URL for the cloud-only fast role (query expansion; empty disables)")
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

	// Short search query embedding: unlike the batch indexer, a stuck Ollama
	// call should fail fast rather than hang the MCP tool for minutes.
	embedder := codesearch.NewEmbedder(*ollamaURL, &http.Client{Timeout: 30 * time.Second})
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
		rawLimit := request.GetFloat("limit", codesearch.DefaultLimit)
		if math.IsNaN(rawLimit) || math.IsInf(rawLimit, 0) {
			rawLimit = codesearch.DefaultLimit
		}
		limit := codesearch.ClampLimit(int(rawLimit))
		// Best-effort query expansion via the cloud fast role; on any failure the
		// original query is used unchanged (fail-open).
		query = fastllm.ExpandQuery(ctx, *llmGatewayURL, query)
		embedding, err := embedder.Embed(ctx, query)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("embedding failed: %v", err)), nil
		}
		results, err := codesearch.Search(ctx, pool, embedding, repo, limit)
		if err != nil {
			return mcp.NewToolResultError(fmt.Sprintf("search failed: %v", err)), nil
		}
		return mcp.NewToolResultText(codesearch.FormatResults(results)), nil
	})
	if err := server.ServeStdio(s); err != nil {
		slog.Error("mcp-search failed", "error", err)
		os.Exit(1)
	}
}
