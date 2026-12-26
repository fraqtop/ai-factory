package main

import (
	"slices"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// Pipeline metrics exposed on GET /metrics. Registered with the default
// registry so promhttp.Handler() serves them without any wiring in main().
var (
	tasksTotal = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "ai_factory_tasks_total",
			Help: "Issues processed by the AI pipeline.",
		},
		[]string{"repo", "status"}, // status: "success" | "failed" | "no_changes" | "decomposed"
	)

	activeTasks = prometheus.NewGauge(
		prometheus.GaugeOpts{
			Name: "ai_factory_active_tasks",
			Help: "Issues currently being processed.",
		},
	)

	stageDuration = prometheus.NewHistogramVec(
		prometheus.HistogramOpts{
			Name:    "ai_factory_stage_duration_seconds",
			Help:    "Duration of pipeline stages in seconds.",
			Buckets: []float64{5, 15, 30, 60, 120, 300, 600, 900, 1200, 1800, 2700, 3600},
		},
		[]string{"stage"},
	)

	reviewLoops = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "ai_factory_review_loops_total",
			Help: "Revision iterations requested by the reviewer (REQUEST CHANGES).",
		},
		[]string{"repo"},
	)

	ciRuns = prometheus.NewCounterVec(
		prometheus.CounterOpts{
			Name: "ai_factory_ci_runs_total",
			Help: "CI runs counted by result.",
		},
		[]string{"repo", "result"}, // result: "success" | "failure" | "timeout" | "skipped" | "gate-failure" | "gate-timeout"
	)

	stageInFlightDesc = prometheus.NewDesc(
		"ai_factory_stage_inflight_seconds",
		"Elapsed seconds of pipeline stages currently in progress.",
		[]string{"stage"},
		nil,
	)

	stageTracker = &stageInFlight{
		starts: make(map[string][]time.Time),
	}
)

// knownStages lists every stage label used by the pipeline. The in-flight
// collector emits one series per known stage even when idle (value 0), so a
// scrape always exposes the metric and dashboards can filter it with `> 0`.
var knownStages = []string{"scout", "architect", "decompose", "coder", "ci", "reviewer", "indexer"}

// knownTaskStatuses and knownCIResults enumerate every label value of the
// task and CI counters. preinitializeRepoMetrics creates their zero series so
// Prometheus sees a zero baseline before the first event; otherwise
// `increase(...[$__range])` silently drops the first increment (a counter
// series born at 1 has nothing to increase from).
var (
	knownTaskStatuses = []string{"success", "failed", "no_changes", "decomposed"}
	knownCIResults    = []string{"success", "failure", "timeout", "skipped", "gate-failure", "gate-timeout"}
)

// preinitializeRepoMetrics creates zero-valued counter series for every task
// status, CI result and the review-loop counter of repo. It is called for all
// repos at startup (syncAllRepoLabels) and for a newly seen repo when a task
// starts, so the next scrape contains a zero baseline before the first
// increment and increase() over any dashboard range counts that first event.
func preinitializeRepoMetrics(repo string) {
	if repo == "" {
		return
	}
	for _, status := range knownTaskStatuses {
		tasksTotal.WithLabelValues(repo, status)
	}
	for _, result := range knownCIResults {
		ciRuns.WithLabelValues(repo, result)
	}
	reviewLoops.WithLabelValues(repo)
}

// stageInFlight tracks start times of pipeline stages that are still running.
// Completed stages are recorded in stageDuration when finish is called.
type stageInFlight struct {
	mu     sync.Mutex
	starts map[string][]time.Time
}

// begin marks stage as in flight and returns a finish callback that clears the
// in-flight series and observes the completed run in the duration histogram.
// The callback must be called even when the stage fails or is cancelled.
func beginStage(stage string) func() {
	start := time.Now()
	stageTracker.mu.Lock()
	stageTracker.starts[stage] = append(stageTracker.starts[stage], start)
	stageTracker.mu.Unlock()

	return func() {
		stageTracker.mu.Lock()
		starts := stageTracker.starts[stage]
		if i := slices.Index(starts, start); i >= 0 {
			starts = slices.Delete(starts, i, i+1)
		}
		if len(starts) == 0 {
			delete(stageTracker.starts, stage)
		} else {
			stageTracker.starts[stage] = starts
		}
		stageTracker.mu.Unlock()

		stageDuration.WithLabelValues(stage).Observe(time.Since(start).Seconds())
	}
}

// Describe implements prometheus.Collector.
func (s *stageInFlight) Describe(ch chan<- *prometheus.Desc) {
	ch <- stageInFlightDesc
}

// Collect implements prometheus.Collector, reporting the summed elapsed time of
// all currently running instances of each stage.
func (s *stageInFlight) Collect(ch chan<- prometheus.Metric) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, stage := range knownStages {
		var elapsed float64
		for _, start := range s.starts[stage] {
			elapsed += now.Sub(start).Seconds()
		}
		ch <- prometheus.MustNewConstMetric(stageInFlightDesc, prometheus.GaugeValue, elapsed, stage)
	}
}

func init() {
	// Expose zero-valued histogram series for every known stage from the first
	// scrape, so increase() over any range includes the first real event and
	// dashboards stay meaningful right after an orchestrator restart.
	for _, stage := range knownStages {
		stageDuration.WithLabelValues(stage)
	}

	prometheus.MustRegister(
		tasksTotal,
		activeTasks,
		stageDuration,
		reviewLoops,
		ciRuns,
		stageTracker,
	)
}
