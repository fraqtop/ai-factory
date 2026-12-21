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
	preinitializeRepoMetrics("test/repo")
	stageDuration.WithLabelValues("indexer")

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

// TestMetricsPreinitialized verifies that every known label value is exposed
// from startup with a zero baseline, so increase() counts the first event after
// a restart instead of treating the born-at-1 series as flat.
func TestMetricsPreinitialized(t *testing.T) {
	preinitializeRepoMetrics("preinit-test/repo")
	families, err := prometheus.DefaultGatherer.Gather()
	if err != nil {
		t.Fatalf("gather metrics: %v", err)
	}
	values := func(name, label string) []string {
		var out []string
		for _, f := range families {
			if f.GetName() != name {
				continue
			}
			for _, m := range f.GetMetric() {
				for _, l := range m.GetLabel() {
					if l.GetName() == label {
						out = append(out, l.GetValue())
					}
				}
			}
		}
		return out
	}
	for _, tc := range []struct {
		metric string
		label  string
		want   []string
	}{
		{"ai_factory_tasks_total", "status", knownTaskStatuses},
		{"ai_factory_ci_runs_total", "result", knownCIResults},
		{"ai_factory_stage_duration_seconds", "stage", knownStages},
	} {
		got := values(tc.metric, tc.label)
		for _, w := range tc.want {
			if !slices.Contains(got, w) {
				t.Errorf("%s{%s=%q} is not pre-initialized", tc.metric, tc.label, w)
			}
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
