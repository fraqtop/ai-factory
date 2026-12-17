package main

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"go/ast"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"
)

func TestIsGenerated(t *testing.T) {
	tests := []struct {
		name string
		want bool
	}{
		{"main.go", false},
		{"service.proto", false},
		{"schema.sql", false},
		{"notes.md", false},
		{"api.pb.go", true},
		{"api_grpc.pb.go", true},
		{"grpc.pb.go", true},
		// A bare "pb.go" has no leading dot, so it is not a generated suffix.
		{"pb.go", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := isGenerated(tt.name); got != tt.want {
				t.Errorf("isGenerated(%q) = %v, want %v", tt.name, got, tt.want)
			}
		})
	}
}

func TestFileHash(t *testing.T) {
	data := []byte("hello world\n")
	sum := sha256.Sum256(data)
	want := hex.EncodeToString(sum[:])

	if got := fileHash(data); got != want {
		t.Errorf("fileHash = %q, want %q", got, want)
	}
	if got := fileHash(nil); got == "" {
		t.Error("fileHash(nil) returned empty string")
	}
	if fileHash([]byte("a")) == fileHash([]byte("b")) {
		t.Error("fileHash produced equal hashes for different input")
	}
	if fileHash([]byte("same")) != fileHash([]byte("same")) {
		t.Error("fileHash produced different hashes for identical input")
	}
}

func TestBatchChunks(t *testing.T) {
	makeChunks := func(n int) []chunk {
		var cs []chunk
		for i := range n {
			cs = append(cs, chunk{symbolName: fmt.Sprintf("c%d", i)})
		}
		return cs
	}

	// Exact multiple of the batch size.
	got := batchChunks(makeChunks(16), 16)
	if len(got) != 1 {
		t.Fatalf("want 1 batch, got %d", len(got))
	}
	if len(got[0]) != 16 {
		t.Errorf("want 16 in batch, got %d", len(got[0]))
	}

	// Non-multiple: two full batches and a remainder, order preserved.
	got = batchChunks(makeChunks(37), 16)
	if len(got) != 3 {
		t.Fatalf("want 3 batches, got %d", len(got))
	}
	if len(got[0]) != 16 || len(got[1]) != 16 || len(got[2]) != 5 {
		t.Errorf("unexpected batch sizes: %d %d %d", len(got[0]), len(got[1]), len(got[2]))
	}
	if got[2][0].symbolName != "c32" || got[2][4].symbolName != "c36" {
		t.Errorf("chunk-to-batch mapping not order-preserving: %q %q", got[2][0].symbolName, got[2][4].symbolName)
	}

	// Empty input yields no batches.
	if got := batchChunks(nil, 16); len(got) != 0 {
		t.Errorf("empty input should yield no batches, got %d", len(got))
	}

	// Non-positive batch size falls back to the default (batchEmbedSize = 8).
	got = batchChunks(makeChunks(20), 0)
	if len(got) != 3 || len(got[0]) != 8 || len(got[1]) != 8 || len(got[2]) != 4 {
		t.Errorf("default batch size wrong: %d batches", len(got))
	}
}

func TestBatchChunksPreservesContent(t *testing.T) {
	in := []chunk{{content: "a"}, {content: "b"}, {content: "c"}, {content: "d"}, {content: "e"}}
	got := batchChunks(in, 2)
	want := [][]chunk{{{content: "a"}, {content: "b"}}, {{content: "c"}, {content: "d"}}, {{content: "e"}}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("batchChunks = %#v, want %#v", got, want)
	}
}

func TestIsUnchanged(t *testing.T) {
	if isUnchanged(nil, "abc") {
		t.Error("no stored rows should be treated as changed")
	}
	if !isUnchanged([]string{"abc", "abc"}, "abc") {
		t.Error("all stored hashes equal should be unchanged")
	}
	if isUnchanged([]string{"abc", "def"}, "abc") {
		t.Error("a differing stored hash should be changed")
	}
	// A NULL stored hash arrives as the empty string from SQL.
	if isUnchanged([]string{""}, "abc") {
		t.Error("a NULL stored hash should be treated as changed")
	}
}

// TestIsUnchangedMultipleRows exercises the "all stored rows must match" rule
// across several rows for the same file path (a file with many chunks stores
// one hash per row).
func TestIsUnchangedMultipleRows(t *testing.T) {
	stored := []string{"h1", "h1", "h1"}
	if !isUnchanged(stored, "h1") {
		t.Error("three equal stored hashes should be unchanged")
	}
	if isUnchanged(stored, "h2") {
		t.Error("a different current hash should be changed")
	}
}

func TestMapEmbeddings(t *testing.T) {
	idx := func(i int) *int { return &i }

	// Positional mapping when no indices are present.
	got, err := mapEmbeddings([]embedDataItem{
		{Embedding: []float32{1}},
		{Embedding: []float32{2}},
		{Embedding: []float32{3}},
	}, 3)
	if err != nil {
		t.Fatalf("positional: %v", err)
	}
	for i, w := range []float32{1, 2, 3} {
		if got[i][0] != w {
			t.Errorf("positional[%d] = %v, want %v", i, got[i][0], w)
		}
	}

	// Explicit index reorders results to match: data indices [2,0,1] -> [1,2,0].
	got, err = mapEmbeddings([]embedDataItem{
		{Index: idx(2), Embedding: []float32{0}},
		{Index: idx(0), Embedding: []float32{1}},
		{Index: idx(1), Embedding: []float32{2}},
	}, 3)
	if err != nil {
		t.Fatalf("indexed: %v", err)
	}
	want := []float32{1, 2, 0}
	for i, w := range want {
		if got[i][0] != w {
			t.Errorf("indexed[%d] = %v, want %v", i, got[i][0], w)
		}
	}

	tests := []struct {
		name    string
		data    []embedDataItem
		n       int
		wantErr bool
	}{
		{"too few", []embedDataItem{{Embedding: []float32{1}}, {Embedding: []float32{2}}}, 3, true},
		{"too many", []embedDataItem{{Embedding: []float32{1}}, {Embedding: []float32{2}}, {Embedding: []float32{3}}, {Embedding: []float32{4}}}, 3, true},
		{"out of range", []embedDataItem{{Index: idx(3), Embedding: []float32{0}}}, 3, true},
		{"negative", []embedDataItem{{Index: idx(-1), Embedding: []float32{0}}}, 1, true},
		{"duplicate", []embedDataItem{{Index: idx(0), Embedding: []float32{0}}, {Index: idx(0), Embedding: []float32{1}}}, 2, true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if _, err := mapEmbeddings(tt.data, tt.n); (err != nil) != tt.wantErr {
				t.Errorf("mapEmbeddings() err = %v, wantErr %v", err, tt.wantErr)
			}
		})
	}

	// Empty request + empty response is valid.
	if _, err := mapEmbeddings(nil, 0); err != nil {
		t.Errorf("empty inputs should be valid, got %v", err)
	}
}

func TestTextChunks(t *testing.T) {
	// Empty input yields no chunks.
	if got := textChunks("", "f.md"); got != nil {
		t.Errorf("empty input: got %d chunks, want nil", len(got))
	}

	// Exactly chunkSize runes -> a single chunk holding everything.
	one := strings.Repeat("a", chunkSize)
	got := textChunks(one, "f.md")
	if len(got) != 1 {
		t.Fatalf("exactly chunkSize: got %d chunks, want 1", len(got))
	}
	if len([]rune(got[0].content)) != chunkSize {
		t.Errorf("exactly chunkSize: chunk length = %d, want %d", len([]rune(got[0].content)), chunkSize)
	}
	if got[0].symbolName != "chunk_0" {
		t.Errorf("symbol name = %q, want chunk_0", got[0].symbolName)
	}

	// chunkSize + 100 -> two chunks with chunkOverlap overlap.
	two := strings.Repeat("a", chunkSize+100)
	got = textChunks(two, "f.md")
	if len(got) != 2 {
		t.Fatalf("chunkSize+100: got %d chunks, want 2", len(got))
	}
	if got[0].symbolName != "chunk_0" || got[1].symbolName != "chunk_1" {
		t.Errorf("symbol names = %q, %q; want chunk_0, chunk_1", got[0].symbolName, got[1].symbolName)
	}
	// First chunk length must be exactly chunkSize.
	if len([]rune(got[0].content)) != chunkSize {
		t.Errorf("first chunk length = %d, want %d", len([]rune(got[0].content)), chunkSize)
	}
	// Second chunk starts one step (chunkSize - chunkOverlap) in, so it shares
	// chunkOverlap runes with the first.
	secondStart := chunkSize - chunkOverlap
	if len([]rune(got[1].content)) != chunkSize+100-secondStart {
		t.Errorf("second chunk length = %d, want %d", len([]rune(got[1].content)), chunkSize+100-secondStart)
	}
	// Overlap between the two chunks equals chunkOverlap.
	overlap := len([]rune(got[0].content)) - secondStart
	if overlap != chunkOverlap {
		t.Errorf("overlap = %d, want %d", overlap, chunkOverlap)
	}
}

func TestCollectFiles(t *testing.T) {
	dir := t.TempDir()

	write := func(relPath, content string) {
		full := filepath.Join(dir, filepath.FromSlash(relPath))
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatalf("mkdir %s: %v", relPath, err)
		}
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", relPath, err)
		}
	}

	write("a.go", "package a")
	write("b.md", "# doc")
	write("c.proto", "syntax = proto3;")
	write("d.sql", "SELECT 1;")
	write("sub/e.go", "package sub")
	write("x.pb.go", "// generated")
	write("y_grpc.pb.go", "// generated")
	write("readme.txt", "text")
	write("image.png", "binary")
	write("node_modules/f.go", "should be skipped")
	write(".git/h.go", "should be skipped")

	got, err := collectFiles(dir)
	if err != nil {
		t.Fatalf("collectFiles: %v", err)
	}

	want := []string{"a.go", "b.md", "c.proto", "d.sql", "sub/e.go"}
	if !slices.Equal(got, want) {
		t.Errorf("collectFiles = %v, want %v", got, want)
	}
}

func TestGoChunks(t *testing.T) {
	const sample = `package sample

import "fmt"

const c = 1

var v = 2

type Widget struct {
	Name string
}

func (w Widget) Greet() string {
	return fmt.Sprintf("hi %s", w.Name)
}

func (w *Widget) SetName(n string) {
	w.Name = n
}

type Greeter interface {
	Speak() string
}

func free() {}
`

	got, err := goChunks([]byte(sample), "sample.go")
	if err != nil {
		t.Fatalf("goChunks: %v", err)
	}

	var names []string
	for _, c := range got {
		names = append(names, c.symbolName)
	}
	slices.Sort(names)
	want := []string{"Greeter", "Widget", "Widget.Greet", "Widget.SetName", "free"}
	if !slices.Equal(names, want) {
		t.Errorf("goChunks symbols = %v, want %v", names, want)
	}

	// Imports, const and var declarations must be skipped, and each chunk's
	// content must contain its declaration. Method chunks carry the receiver
	// type and method name separately, so check the final identifier.
	for _, c := range got {
		name := c.symbolName
		if dot := strings.LastIndex(name, "."); dot >= 0 {
			name = name[dot+1:]
		}
		if !strings.Contains(c.content, name) {
			t.Errorf("chunk %q content does not contain its name %q", c.symbolName, name)
		}
	}
}

func TestReceiverName(t *testing.T) {
	fieldList := func(expr ast.Expr) *ast.FieldList {
		return &ast.FieldList{List: []*ast.Field{{Type: expr}}}
	}
	ident := fieldList(&ast.Ident{Name: "Widget"})
	star := fieldList(&ast.StarExpr{X: &ast.Ident{Name: "Widget"}})
	empty := &ast.FieldList{} // zero-length list (e.g. a plain function's receiver)

	if got := receiverName(ident); got != "Widget" {
		t.Errorf("value receiver: got %q, want Widget", got)
	}
	if got := receiverName(star); got != "Widget" {
		t.Errorf("pointer receiver: got %q, want Widget", got)
	}
	if got := receiverName(empty); got != "" {
		t.Errorf("empty receiver list: got %q, want empty", got)
	}
	if got := receiverName(nil); got != "" {
		t.Errorf("nil receiver: got %q, want empty", got)
	}
}

func TestPlanWrites(t *testing.T) {
	embed := func(v float32) []float32 { return []float32{v} }

	// The offset pairing is the riskiest logic: an off-by-one would silently
	// misalign embeddings to files. This fixture spans three files with distinct
	// embedding values and a nil gap, so a misalignment is caught by value.
	t.Run("all-present pairing, nil-gap exclusion, zero-chunk DELETE path", func(t *testing.T) {
		// pending: A(2 chunks), B(3 chunks), C(0 chunks)
		// offsets: A->0, B->2, C->5
		// embeds: [ [1],[2] | [3],nil,[5] ]  (5 entries)
		pending := []fileIndex{
			{relPath: "a.go", hash: "ha", chunks: []chunk{{filePath: "a.go"}, {filePath: "a.go"}}},
			{relPath: "b.go", hash: "hb", chunks: []chunk{{filePath: "b.go"}, {filePath: "b.go"}, {filePath: "b.go"}}},
			{relPath: "c.go", hash: "hc", chunks: nil},
		}
		offsets := []int{0, 2, 5}
		embeds := [][]float32{embed(1), embed(2), embed(3), nil, embed(5)}

		writable, failed := planWrites(pending, embeds, offsets)

		if failed != 3 {
			t.Fatalf("failedChunks = %d, want 3 (B has 3 chunks, one embedding nil)", failed)
		}
		if len(writable) != 2 {
			t.Fatalf("writable = %d files, want 2 (A and C; B excluded)", len(writable))
		}
		// A is writable with its two embeddings paired in order.
		if writable[0].fi.relPath != "a.go" {
			t.Fatalf("first writable = %q, want a.go", writable[0].fi.relPath)
		}
		if len(writable[0].embeds) != 2 {
			t.Fatalf("a.go embeds = %d, want 2", len(writable[0].embeds))
		}
		if writable[0].embeds[0][0] != 1 || writable[0].embeds[1][0] != 2 {
			t.Errorf("a.go embeds = %v, %v; want [1] [2] (offset pairing)", writable[0].embeds[0], writable[0].embeds[1])
		}
		// C (zero chunks) is writable (DELETE-only) with nil embeds.
		if writable[1].fi.relPath != "c.go" {
			t.Fatalf("second writable = %q, want c.go", writable[1].fi.relPath)
		}
		if writable[1].embeds != nil {
			t.Errorf("c.go embeds = %v, want nil (DELETE-only path)", writable[1].embeds)
		}
	})

	// Every chunk has an embedding: writable with exact per-file correspondence.
	t.Run("all embeddings present pairs exactly per file", func(t *testing.T) {
		// pending: A(2 chunks), B(1 chunk); offsets A->0, B->2; embeds [1,2,4]
		pending := []fileIndex{
			{relPath: "a.go", hash: "ha", chunks: []chunk{{filePath: "a.go"}, {filePath: "a.go"}}},
			{relPath: "b.go", hash: "hb", chunks: []chunk{{filePath: "b.go"}}},
		}
		offsets := []int{0, 2}
		embeds := [][]float32{embed(1), embed(2), embed(4)}

		writable, failed := planWrites(pending, embeds, offsets)
		if failed != 0 {
			t.Fatalf("failed = %d, want 0", failed)
		}
		if len(writable) != 2 {
			t.Fatalf("writable = %d, want 2", len(writable))
		}
		wantA := [][]float32{embed(1), embed(2)}
		wantB := [][]float32{embed(4)}
		if !reflect.DeepEqual(writable[0].embeds, wantA) {
			t.Errorf("a.go embeds = %#v, want %#v", writable[0].embeds, wantA)
		}
		if !reflect.DeepEqual(writable[1].embeds, wantB) {
			t.Errorf("b.go embeds = %#v, want %#v", writable[1].embeds, wantB)
		}
	})

	// A zero-chunk file with nil embeds and a zero offset is still writable.
	t.Run("zero-chunk file with nil embeds", func(t *testing.T) {
		writable, failed := planWrites([]fileIndex{{relPath: "c.go", chunks: nil}}, nil, []int{0})
		if failed != 0 {
			t.Errorf("failed = %d, want 0", failed)
		}
		if len(writable) != 1 || writable[0].fi.relPath != "c.go" {
			t.Errorf("writable = %#v, want single c.go", writable)
		}
	})
}

func TestBuildPendingChunks(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, content string) {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	write("a.go", "package a\n\nfunc A() {}\n")
	write("b.go", "package b\n\ntype B int\n")
	write("keep.go", "package keep\n\nfunc keep() {}\n")

	// keep.go's stored hash matches its current content -> unchanged -> skipped.
	stored := map[string][]string{"keep.go": {fileHash([]byte("package keep\n\nfunc keep() {}\n"))}}

	// "gone.go" is listed but absent from disk (removed after collect) -> readFailed.
	files := []string{"a.go", "b.go", "keep.go", "gone.go"}

	got := buildPendingChunks(dir, files, stored, defaultMaxFileBytes)

	if got.skipped != 1 {
		t.Errorf("skipped = %d, want 1 (keep.go unchanged)", got.skipped)
	}
	if got.readFailed != 1 {
		t.Errorf("readFailed = %d, want 1 (gone.go missing)", got.readFailed)
	}
	// Pending files preserve input (walk) order, excluding skipped/failed.
	gotPaths := make([]string, len(got.files))
	for i, fi := range got.files {
		gotPaths[i] = fi.relPath
	}
	if !slices.Equal(gotPaths, []string{"a.go", "b.go"}) {
		t.Errorf("pending order = %v, want [a.go b.go]", gotPaths)
	}
	for _, fi := range got.files {
		if fi.hash == "" {
			t.Errorf("%s: empty hash", fi.relPath)
		}
		if len(fi.chunks) == 0 {
			t.Errorf("%s: no chunks", fi.relPath)
		}
	}
}

func TestChunksForFile(t *testing.T) {
	const goSample = `package sample

type Widget struct{ Name string }

func Greet() string { return "hi" }
`

	t.Run("valid go yields symbol chunks", func(t *testing.T) {
		got := chunksForFile("sample.go", []byte(goSample))
		if len(got) == 0 {
			t.Fatal("valid .go: got 0 chunks, want symbol chunks")
		}
		names := map[string]bool{}
		for _, c := range got {
			if strings.HasPrefix(c.symbolName, "chunk_") {
				t.Errorf("symbol %q should be a declaration name, not a text marker", c.symbolName)
			}
			if c.filePath != "sample.go" {
				t.Errorf("filePath = %q, want sample.go", c.filePath)
			}
			names[c.symbolName] = true
		}
		if !names["Widget"] || !names["Greet"] {
			t.Errorf("symbols = %v, want Widget and Greet", names)
		}
	})

	t.Run("broken go falls back to text chunks", func(t *testing.T) {
		got := chunksForFile("broken.go", []byte("@@@ not valid go @@@\n"))
		if len(got) == 0 {
			t.Fatal("broken .go: got 0 chunks, want text-chunk fallback")
		}
		joined := ""
		for _, c := range got {
			if !strings.HasPrefix(c.symbolName, "chunk_") {
				t.Errorf("fallback symbol %q should be chunk_N", c.symbolName)
			}
			if c.filePath != "broken.go" {
				t.Errorf("filePath = %q, want broken.go", c.filePath)
			}
			joined += c.content
		}
		if !strings.Contains(joined, "@@@ not valid go @@@") {
			t.Errorf("fallback did not preserve source content: %q", joined)
		}
	})

	t.Run("markdown yields text chunks", func(t *testing.T) {
		got := chunksForFile("readme.md", []byte("# Heading\n\nbody text\n"))
		if len(got) == 0 {
			t.Fatal(".md: got 0 chunks, want text chunks")
		}
		for _, c := range got {
			if !strings.HasPrefix(c.symbolName, "chunk_") {
				t.Errorf(".md symbol %q should be chunk_N", c.symbolName)
			}
			if c.filePath != "readme.md" {
				t.Errorf("filePath = %q, want readme.md", c.filePath)
			}
		}
	})
}

// TestBuildPendingChunksSkipsOversized verifies that files larger than
// maxFileBytes are skipped before reading (counted in skipped, absent from the
// pending list), while a file exactly at the limit and smaller files are kept.
func TestBuildPendingChunksSkipsOversized(t *testing.T) {
	dir := t.TempDir()
	write := func(rel, content string) {
		full := filepath.Join(dir, filepath.FromSlash(rel))
		if err := os.WriteFile(full, []byte(content), 0o644); err != nil {
			t.Fatalf("write %s: %v", rel, err)
		}
	}
	write("big.go", strings.Repeat("// padding\n", 100))    // 1000 bytes > limit
	write("exact.go", strings.Repeat("a", 64))              // exactly at limit -> kept (strict >)
	write("small.go", "package small\n\nfunc Small() {}\n") // under limit

	const maxBytes = int64(64)
	got := buildPendingChunks(dir, []string{"big.go", "exact.go", "small.go"}, nil, maxBytes)

	if got.skipped != 1 {
		t.Errorf("skipped = %d, want 1 (only big.go oversized)", got.skipped)
	}
	var paths []string
	for _, fi := range got.files {
		paths = append(paths, fi.relPath)
	}
	if !slices.Equal(paths, []string{"exact.go", "small.go"}) {
		t.Errorf("pending files = %v, want [exact.go small.go]", paths)
	}
}

// TestBatchSizeDefault pins the --batch-size default (8) and checks that
// batching with it splits chunks into groups of at most 8, order preserved.
func TestBatchSizeDefault(t *testing.T) {
	if batchEmbedSize != 8 {
		t.Errorf("batchEmbedSize = %d, want 8", batchEmbedSize)
	}
	var cs []chunk
	for i := range 20 {
		cs = append(cs, chunk{symbolName: fmt.Sprintf("c%d", i)})
	}
	got := batchChunks(cs, batchEmbedSize)
	if len(got) != 3 { // 8 + 8 + 4
		t.Fatalf("want 3 batches, got %d", len(got))
	}
	if len(got[0]) != 8 || len(got[1]) != 8 || len(got[2]) != 4 {
		t.Errorf("batch sizes = %d %d %d, want 8 8 4", len(got[0]), len(got[1]), len(got[2]))
	}
	if got[0][0].symbolName != "c0" || got[2][0].symbolName != "c16" {
		t.Errorf("order not preserved: %q %q", got[0][0].symbolName, got[2][0].symbolName)
	}
}

// queryRecorder captures queued statements so queueWriteBatch can be asserted
// without a database. It satisfies the queryQueue interface.
type queryRecorder struct {
	queries []recordedQuery
}

type recordedQuery struct {
	sql  string
	args []any
}

func (r *queryRecorder) Queue(sql string, args ...any) *pgx.QueuedQuery {
	r.queries = append(r.queries, recordedQuery{sql: sql, args: args})
	return nil
}

func (r *queryRecorder) countSQL(target string) int {
	n := 0
	for _, q := range r.queries {
		if q.sql == target {
			n++
		}
	}
	return n
}

// TestQueueWriteBatch verifies the write batch contains the SET LOCAL tuning
// statements first, upsertSQL for each chunk, a targeted DELETE ... symbol_name
// <> ALL for changed files (no blanket per-file DELETE), a full file DELETE only
// for a now-empty file, and deleteStale last.
func TestQueueWriteBatch(t *testing.T) {
	embed := func(v float32) []float32 { return []float32{v} }

	writable := []fileWrites{
		{ // changed file with two chunks
			fi: fileIndex{relPath: "a.go", hash: "ha", chunks: []chunk{
				{filePath: "a.go", symbolName: "A"},
				{filePath: "a.go", symbolName: "B"},
			}},
			embeds: [][]float32{embed(1), embed(2)},
		},
		{ // now-empty file that has stored rows -> full file DELETE
			fi:     fileIndex{relPath: "e.go", hash: "he"},
			embeds: nil,
		},
		{ // zero chunks and no stored rows -> skipped entirely
			fi:     fileIndex{relPath: "new.go", hash: "hn"},
			embeds: nil,
		},
	}
	stored := map[string][]string{"e.go": {"he"}}
	keep := []string{"a.go", "e.go", "new.go"}

	var rec queryRecorder
	indexed := queueWriteBatch(&rec, "repo", writable, stored, keep)

	if indexed != 2 {
		t.Errorf("indexed = %d, want 2 (only a.go's chunks)", indexed)
	}

	// Tuning statements come first, in order.
	if len(rec.queries) < 2 || rec.queries[0].sql != tuneTxSQL[0] || rec.queries[1].sql != tuneTxSQL[1] {
		t.Errorf("first two statements should be the SET LOCAL tuning, got %q, %q",
			rec.queries[0].sql, rec.queries[1].sql)
	}
	if rec.countSQL(tuneTxSQL[0]) != 1 || rec.countSQL(tuneTxSQL[1]) != 1 {
		t.Error("each SET LOCAL tuning statement should appear exactly once")
	}

	// Two upserts (a.go's chunks); no blanket per-file DELETE for changed files.
	if rec.countSQL(upsertSQL) != 2 {
		t.Errorf("upsert count = %d, want 2", rec.countSQL(upsertSQL))
	}
	if rec.countSQL(deleteFileSQL) != 1 {
		t.Errorf("blanket file DELETE count = %d, want 1 (only empty e.go)", rec.countSQL(deleteFileSQL))
	}

	// Targeted delete for a.go carries its current symbol names.
	if rec.countSQL(deleteGoneSymbolsSQL) != 1 {
		t.Fatalf("targeted delete count = %d, want 1", rec.countSQL(deleteGoneSymbolsSQL))
	}
	for _, q := range rec.queries {
		if q.sql != deleteGoneSymbolsSQL {
			continue
		}
		if q.args[1] != "a.go" {
			t.Errorf("targeted delete file = %v, want a.go", q.args[1])
		}
		names, ok := q.args[2].([]string)
		if !ok || !slices.Equal(names, []string{"A", "B"}) {
			t.Errorf("targeted delete symbol names = %v, want [A B]", q.args[2])
		}
	}

	// deleteStale is the last statement.
	last := rec.queries[len(rec.queries)-1]
	if last.sql != deleteStaleSQL {
		t.Errorf("last statement = %q, want deleteStale", last.sql)
	}
}
