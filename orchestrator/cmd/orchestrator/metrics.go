package main

import (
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
		[]string{"repo", "status"}, // status: "success" | "failed"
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
)

func init() {
	prometheus.MustRegister(
		tasksTotal,
		activeTasks,
		stageDuration,
		reviewLoops,
		ciRuns,
	)
}
