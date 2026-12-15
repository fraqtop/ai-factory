package main

import (
	"slices"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
)

// TestMetricsRegistered verifies that all five ai_factory_* metrics are
// registered with the default registry and gatherable via /metrics.
// Vec collectors only expose series after a child is initialized, so one
// sample child per Vec is created before gathering.
func TestMetricsRegistered(t *testing.T) {
	tasksTotal.WithLabelValues("test/repo", "success")
	stageDuration.WithLabelValues("indexer")
	reviewLoops.WithLabelValues("test/repo")
	ciRuns.WithLabelValues("test/repo", "success")

	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}

	names := make([]string, 0, len(families))
	for _, f := range families {
		names = append(names, f.GetName())
	}

	want := []string{
		"ai_factory_tasks_total",
		"ai_factory_active_tasks",
		"ai_factory_stage_duration_seconds",
		"ai_factory_review_loops_total",
		"ai_factory_ci_runs_total",
	}
	for _, name := range want {
		if !slices.Contains(names, name) {
			t.Errorf("metric %q is not registered", name)
		}
	}
}
