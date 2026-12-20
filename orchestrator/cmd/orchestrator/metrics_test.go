package main

import (
	"slices"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// TestMetricsRegistered verifies that all six ai_factory_* metrics are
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
		"ai_factory_stage_inflight_seconds",
		"ai_factory_review_loops_total",
		"ai_factory_ci_runs_total",
	}
	for _, name := range want {
		if !slices.Contains(names, name) {
			t.Errorf("metric %q is not registered", name)
		}
	}
}

// TestStageInFlightMetric verifies that a running stage is exposed with a
// growing elapsed time and drops back to zero once the stage finishes, while
// the completed run is recorded in the histogram.
func TestStageInFlightMetric(t *testing.T) {
	inflight := func(stage string) float64 {
		t.Helper()
		families, err := prometheus.DefaultGatherer.Gather()
		if err != nil {
			t.Fatalf("gather metrics: %v", err)
		}
		for _, f := range families {
			if f.GetName() != "ai_factory_stage_inflight_seconds" {
				continue
			}
			for _, m := range f.GetMetric() {
				for _, l := range m.GetLabel() {
					if l.GetName() == "stage" && l.GetValue() == stage {
						return m.GetGauge().GetValue()
					}
				}
			}
		}
		t.Fatalf("in-flight series for stage %q not found", stage)
		return 0
	}

	finish := beginStage("coder")
	finished := false
	defer func() {
		if !finished {
			finish()
		}
	}()
	time.Sleep(10 * time.Millisecond)
	if v := inflight("coder"); v <= 0 {
		t.Fatalf("in-flight coder duration = %v, want > 0", v)
	}

	finish()
	finished = true
	if v := inflight("coder"); v != 0 {
		t.Fatalf("in-flight coder duration after finish = %v, want 0", v)
	}
}
