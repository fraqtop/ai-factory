package main

import (
	"fmt"
	"strconv"
	"strings"
)

// FormatText renders a compact human-readable evaluation report.
func FormatText(ev Evaluation, verbose bool) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Code-search evaluation: %s\n", ev.Dataset)
	fmt.Fprintf(&b, "repository: %s | model: %s | limit: %d | depth: %d\n\n", ev.Repo, ev.Model, ev.Limit, ev.Depth)
	b.WriteString("Tasks:\n")
	for _, task := range ev.Tasks {
		rank := "-"
		if task.FirstChunkRank > 0 {
			rank = strconv.Itoa(task.FirstChunkRank)
		}
		fmt.Fprintf(&b, "  %s\n", task.ID)
		fmt.Fprintf(&b, "    hit@%d=%t recall@%d=%.2f precision@%d=%.2f first_rank=%s distinct=%d recall@%d=%.2f\n",
			ev.Limit, task.Hit, ev.Limit, task.Recall, ev.Limit, task.Precision, rank,
			task.DistinctFiles, ev.Depth, task.RecallAtDepth)
		if len(task.MissingFiles) > 0 {
			fmt.Fprintf(&b, "    missing@%d: %s\n", ev.Limit, strings.Join(task.MissingFiles, ", "))
		}
		if len(task.UnindexedExpected) > 0 {
			fmt.Fprintf(&b, "    warn: not in index (excluded from recall): %s\n", strings.Join(task.UnindexedExpected, ", "))
		}
		if verbose {
			fmt.Fprintf(&b, "    query: %s\n", task.Query)
			for _, hit := range task.TopResults {
				mark := ""
				if hit.Expected {
					mark = "  <-- HIT"
				}
				fmt.Fprintf(&b, "    %d. %s :: %s (%.4f)%s\n", hit.Rank, hit.File, hit.Symbol, hit.Similarity, mark)
			}
		}
	}

	s := ev.Summary
	fmt.Fprintf(&b, "\nSummary:\n")
	fmt.Fprintf(&b, "  tasks: %d\n", s.Tasks)
	fmt.Fprintf(&b, "  hit@%d: %d/%d (%.1f%%)\n", ev.Limit, s.Hits, s.Tasks, s.HitRate*100)
	fmt.Fprintf(&b, "  recall@%d: %.3f\n", ev.Limit, s.MeanRecall)
	fmt.Fprintf(&b, "  precision@%d: %.3f\n", ev.Limit, s.MeanPrecision)
	fmt.Fprintf(&b, "  MRR: %.3f\n", s.MRR)
	fmt.Fprintf(&b, "  avg distinct files in top-%d: %.1f\n", ev.Limit, s.MeanDistinctFiles)
	fmt.Fprintf(&b, "  recall@%d: %.3f\n", ev.Depth, s.MeanRecallAtDepth)
	if s.TasksWithUnindexedExpected > 0 {
		fmt.Fprintf(&b, "  tasks with unindexed expected files: %d\n", s.TasksWithUnindexedExpected)
	}
	if s.TotalTopChunks > 0 {
		total := float64(s.TotalTopChunks)
		fmt.Fprintf(&b, "  top-%d chunk mix: source %d (%.1f%%), tests %d (%.1f%%), docs %d (%.1f%%)\n",
			ev.Limit,
			s.TopChunkMix.Source, float64(s.TopChunkMix.Source)/total*100,
			s.TopChunkMix.Tests, float64(s.TopChunkMix.Tests)/total*100,
			s.TopChunkMix.Docs, float64(s.TopChunkMix.Docs)/total*100)
	}
	return b.String()
}
