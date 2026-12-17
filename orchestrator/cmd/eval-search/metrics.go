package main

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"ai-factory/internal/codesearch"
)

// ChunkMix counts top-k results by file kind.
type ChunkMix struct {
	Source int `json:"source"`
	Tests  int `json:"tests"`
	Docs   int `json:"docs"`
}

// Hit is one retrieved chunk annotated with whether it is an expected file.
type Hit struct {
	Rank       int     `json:"rank"`
	File       string  `json:"file"`
	Symbol     string  `json:"symbol"`
	Similarity float64 `json:"similarity"`
	Expected   bool    `json:"expected"`
}

// TaskMetrics contains retrieval metrics for one task.
type TaskMetrics struct {
	ID                string   `json:"id"`
	Query             string   `json:"query"`
	ExpectedFiles     []string `json:"expected_files"`
	IndexedExpected   int      `json:"indexed_expected"`
	UnindexedExpected []string `json:"unindexed_expected"`
	Hit               bool     `json:"hit"`
	FirstChunkRank    int      `json:"first_chunk_rank"`
	FirstFileRank     int      `json:"first_file_rank"`
	Recall            float64  `json:"recall"`
	Precision         float64  `json:"precision"`
	ReciprocalRank    float64  `json:"reciprocal_rank"`
	DistinctFiles     int      `json:"distinct_files"`
	FoundFiles        []string `json:"found_files"`
	MissingFiles      []string `json:"missing_files"`
	RecallAtDepth     float64  `json:"recall_at_depth"`
	MissingAtDepth    []string `json:"missing_at_depth"`
	ChunkMix          ChunkMix `json:"chunk_mix"`
	TopResults        []Hit    `json:"top_results"`
}

// Summary aggregates task metrics over a dataset.
type Summary struct {
	Tasks                      int      `json:"tasks"`
	Hits                       int      `json:"hits"`
	HitRate                    float64  `json:"hit_rate"`
	MeanRecall                 float64  `json:"mean_recall"`
	MeanPrecision              float64  `json:"mean_precision"`
	MRR                        float64  `json:"mrr"`
	MeanDistinctFiles          float64  `json:"mean_distinct_files"`
	MeanRecallAtDepth          float64  `json:"mean_recall_at_depth"`
	TasksWithUnindexedExpected int      `json:"tasks_with_unindexed_expected"`
	TotalTopChunks             int      `json:"total_top_chunks"`
	TopChunkMix                ChunkMix `json:"top_chunk_mix"`
}

// Evaluation is the complete machine-readable report.
type Evaluation struct {
	Dataset string        `json:"dataset"`
	Repo    string        `json:"repo"`
	Model   string        `json:"model"`
	Limit   int           `json:"limit"`
	Depth   int           `json:"depth"`
	Summary Summary       `json:"summary"`
	Tasks   []TaskMetrics `json:"tasks"`
}

// SearchFunc retrieves up to depth chunks for a query.
type SearchFunc func(ctx context.Context, query string) ([]codesearch.Result, error)

// Evaluate runs every task against search and computes retrieval metrics over
// the expected files that are present in indexedFiles.
func Evaluate(ctx context.Context, ds Dataset, indexedFiles map[string]struct{}, limit, depth int, search SearchFunc) (Evaluation, error) {
	if err := ds.Validate(); err != nil {
		return Evaluation{}, err
	}
	if limit < 1 || limit > codesearch.MaxLimit {
		return Evaluation{}, fmt.Errorf("limit must be between 1 and %d, got %d", codesearch.MaxLimit, limit)
	}
	if depth < limit || depth > codesearch.MaxLimit {
		return Evaluation{}, fmt.Errorf("depth must be between limit (%d) and %d, got %d", limit, codesearch.MaxLimit, depth)
	}
	if len(indexedFiles) == 0 {
		return Evaluation{}, errors.New("index has no files for the repository")
	}
	if search == nil {
		return Evaluation{}, errors.New("search function is required")
	}

	ev := Evaluation{
		Dataset: ds.Name,
		Repo:    ds.Repo,
		Model:   codesearch.EmbeddingModel,
		Limit:   limit,
		Depth:   depth,
		Tasks:   make([]TaskMetrics, 0, len(ds.Tasks)),
	}
	var (
		totalRecall      float64
		totalPrecision   float64
		totalRR          float64
		totalDistinct    float64
		totalRecallDepth float64
	)
	for _, task := range ds.Tasks {
		results, err := search(ctx, task.Query)
		if err != nil {
			return Evaluation{}, fmt.Errorf("task %q: %w", task.ID, err)
		}
		if len(results) > depth {
			results = results[:depth]
		}
		metrics, err := evaluateTask(task, results, indexedFiles, limit, depth)
		if err != nil {
			return Evaluation{}, err
		}
		ev.Tasks = append(ev.Tasks, metrics)
		if metrics.Hit {
			ev.Summary.Hits++
		}
		totalRecall += metrics.Recall
		totalPrecision += metrics.Precision
		totalRR += metrics.ReciprocalRank
		totalDistinct += float64(metrics.DistinctFiles)
		totalRecallDepth += metrics.RecallAtDepth
		if len(metrics.UnindexedExpected) > 0 {
			ev.Summary.TasksWithUnindexedExpected++
		}
		ev.Summary.TopChunkMix.Source += metrics.ChunkMix.Source
		ev.Summary.TopChunkMix.Tests += metrics.ChunkMix.Tests
		ev.Summary.TopChunkMix.Docs += metrics.ChunkMix.Docs
	}
	n := float64(len(ev.Tasks))
	ev.Summary.Tasks = len(ev.Tasks)
	ev.Summary.HitRate = float64(ev.Summary.Hits) / n
	ev.Summary.MeanRecall = totalRecall / n
	ev.Summary.MeanPrecision = totalPrecision / n
	ev.Summary.MRR = totalRR / n
	ev.Summary.MeanDistinctFiles = totalDistinct / n
	ev.Summary.MeanRecallAtDepth = totalRecallDepth / n
	ev.Summary.TotalTopChunks = ev.Summary.TopChunkMix.Source + ev.Summary.TopChunkMix.Tests + ev.Summary.TopChunkMix.Docs
	return ev, nil
}

func evaluateTask(task Task, results []codesearch.Result, indexedFiles map[string]struct{}, limit, depth int) (TaskMetrics, error) {
	indexedExpected := make([]string, 0, len(task.ExpectedFiles))
	unindexed := make([]string, 0)
	for _, file := range task.ExpectedFiles {
		if _, ok := indexedFiles[file]; ok {
			indexedExpected = append(indexedExpected, file)
		} else {
			unindexed = append(unindexed, file)
		}
	}
	if len(indexedExpected) == 0 {
		return TaskMetrics{}, fmt.Errorf("task %q: none of the expected files are present in the repository index", task.ID)
	}
	expectedSet := make(map[string]struct{}, len(indexedExpected))
	for _, file := range indexedExpected {
		expectedSet[file] = struct{}{}
	}
	if len(results) > depth {
		results = results[:depth]
	}
	topLimit := results
	if len(topLimit) > limit {
		topLimit = topLimit[:limit]
	}

	metrics := TaskMetrics{
		ID:                task.ID,
		Query:             task.Query,
		ExpectedFiles:     append([]string(nil), task.ExpectedFiles...),
		IndexedExpected:   len(indexedExpected),
		UnindexedExpected: unindexed,
		FoundFiles:        make([]string, 0, len(indexedExpected)),
		MissingFiles:      make([]string, 0, len(indexedExpected)),
		MissingAtDepth:    make([]string, 0, len(indexedExpected)),
		TopResults:        make([]Hit, 0, len(topLimit)),
	}

	seenLimit := make(map[string]struct{}, len(topLimit))
	distinctLimit := make([]string, 0, len(topLimit))
	foundLimit := make(map[string]struct{}, len(indexedExpected))
	for i, r := range topLimit {
		_, expected := expectedSet[r.FilePath]
		if expected {
			metrics.Hit = true
			if metrics.FirstChunkRank == 0 {
				metrics.FirstChunkRank = i + 1
			}
			foundLimit[r.FilePath] = struct{}{}
		}
		if _, seen := seenLimit[r.FilePath]; !seen {
			seenLimit[r.FilePath] = struct{}{}
			distinctLimit = append(distinctLimit, r.FilePath)
		}
		switch classifyFile(r.FilePath) {
		case fileKindDoc:
			metrics.ChunkMix.Docs++
		case fileKindTest:
			metrics.ChunkMix.Tests++
		default:
			metrics.ChunkMix.Source++
		}
		metrics.TopResults = append(metrics.TopResults, Hit{
			Rank:       i + 1,
			File:       r.FilePath,
			Symbol:     r.SymbolName,
			Similarity: r.Similarity,
			Expected:   expected,
		})
	}
	for i, file := range distinctLimit {
		if _, ok := expectedSet[file]; !ok {
			continue
		}
		if metrics.FirstFileRank == 0 {
			metrics.FirstFileRank = i + 1
		}
	}
	for _, file := range indexedExpected {
		if _, ok := foundLimit[file]; ok {
			metrics.FoundFiles = append(metrics.FoundFiles, file)
		} else {
			metrics.MissingFiles = append(metrics.MissingFiles, file)
		}
	}
	metrics.DistinctFiles = len(distinctLimit)
	metrics.Recall = float64(len(metrics.FoundFiles)) / float64(len(indexedExpected))
	if len(distinctLimit) > 0 {
		metrics.Precision = float64(len(metrics.FoundFiles)) / float64(len(distinctLimit))
	}
	if metrics.FirstChunkRank > 0 {
		metrics.ReciprocalRank = 1 / float64(metrics.FirstChunkRank)
	}

	seenDepth := make(map[string]struct{}, len(results))
	foundDepth := make(map[string]struct{}, len(indexedExpected))
	for _, r := range results {
		if _, seen := seenDepth[r.FilePath]; seen {
			continue
		}
		seenDepth[r.FilePath] = struct{}{}
		if _, ok := expectedSet[r.FilePath]; ok {
			foundDepth[r.FilePath] = struct{}{}
		}
	}
	for _, file := range indexedExpected {
		if _, ok := foundDepth[file]; !ok {
			metrics.MissingAtDepth = append(metrics.MissingAtDepth, file)
		}
	}
	metrics.RecallAtDepth = float64(len(foundDepth)) / float64(len(indexedExpected))
	return metrics, nil
}

type fileKind int

const (
	fileKindSource fileKind = iota
	fileKindTest
	fileKindDoc
)

func classifyFile(file string) fileKind {
	switch {
	case strings.HasSuffix(file, ".md"):
		return fileKindDoc
	case strings.HasSuffix(file, "_test.go"):
		return fileKindTest
	default:
		return fileKindSource
	}
}
