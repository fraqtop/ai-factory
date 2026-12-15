package main

import (
	"context"
	"errors"
	"slices"
	"testing"
)

func TestLoadConfigAgentRoles(t *testing.T) {
	t.Setenv("ARCHITECT_AGENT", "custom-architect")
	t.Setenv("ARCHITECT_FALLBACK_AGENT", "custom-architect-fallback")
	t.Setenv("REVIEWER_AGENT", "custom-reviewer")
	t.Setenv("REVIEWER_FALLBACK_AGENT", "custom-reviewer-fallback")

	cfg := loadConfig()
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"architect", cfg.ArchitectAgent, "custom-architect"},
		{"architect fallback", cfg.ArchitectFallbackAgent, "custom-architect-fallback"},
		{"reviewer", cfg.ReviewerAgent, "custom-reviewer"},
		{"reviewer fallback", cfg.ReviewerFallbackAgent, "custom-reviewer-fallback"},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s agent = %q, want %q", tt.name, tt.got, tt.want)
		}
	}
}

func TestLoadConfigAgentRoleDefaults(t *testing.T) {
	for _, key := range []string{
		"ARCHITECT_AGENT",
		"ARCHITECT_FALLBACK_AGENT",
		"REVIEWER_AGENT",
		"REVIEWER_FALLBACK_AGENT",
	} {
		t.Setenv(key, "")
	}

	cfg := loadConfig()
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"architect", cfg.ArchitectAgent, defaultArchitectAgent},
		{"architect fallback", cfg.ArchitectFallbackAgent, defaultArchitectFallbackAgent},
		{"reviewer", cfg.ReviewerAgent, defaultReviewerAgent},
		{"reviewer fallback", cfg.ReviewerFallbackAgent, defaultReviewerFallbackAgent},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s agent = %q, want %q", tt.name, tt.got, tt.want)
		}
	}
}

func TestRunAgentWithFallback(t *testing.T) {
	t.Run("primary succeeds without fallback", func(t *testing.T) {
		var calls []string
		out, err := runAgentWithFallback(t.Context(), "architect", "architect-fallback", func(agent string) (string, error) {
			calls = append(calls, agent)
			return "primary output", nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out != "primary output" {
			t.Fatalf("output = %q, want %q", out, "primary output")
		}
		if !slices.Equal(calls, []string{"architect"}) {
			t.Fatalf("calls = %v, want only the primary agent", calls)
		}
	})

	t.Run("fallback succeeds after primary failure", func(t *testing.T) {
		primaryErr := errors.New("connection refused")
		var calls []string
		out, err := runAgentWithFallback(t.Context(), "architect", "architect-fallback", func(agent string) (string, error) {
			calls = append(calls, agent)
			if agent == "architect" {
				return "partial primary output", primaryErr
			}
			return "fallback output", nil
		})
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if out != "fallback output" {
			t.Fatalf("output = %q, want %q", out, "fallback output")
		}
		if !slices.Equal(calls, []string{"architect", "architect-fallback"}) {
			t.Fatalf("calls = %v, want primary then fallback", calls)
		}
	})

	t.Run("both attempts fail", func(t *testing.T) {
		primaryErr := errors.New("connection refused")
		fallbackErr := errors.New("invalid api key")
		var calls []string
		out, err := runAgentWithFallback(t.Context(), "architect", "architect-fallback", func(agent string) (string, error) {
			calls = append(calls, agent)
			if agent == "architect" {
				return "partial primary output", primaryErr
			}
			return "", fallbackErr
		})
		if !errors.Is(err, primaryErr) {
			t.Fatalf("error %v does not wrap the primary error", err)
		}
		if !errors.Is(err, fallbackErr) {
			t.Fatalf("error %v does not wrap the fallback error", err)
		}
		if out != "partial primary output" {
			t.Fatalf("output = %q, want the primary output", out)
		}
		if !slices.Equal(calls, []string{"architect", "architect-fallback"}) {
			t.Fatalf("calls = %v, want primary then fallback", calls)
		}
	})

	t.Run("fallback disabled or identical", func(t *testing.T) {
		for _, fallback := range []string{"", "architect"} {
			calls := 0
			_, err := runAgentWithFallback(t.Context(), "architect", fallback, func(string) (string, error) {
				calls++
				return "", errors.New("connection refused")
			})
			if err == nil {
				t.Fatalf("fallback %q: expected an error", fallback)
			}
			if calls != 1 {
				t.Fatalf("fallback %q: calls = %d, want 1", fallback, calls)
			}
		}
	})

	t.Run("cancellation is not retried", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		calls := 0
		_, err := runAgentWithFallback(ctx, "architect", "architect-fallback", func(string) (string, error) {
			calls++
			return "", context.Canceled
		})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want context.Canceled", err)
		}
		if calls != 1 {
			t.Fatalf("calls = %d, want no fallback after cancellation", calls)
		}
	})

	t.Run("cancellation during the primary run is not retried", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())

		calls := 0
		primaryErr := errors.New("connection refused")
		_, err := runAgentWithFallback(ctx, "architect", "architect-fallback", func(string) (string, error) {
			calls++
			cancel()
			return "", primaryErr
		})
		if !errors.Is(err, primaryErr) {
			t.Fatalf("error = %v, want the primary error", err)
		}
		if calls != 1 {
			t.Fatalf("calls = %d, want no fallback after cancellation", calls)
		}
	})
}
