package main

import (
	"context"
	"math"
	"strings"
	"testing"

	"ai-factory/internal/codesearch"
)

func TestEvaluateTask(t *testing.T) {
	task := Task{
		ID:    "task-1",
		Query: "find the affected code",
		ExpectedFiles: []string{
			"svc/a.go",
			"svc/b.go",
			"svc/missing.yml",
		},
	}
	indexed := map[string]struct{}{
		"PROBLEMS.md":   {},
		"svc/a.go":      {},
		"svc/a_test.go": {},
		"svc/b.go":      {},
	}
	results := []codesearch.Result{
		{FilePath: "PROBLEMS.md", SymbolName: "chunk_1"},
		{FilePath: "svc/a.go", SymbolName: "A"},
		{FilePath: "svc/a.go", SymbolName: "A2"},
		{FilePath: "svc/a_test.go", SymbolName: "TestA"},
		{FilePath: "svc/b.go", SymbolName: "B"},
	}
	got, err := evaluateTask(task, results, indexed, 3, 5)
	if err != nil {
		t.Fatalf("evaluateTask() error = %v", err)
	}
	if !got.Hit || got.FirstChunkRank != 2 || got.FirstFileRank != 2 {
		t.Errorf("hit/ranks = %t/%d/%d, want true/2/2", got.Hit, got.FirstChunkRank, got.FirstFileRank)
	}
	if got.IndexedExpected != 2 {
		t.Errorf("IndexedExpected = %d, want 2", got.IndexedExpected)
	}
	if len(got.UnindexedExpected) != 1 || got.UnindexedExpected[0] != "svc/missing.yml" {
		t.Errorf("UnindexedExpected = %v, want [svc/missing.yml]", got.UnindexedExpected)
	}
	if math.Abs(got.Recall-0.5) > 1e-9 {
		t.Errorf("Recall = %v, want 0.5", got.Recall)
	}
	if math.Abs(got.Precision-0.5) > 1e-9 {
		t.Errorf("Precision = %v, want 0.5", got.Precision)
	}
	if math.Abs(got.ReciprocalRank-0.5) > 1e-9 {
		t.Errorf("ReciprocalRank = %v, want 0.5", got.ReciprocalRank)
	}
	if got.DistinctFiles != 2 {
		t.Errorf("DistinctFiles = %d, want 2", got.DistinctFiles)
	}
	if len(got.FoundFiles) != 1 || got.FoundFiles[0] != "svc/a.go" {
		t.Errorf("FoundFiles = %v, want [svc/a.go]", got.FoundFiles)
	}
	if len(got.MissingFiles) != 1 || got.MissingFiles[0] != "svc/b.go" {
		t.Errorf("MissingFiles = %v, want [svc/b.go]", got.MissingFiles)
	}
	if math.Abs(got.RecallAtDepth-1) > 1e-9 || len(got.MissingAtDepth) != 0 {
		t.Errorf("depth recall = %v, missing = %v, want 1 and none", got.RecallAtDepth, got.MissingAtDepth)
	}
	if got.ChunkMix != (ChunkMix{Source: 2, Docs: 1}) {
		t.Errorf("ChunkMix = %+v, want source=2 docs=1", got.ChunkMix)
	}
	if len(got.TopResults) != 3 {
		t.Fatalf("TopResults length = %d, want 3", len(got.TopResults))
	}
	if got.TopResults[0].Expected || !got.TopResults[1].Expected {
		t.Errorf("TopResults expected flags = %v, %v, want false, true", got.TopResults[0].Expected, got.TopResults[1].Expected)
	}
}

func TestEvaluateTaskRejectsUnexpectedOnlyFiles(t *testing.T) {
	task := Task{ID: "task-1", Query: "q", ExpectedFiles: []string{"missing.go"}}
	_, err := evaluateTask(task, nil, map[string]struct{}{"other.go": {}}, 8, 50)
	if err == nil || !strings.Contains(err.Error(), "none of the expected files") {
		t.Fatalf("evaluateTask() error = %v, want missing indexed expected files error", err)
	}
}

func TestEvaluateSummary(t *testing.T) {
	ds := Dataset{
		Name: "test",
		Repo: "store",
		Tasks: []Task{
			{ID: "hit", Query: "q1", ExpectedFiles: []string{"svc/a.go", "svc/b.go"}},
			{ID: "miss", Query: "q2", ExpectedFiles: []string{"svc/c.go"}},
		},
	}
	indexed := map[string]struct{}{
		"PROBLEMS.md":   {},
		"svc/a.go":      {},
		"svc/a_test.go": {},
		"svc/b.go":      {},
		"svc/c.go":      {},
		"svc/x.go":      {},
	}
	results := map[string][]codesearch.Result{
		"q1": {
			{FilePath: "PROBLEMS.md"},
			{FilePath: "svc/a.go"},
			{FilePath: "svc/a.go"},
			{FilePath: "svc/a_test.go"},
			{FilePath: "svc/b.go"},
		},
		"q2": {
			{FilePath: "svc/x.go"},
			{FilePath: "svc/a_test.go"},
		},
	}
	search := func(_ context.Context, query string) ([]codesearch.Result, error) {
		return results[query], nil
	}
	ev, err := Evaluate(t.Context(), ds, indexed, 3, 5, search)
	if err != nil {
		t.Fatalf("Evaluate() error = %v", err)
	}
	if ev.Summary.Tasks != 2 || ev.Summary.Hits != 1 {
		t.Errorf("tasks/hits = %d/%d, want 2/1", ev.Summary.Tasks, ev.Summary.Hits)
	}
	checks := []struct {
		name string
		got  float64
		want float64
	}{
		{"hit rate", ev.Summary.HitRate, 0.5},
		{"mean recall", ev.Summary.MeanRecall, 0.25},
		{"mean precision", ev.Summary.MeanPrecision, 0.25},
		{"mrr", ev.Summary.MRR, 0.25},
		{"mean distinct", ev.Summary.MeanDistinctFiles, 2},
		{"mean recall depth", ev.Summary.MeanRecallAtDepth, 0.5},
	}
	for _, c := range checks {
		if math.Abs(c.got-c.want) > 1e-9 {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
	if ev.Summary.TopChunkMix != (ChunkMix{Source: 3, Tests: 1, Docs: 1}) {
		t.Errorf("TopChunkMix = %+v, want source=3 tests=1 docs=1", ev.Summary.TopChunkMix)
	}
	if ev.Summary.TotalTopChunks != 5 {
		t.Errorf("TotalTopChunks = %d, want 5", ev.Summary.TotalTopChunks)
	}
}

func TestEvaluateErrors(t *testing.T) {
	ds := validDataset()
	indexed := map[string]struct{}{"order-service/internal/repository/order_repository.go": {}}
	if _, err := Evaluate(t.Context(), ds, indexed, 0, 50, func(context.Context, string) ([]codesearch.Result, error) {
		return nil, nil
	}); err == nil {
		t.Error("Evaluate() with limit 0 returned nil error")
	}
	if _, err := Evaluate(t.Context(), ds, indexed, 8, 5, func(context.Context, string) ([]codesearch.Result, error) {
		return nil, nil
	}); err == nil {
		t.Error("Evaluate() with depth < limit returned nil error")
	}
	if _, err := Evaluate(t.Context(), ds, indexed, 8, 50, func(context.Context, string) ([]codesearch.Result, error) {
		return nil, context.DeadlineExceeded
	}); err == nil || !strings.Contains(err.Error(), "task-1") {
		t.Errorf("Evaluate() search error = %v, want wrapped task error", err)
	}
}
