// Command eval-search measures code-search retrieval quality against a golden
// dataset of queries and expected affected files.
package main

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"ai-factory/internal/codesearch"

	"github.com/jackc/pgx/v5/pgxpool"
)

type config struct {
	datasetPath string
	ollamaURL   string
	databaseURL string
	limit       int
	depth       int
	format      string
	verbose     bool
}

func main() {
	fs := flag.NewFlagSet("eval-search", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	datasetPath := fs.String("dataset", "", "path to evaluation dataset JSON (required)")
	ollamaURL := fs.String("ollama-url", codesearch.DefaultOllamaURL, "Ollama embeddings endpoint")
	databaseURL := fs.String("database-url", codesearch.DefaultDatabaseURL, "PostgreSQL connection URL")
	limit := fs.Int("limit", codesearch.DefaultLimit, "evaluated result window in chunks (1-50)")
	depth := fs.Int("depth", codesearch.MaxLimit, "number of chunks fetched for ceiling recall (limit-50)")
	format := fs.String("format", "text", "output format: text or json")
	verbose := fs.Bool("verbose", false, "include per-task queries and top results in text output")
	if err := fs.Parse(os.Args[1:]); err != nil {
		os.Exit(2)
	}
	if *datasetPath == "" {
		fs.Usage()
		os.Exit(2)
	}

	cfg := config{
		datasetPath: *datasetPath,
		ollamaURL:   *ollamaURL,
		databaseURL: *databaseURL,
		limit:       *limit,
		depth:       *depth,
		format:      *format,
		verbose:     *verbose,
	}
	if cfg.limit < 1 || cfg.limit > codesearch.MaxLimit {
		fmt.Fprintf(os.Stderr, "eval-search: limit must be between 1 and %d, got %d\n", codesearch.MaxLimit, cfg.limit)
		os.Exit(2)
	}
	if cfg.depth < cfg.limit || cfg.depth > codesearch.MaxLimit {
		fmt.Fprintf(os.Stderr, "eval-search: depth must be between limit (%d) and %d, got %d\n", cfg.limit, codesearch.MaxLimit, cfg.depth)
		os.Exit(2)
	}
	if cfg.format != "text" && cfg.format != "json" {
		fmt.Fprintf(os.Stderr, "eval-search: unsupported format %q (want text or json)\n", cfg.format)
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, cfg, os.Stdout); err != nil {
		fmt.Fprintf(os.Stderr, "eval-search: %v\n", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config, out io.Writer) error {
	ds, err := LoadDataset(cfg.datasetPath)
	if err != nil {
		return err
	}
	pool, err := pgxpool.New(ctx, cfg.databaseURL)
	if err != nil {
		return fmt.Errorf("connect database: %w", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping database: %w", err)
	}
	indexedFiles, err := loadIndexedFiles(ctx, pool, ds.Repo)
	if err != nil {
		return err
	}
	embedder := codesearch.NewEmbedder(cfg.ollamaURL, &http.Client{Timeout: 5 * time.Minute})
	ev, err := Evaluate(ctx, ds, indexedFiles, cfg.limit, cfg.depth, func(ctx context.Context, query string) ([]codesearch.Result, error) {
		embedding, err := embedder.Embed(ctx, query)
		if err != nil {
			return nil, fmt.Errorf("embed query: %w", err)
		}
		results, err := codesearch.Search(ctx, pool, embedding, ds.Repo, cfg.depth)
		if err != nil {
			return nil, fmt.Errorf("search: %w", err)
		}
		return results, nil
	})
	if err != nil {
		return err
	}
	switch cfg.format {
	case "text":
		_, err = io.WriteString(out, FormatText(ev, cfg.verbose))
		return err
	case "json":
		return writeJSON(out, ev)
	default:
		return fmt.Errorf("unsupported format %q", cfg.format)
	}
}

func loadIndexedFiles(ctx context.Context, pool *pgxpool.Pool, repo string) (map[string]struct{}, error) {
	rows, err := pool.Query(ctx, `SELECT DISTINCT file_path FROM code_chunks WHERE repo_name = $1 ORDER BY file_path`, repo)
	if err != nil {
		return nil, fmt.Errorf("load indexed files: %w", err)
	}
	defer rows.Close()
	files := make(map[string]struct{})
	for rows.Next() {
		var file string
		if err := rows.Scan(&file); err != nil {
			return nil, fmt.Errorf("scan indexed file: %w", err)
		}
		files[file] = struct{}{}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate indexed files: %w", err)
	}
	if len(files) == 0 {
		return nil, fmt.Errorf("repository %q has no indexed files", repo)
	}
	return files, nil
}

func writeJSON(out io.Writer, ev Evaluation) error {
	data, err := json.Marshal(ev, jsontext.WithIndent("  "))
	if err != nil {
		return fmt.Errorf("encode JSON: %w", err)
	}
	if _, err := out.Write(data); err != nil {
		return fmt.Errorf("write JSON: %w", err)
	}
	if _, err := io.WriteString(out, "\n"); err != nil {
		return fmt.Errorf("write JSON newline: %w", err)
	}
	return nil
}
