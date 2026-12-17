package main

import (
	"bytes"
	"encoding/json/v2"
	"strings"
	"testing"
)

func TestFormatText(t *testing.T) {
	ev := Evaluation{
		Dataset: "test",
		Repo:    "store",
		Model:   "bge-m3",
		Limit:   8,
		Depth:   50,
		Summary: Summary{
			Tasks:                      1,
			Hits:                       1,
			HitRate:                    1,
			MeanRecall:                 0.5,
			MeanPrecision:              0.5,
			MRR:                        0.5,
			MeanDistinctFiles:          2,
			MeanRecallAtDepth:          1,
			TotalTopChunks:             2,
			TopChunkMix:                ChunkMix{Source: 1, Docs: 1},
			TasksWithUnindexedExpected: 0,
		},
		Tasks: []TaskMetrics{
			{
				ID:             "task-1",
				Query:          "find code",
				Hit:            true,
				FirstChunkRank: 2,
				Recall:         0.5,
				Precision:      0.5,
				DistinctFiles:  2,
				RecallAtDepth:  1,
				MissingFiles:   []string{"b.go"},
				TopResults: []Hit{
					{Rank: 1, File: "README.md", Symbol: "chunk_1", Similarity: 0.6},
					{Rank: 2, File: "a.go", Symbol: "A", Similarity: 0.5, Expected: true},
				},
			},
		},
	}
	got := FormatText(ev, false)
	for _, want := range []string{
		"Code-search evaluation: test",
		"hit@8=true recall@8=0.50 precision@8=0.50 first_rank=2 distinct=2 recall@50=1.00",
		"missing@8: b.go",
		"hit@8: 1/1 (100.0%)",
		"recall@8: 0.500",
		"MRR: 0.500",
		"source 1 (50.0%), tests 0 (0.0%), docs 1 (50.0%)",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("FormatText() missing %q:\n%s", want, got)
		}
	}
	verbose := FormatText(ev, true)
	for _, want := range []string{
		"query: find code",
		"2. a.go :: A (0.5000)  <-- HIT",
		"1. README.md :: chunk_1 (0.6000)",
	} {
		if !strings.Contains(verbose, want) {
			t.Errorf("verbose FormatText() missing %q:\n%s", want, verbose)
		}
	}
}

func TestWriteJSON(t *testing.T) {
	ev := Evaluation{
		Dataset: "test",
		Repo:    "store",
		Model:   "bge-m3",
		Limit:   8,
		Depth:   50,
		Summary: Summary{Tasks: 1},
		Tasks: []TaskMetrics{
			{ID: "task-1", Query: "find code", ExpectedFiles: []string{"a.go"}, TopResults: []Hit{}},
		},
	}
	var buf bytes.Buffer
	if err := writeJSON(&buf, ev); err != nil {
		t.Fatalf("writeJSON() error = %v", err)
	}
	var got Evaluation
	if err := json.Unmarshal(buf.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal JSON output: %v\n%s", err, buf.String())
	}
	if got.Dataset != ev.Dataset || len(got.Tasks) != 1 || got.Tasks[0].ID != "task-1" {
		t.Errorf("round-trip evaluation = %+v, want %+v", got, ev)
	}
}
