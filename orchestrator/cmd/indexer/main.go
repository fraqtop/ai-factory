// Command indexer indexes a local repository into PostgreSQL (pgvector)
// using embeddings from a local Ollama server.
//
// It walks the given directory, extracts code chunks (top-level Go symbols
// via go/ast, or fixed-size text chunks for other file types), embeds each
// chunk with bge-m3 and UPSERTs the result into the code_chunks table.
//
// Indexing is incremental: each file is hashed with sha256 and the hash is
// stored on every chunk row. Files whose stored hash matches the current hash
// are skipped, so re-indexing an unchanged repository is nearly instant.
package main

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"flag"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	pgxvector "github.com/pgvector/pgvector-go"
)

const (
	defaultOllamaURL   = "http://127.0.0.1:11434/v1/embeddings"
	defaultDatabaseURL = "postgres://factory:factory_secret_password@localhost:5432/factory_db"
	embeddingModel     = "bge-m3"

	batchEmbedSize = 8 // chunks per Ollama request (default for --batch-size)

	defaultBatchDelay   = 150 * time.Millisecond // pause between batches (--batch-delay)
	defaultMaxFileBytes = 262144                 // 256 KiB; larger files are skipped (--max-file-bytes)

	hashWorkers = 2 // parallel read/hash/chunk workers

	chunkSize    = 1500 // runes per text chunk
	chunkOverlap = 200  // overlap between consecutive text chunks
)

var (
	indexableExts = map[string]bool{".go": true, ".proto": true, ".sql": true, ".md": true}
	skipDirs      = map[string]bool{".git": true, "vendor": true, "node_modules": true}

	errNoEmbedding = errors.New("no embedding returned")
)

// chunk is a single unit of text to be embedded and stored.
type chunk struct {
	filePath   string // repository-relative path
	symbolName string // declaration name, or chunk_N for plain-text chunks
	content    string
}

// fileIndex holds the chunks of a single file that needs (re)indexing, tagged
// with the file's content hash so every stored row shares one hash.
type fileIndex struct {
	relPath string
	hash    string
	chunks  []chunk
}

func main() {
	repo := flag.String("repo", "", "repository name (required)")
	dir := flag.String("dir", "", "path to the local repository folder (required)")
	ollamaURL := flag.String("ollama-url", defaultOllamaURL, "Ollama embeddings endpoint")
	dbURL := flag.String("database-url", defaultDatabaseURL, "PostgreSQL connection URL")
	batchSize := flag.Int("batch-size", batchEmbedSize, "chunks per Ollama embedding request")
	batchDelay := flag.Duration("batch-delay", defaultBatchDelay, "pause between consecutive embedding batches")
	maxFileBytes := flag.Int64("max-file-bytes", defaultMaxFileBytes, "skip files larger than this size in bytes")
	flag.Parse()

	if *repo == "" || *dir == "" {
		flag.Usage()
		os.Exit(2)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()

	slog.SetDefault(slog.New(slog.NewTextHandler(os.Stderr, nil)))

	if err := run(ctx, *repo, *dir, *ollamaURL, *dbURL, *batchSize, *batchDelay, *maxFileBytes); err != nil {
		slog.Error("indexer failed", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, repo, dir, ollamaURL, dbURL string, batchSize int, batchDelay time.Duration, maxFileBytes int64) error {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		return fmt.Errorf("resolve directory: %w", err)
	}

	pool, err := pgxpool.New(ctx, dbURL)
	if err != nil {
		return fmt.Errorf("connect database: %w", err)
	}
	defer pool.Close()
	if err := pool.Ping(ctx); err != nil {
		return fmt.Errorf("ping database: %w", err)
	}

	e := &embedder{
		url:    ollamaURL,
		model:  embeddingModel,
		client: &http.Client{Timeout: 5 * time.Minute},
	}

	files, err := collectFiles(absDir)
	if err != nil {
		return fmt.Errorf("collect files: %w", err)
	}
	slog.Info("repository collected", "repo", repo, "dir", absDir, "files", len(files))

	// Load the hashes already stored for this repo so unchanged files can be
	// skipped. Maps a file path to the set of hashes currently stored for it.
	stored, err := loadStoredHashes(ctx, pool, repo)
	if err != nil {
		return err
	}

	var indexed, failed int

	// Parallel read/hash/chunk phase: hashWorkers workers process the walk-ordered
	// file list into distinct slice indices, so no locking is needed. Unchanged
	// files and files over maxFileBytes are skipped (their rows survive);
	// unreadable files are counted.
	pending := buildPendingChunks(absDir, files, stored, maxFileBytes)
	skipped := int(pending.skipped)
	readFailed := int(pending.readFailed)
	filesToIndex := pending.files

	// Flatten changed chunks into a single ordered list so embeddings can be
	// batched across files. offsets[i] is the start of filesToIndex[i] chunks.
	var allChunks []chunk
	offsets := make([]int, 0, len(filesToIndex))
	for _, fi := range filesToIndex {
		offsets = append(offsets, len(allChunks))
		for _, c := range fi.chunks {
			allChunks = append(allChunks, c)
		}
	}

	// Embed in batches of batchSize chunks (batches may span files), mapping
	// results back to chunks by their position in allChunks. The batchDelay
	// pause between consecutive requests gives the OS scheduler and Docker
	// containers CPU/GPU quanta instead of saturating them.
	embeds := make([][]float32, len(allChunks))
	offset := 0
	for i, batch := range batchChunks(allChunks, batchSize) {
		if i > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(batchDelay):
			}
		}
		texts := make([]string, len(batch))
		for j, c := range batch {
			texts[j] = c.content
		}
		emb, err := e.embedBatch(ctx, texts)
		if err != nil {
			slog.Error("embed batch", "error", err)
			for j := offset; j < offset+len(batch); j++ {
				embeds[j] = nil
			}
			offset += len(batch)
			continue
		}
		copy(embeds[offset:offset+len(batch)], emb)
		offset += len(batch)
	}

	// Partition the embedded files into those whose every chunk has a valid
	// embedding (writable) and count the chunks of files that have at least one
	// missing embedding (those files are left untouched so the old rows keep
	// their hash and get re-indexed next run). offsets[i] is the start of
	// filesToIndex[i]'s chunks in the flat embeds slice.
	writable, failedChunks := planWrites(filesToIndex, embeds, offsets)

	// The keep-set is every file seen during the walk: unchanged files are
	// untouched (their rows survive) and files removed from disk are deleted by
	// the deleteStale statement below.
	keep := files
	if keep == nil {
		keep = []string{}
	}
	if len(keep) == 0 && len(stored) > 0 {
		slog.Warn("empty keep-set with existing rows; deleting all rows for repo", "repo", repo, "stored_files", len(stored))
	}

	// Write every changed file's upserts and targeted deletes in ONE
	// transaction via a single pgx.Batch, deleting stale rows last, then
	// commit. A failure rolls the whole transaction back so unchanged files
	// keep their rows.
	tx, err := pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin transaction: %w", err)
	}
	committed := false
	defer func() {
		if !committed {
			_ = tx.Rollback(ctx)
		}
	}()

	batch := &pgx.Batch{}
	indexed += queueWriteBatch(batch, repo, writable, stored, keep)

	br := tx.SendBatch(ctx, batch)
	var batchErr error
	for i := 0; i < batch.Len(); i++ {
		if _, err := br.Exec(); err != nil {
			batchErr = errors.Join(batchErr, err)
			break // the transaction aborts after the first error
		}
	}
	if batchErr == nil {
		batchErr = br.Close()
	}
	if batchErr != nil {
		return fmt.Errorf("write chunks: %w", batchErr) // defer rolls back
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit: %w", err)
	}
	committed = true
	slog.Info("indexed file", "repo", repo, "chunks", indexed)
	failed += failedChunks

	slog.Info("indexing complete", "repo", repo, "files", len(files), "chunks_indexed", indexed, "failed", failed, "files_failed", readFailed, "skipped", skipped)
	if failed > 0 || readFailed > 0 {
		return fmt.Errorf("%d chunk(s) and %d file(s) failed to index", failed, readFailed)
	}
	return nil
}

// collectFiles returns sorted, slash-separated paths of indexable files
// under root, skipping .git, vendor and node_modules directories as well as
// generated protobuf files.
func collectFiles(root string) ([]string, error) {
	var files []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if skipDirs[d.Name()] {
				return fs.SkipDir
			}
			return nil
		}
		if isGenerated(filepath.Base(path)) {
			return nil
		}
		if indexableExts[strings.ToLower(filepath.Ext(path))] {
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	slices.Sort(files)
	return files, nil
}

// isGenerated reports whether name is a generated protobuf source file.
func isGenerated(name string) bool {
	return strings.HasSuffix(name, ".pb.go") || strings.HasSuffix(name, "_grpc.pb.go")
}

// fileHash returns the hex-encoded sha256 of b.
func fileHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// isUnchanged reports whether a file is unchanged: it has at least one stored
// row and every stored row carries the current hash. A missing or NULL stored
// hash (e.g. rows indexed before hashing existed) counts as changed.
func isUnchanged(stored []string, current string) bool {
	if len(stored) == 0 {
		return false
	}
	for _, h := range stored {
		if h != current {
			return false
		}
	}
	return true
}

// chunksForFile returns the chunks for a single file: Go source is chunked by
// top-level symbol (goChunks), with a text-chunk fallback on parse error; every
// other indexable file type is chunked as plain text.
func chunksForFile(relPath string, src []byte) []chunk {
	if filepath.Ext(relPath) == ".go" {
		if chunks, err := goChunks(src, relPath); err == nil {
			return chunks
		} else {
			slog.Warn("go parse failed, falling back to text chunking", "file", relPath, "error", err)
			return textChunks(string(src), relPath)
		}
	}
	return textChunks(string(src), relPath)
}

// pendingResult holds the outcome of the parallel read/hash/chunk phase.
type pendingResult struct {
	files      []fileIndex // changed files, in walk order (collectFiles sorts)
	skipped    int64       // unchanged or oversized files
	readFailed int64       // unreadable files
}

// buildPendingChunks reads, hashes and chunks every candidate file in parallel
// using hashWorkers goroutines. Unchanged files (hash matches a stored row) are
// skipped and left untouched; files larger than maxFileBytes are skipped before
// reading to bound disk I/O and memory; unreadable files are counted. Workers
// write to distinct indices of a pre-sized slice, so no locking is needed. The
// returned files preserve walk order (collectFiles sorts).
func buildPendingChunks(absDir string, files []string, stored map[string][]string, maxFileBytes int64) pendingResult {
	results := make([]*fileIndex, len(files)) // distinct indices per worker: no lock needed
	var skipped, readFailed atomic.Int64
	jobs := make(chan int)

	var wg sync.WaitGroup
	for range hashWorkers {
		wg.Go(func() {
			for i := range jobs {
				path := filepath.Join(absDir, files[i])
				if info, err := os.Stat(path); err == nil && info.Size() > maxFileBytes {
					skipped.Add(1)
					slog.Debug("skipping oversized file", "file", files[i], "size", info.Size(), "max_file_bytes", maxFileBytes)
					continue
				}
				src, err := os.ReadFile(path)
				if err != nil {
					readFailed.Add(1)
					slog.Error("read file", "file", files[i], "error", err)
					continue
				}
				h := fileHash(src)
				if isUnchanged(stored[files[i]], h) {
					skipped.Add(1)
					continue
				}
				results[i] = &fileIndex{relPath: files[i], hash: h, chunks: chunksForFile(files[i], src)}
			}
		})
	}
	go func() {
		defer close(jobs)
		for i := range files {
			jobs <- i
		}
	}()
	wg.Wait()

	pending := pendingResult{files: make([]fileIndex, 0, len(files))}
	for _, r := range results {
		if r != nil {
			pending.files = append(pending.files, *r)
		}
	}
	pending.skipped = skipped.Load()
	pending.readFailed = readFailed.Load()
	return pending
}

// fileWrites pairs a changed file with the embeddings for each of its chunks.
type fileWrites struct {
	fi     fileIndex
	embeds [][]float32
}

// planWrites partitions pending files into those whose every chunk has a valid
// embedding (writable) and counts the chunks of files that have at least one
// missing embedding (those files are left untouched so the old rows keep their
// hash and get re-indexed next run). An embedding is invalid when it is nil or
// empty. offsets[i] is the start of filesToIndex[i]'s chunks in the flat embeds
// slice. Zero-chunk files are still writable so their stale rows (if any) are
// deleted (DELETE-only path).
func planWrites(pending []fileIndex, embeds [][]float32, offsets []int) ([]fileWrites, int) {
	var writable []fileWrites
	failedChunks := 0
	for i, fi := range pending {
		start, end := offsets[i], offsets[i]+len(fi.chunks)
		fileEmbeds := embeds[start:end]
		if len(fi.chunks) == 0 {
			writable = append(writable, fileWrites{fi: fi, embeds: nil})
			continue
		}
		missing := false
		for _, e := range fileEmbeds {
			if e == nil || len(e) == 0 {
				missing = true
				break
			}
		}
		if missing {
			failedChunks += len(fi.chunks)
			continue
		}
		writable = append(writable, fileWrites{fi: fi, embeds: fileEmbeds})
	}
	return writable, failedChunks
}

// batchChunks splits chunks into consecutive groups of at most batchSize.
func batchChunks(chunks []chunk, batchSize int) [][]chunk {
	if batchSize <= 0 {
		batchSize = batchEmbedSize
	}
	var batches [][]chunk
	for i := 0; i < len(chunks); i += batchSize {
		end := min(i+batchSize, len(chunks))
		batches = append(batches, chunks[i:end])
	}
	return batches
}

// goChunks extracts every top-level func and type (including interfaces)
// declaration from a Go source file as a separate chunk.
func goChunks(src []byte, relPath string) ([]chunk, error) {
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, relPath, src, parser.ParseComments)
	if err != nil {
		return nil, err
	}

	var chunks []chunk
	for _, decl := range f.Decls {
		switch d := decl.(type) {
		case *ast.FuncDecl:
			name := d.Name.Name
			if recv := receiverName(d.Recv); recv != "" {
				name = recv + "." + name
			}
			chunks = append(chunks, declChunk(fset, src, relPath, name, d.Pos(), d.End()))
		case *ast.GenDecl:
			for _, spec := range d.Specs {
				ts, ok := spec.(*ast.TypeSpec)
				if !ok { // skip imports and var/const declarations
					continue
				}
				chunks = append(chunks, declChunk(fset, src, relPath, ts.Name.Name, ts.Pos(), ts.End()))
			}
		}
	}
	return chunks, nil
}

// receiverName returns the receiver type name of a method, or "" for plain functions.
func receiverName(recv *ast.FieldList) string {
	if recv == nil || len(recv.List) == 0 {
		return ""
	}
	var expr ast.Expr = recv.List[0].Type
	if star, ok := expr.(*ast.StarExpr); ok {
		expr = star.X
	}
	if id, ok := expr.(*ast.Ident); ok {
		return id.Name
	}
	return ""
}

// declChunk slices the original source of a declaration out of src.
func declChunk(fset *token.FileSet, src []byte, relPath, name string, pos, end token.Pos) chunk {
	start := fset.Position(pos).Offset
	stop := fset.Position(end).Offset
	return chunk{filePath: relPath, symbolName: name, content: string(src[start:stop])}
}

// textChunks splits content into chunks of ~chunkSize runes with chunkOverlap
// overlap. Symbol names are chunk_N so that UPSERT stays idempotent.
func textChunks(content, relPath string) []chunk {
	runes := []rune(content)
	if len(runes) == 0 {
		return nil
	}

	step := chunkSize - chunkOverlap
	var chunks []chunk
	for i := 0; i < len(runes); i += step {
		end := min(i+chunkSize, len(runes))
		chunks = append(chunks, chunk{
			filePath:   relPath,
			symbolName: fmt.Sprintf("chunk_%d", len(chunks)),
			content:    string(runes[i:end]),
		})
		if end == len(runes) {
			break
		}
	}
	return chunks
}

// embedder calls an OpenAI-compatible embeddings endpoint.
type embedder struct {
	url    string
	model  string
	client *http.Client
}

type embeddingsRequest struct {
	Model string   `json:"model"`
	Input []string `json:"input"`
}

type embedDataItem struct {
	Index     *int      `json:"index"`
	Embedding []float32 `json:"embedding"`
}

type embeddingsResponse struct {
	Data []embedDataItem `json:"data"`
}

// mapEmbeddings maps a batch response back to one embedding per input text.
// Ollama returns embeddings positionally; some OpenAI-compatible servers return
// an explicit per-item index, which is used when present. A length mismatch,
// out-of-range, or duplicate index is treated as an error rather than a silent
// misalignment.
func mapEmbeddings(data []embedDataItem, n int) ([][]float32, error) {
	if len(data) != n {
		return nil, fmt.Errorf("response has %d embeddings, expected %d", len(data), n)
	}
	results := make([][]float32, n)
	seen := make([]bool, n)
	for i, d := range data {
		idx := i
		if d.Index != nil {
			idx = *d.Index
		}
		if idx < 0 || idx >= n {
			return nil, fmt.Errorf("embedding index %d out of range [0, %d)", idx, n)
		}
		if seen[idx] {
			return nil, fmt.Errorf("duplicate embedding index %d", idx)
		}
		seen[idx] = true
		results[idx] = d.Embedding
	}
	return results, nil
}

// embedBatch embeds texts in a single request, returning one embedding per
// input text in order. Ollama returns embeddings positionally; some
// OpenAI-compatible servers include an explicit per-item index, which is used
// when present.
func (e *embedder) embedBatch(ctx context.Context, texts []string) ([][]float32, error) {
	body, err := json.Marshal(embeddingsRequest{Model: e.model, Input: texts})
	if err != nil {
		return nil, fmt.Errorf("marshal request: %w", err)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, e.url, bytes.NewReader(body))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")

	resp, err := e.client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("ollama request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("ollama returned %d: %s", resp.StatusCode, bytes.TrimSpace(b))
	}

	var out embeddingsResponse
	if err := json.UnmarshalRead(resp.Body, &out); err != nil {
		return nil, fmt.Errorf("decode response: %w", err)
	}
	return mapEmbeddings(out.Data, len(texts))
}

const upsertSQL = `
INSERT INTO code_chunks (repo_name, file_path, symbol_name, content, content_hash, embedding)
VALUES ($1, $2, $3, $4, $5, $6)
ON CONFLICT (repo_name, file_path, symbol_name) DO UPDATE SET
	content    = EXCLUDED.content,
	embedding  = EXCLUDED.embedding,
	content_hash = EXCLUDED.content_hash,
	updated_at = NOW()`

// tuneTxSQL speeds up HNSW graph insertion by building it in memory and drops
// per-commit WAL fsync waits. SET LOCAL scopes both settings to the indexer's
// write transaction only.
var tuneTxSQL = []string{
	`SET LOCAL maintenance_work_mem = '256MB'`,
	`SET LOCAL synchronous_commit = off`,
}

const (
	deleteFileSQL        = `DELETE FROM code_chunks WHERE repo_name = $1 AND file_path = $2`
	deleteGoneSymbolsSQL = `DELETE FROM code_chunks WHERE repo_name = $1 AND file_path = $2 AND symbol_name <> ALL($3::text[])`
	deleteStaleSQL       = `DELETE FROM code_chunks WHERE repo_name = $1 AND file_path <> ALL($2::text[])`
)

// queryQueue abstracts pgx.Batch.Queue so the write batch can be unit-tested
// with a recorder. The signature mirrors pgx.Batch.Queue (including its return
// type) so *pgx.Batch satisfies it.
type queryQueue interface {
	Queue(sql string, args ...any) *pgx.QueuedQuery
}

// queueWriteBatch queues the transaction tuning statements, then for every
// writable file its upserts plus a targeted delete of symbols that disappeared
// or were renamed (a full file delete when the file is now empty), and finally
// the stale-file delete. It returns the number of chunks indexed.
func queueWriteBatch(q queryQueue, repo string, writable []fileWrites, stored map[string][]string, keep []string) int {
	for _, stmt := range tuneTxSQL {
		q.Queue(stmt)
	}
	indexed := 0
	for _, fw := range writable {
		if len(fw.fi.chunks) == 0 && len(stored[fw.fi.relPath]) == 0 {
			continue // parity with existing zero-chunk skip
		}
		if len(fw.fi.chunks) == 0 {
			q.Queue(deleteFileSQL, repo, fw.fi.relPath) // empty file: clear all its rows
		} else {
			for j, c := range fw.fi.chunks {
				q.Queue(upsertSQL, repo, c.filePath, c.symbolName, c.content, fw.fi.hash, pgxvector.NewVector(fw.embeds[j]))
			}
			symbolNames := make([]string, len(fw.fi.chunks))
			for j, c := range fw.fi.chunks {
				symbolNames[j] = c.symbolName
			}
			q.Queue(deleteGoneSymbolsSQL, repo, fw.fi.relPath, symbolNames)
		}
		indexed += len(fw.fi.chunks)
	}
	q.Queue(deleteStaleSQL, repo, keep) // deleteStale last, same tx
	return indexed
}

// loadStoredHashes returns, for the given repo, the set of content hashes
// currently stored per file path.“
func loadStoredHashes(ctx context.Context, pool *pgxpool.Pool, repo string) (map[string][]string, error) {
	rows, err := pool.Query(ctx, `SELECT file_path, content_hash FROM code_chunks WHERE repo_name = $1`, repo)
	if err != nil {
		return nil, fmt.Errorf("load stored hashes: %w", err)
	}
	defer rows.Close()

	stored := map[string][]string{}
	for rows.Next() {
		var path string
		var hash *string // NULL content_hash arrives as nil
		if err := rows.Scan(&path, &hash); err != nil {
			return nil, fmt.Errorf("scan stored hash: %w", err)
		}
		if hash == nil {
			stored[path] = append(stored[path], "")
		} else {
			stored[path] = append(stored[path], *hash)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate stored hashes: %w", err)
	}
	return stored, nil
}
