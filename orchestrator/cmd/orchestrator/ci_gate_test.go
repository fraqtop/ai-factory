package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	codegitea "code.gitea.io/sdk/gitea"
)

// statusServer serves the SDK's combined-status endpoint
// (GET /repos/{owner}/{repo}/commits/{sha}/status) with a canned payload.
func statusServer(t *testing.T, body string, code int) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/commits/") || !strings.HasSuffix(r.URL.Path, "/status") {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(srv.Close)
	return srv
}

func newStatusClient(t *testing.T, url string) *codegitea.Client {
	t.Helper()
	client, err := codegitea.NewClient(url, codegitea.SetToken("dummy-token"))
	if err != nil {
		t.Fatalf("new client: %v", err)
	}
	return client
}

// shortenCIKnobs lowers the polling interval and grace period so tests resolve
// quickly; the production values are restored on cleanup.
func shortenCIKnobs(t *testing.T, pollInterval, grace time.Duration) {
	t.Helper()
	oldPoll, oldGrace := ciPollInterval, ciGracePeriod
	ciPollInterval, ciGracePeriod = pollInterval, grace
	t.Cleanup(func() { ciPollInterval, ciGracePeriod = oldPoll, oldGrace })
}

const combinedPending = `{"state":"pending","sha":"abc","total_count":2,"statuses":[
	{"id":1,"status":"pending","context":"CI / unit-and-lint (push)","description":"running"},
	{"id":2,"status":"pending","context":"CI / e2e-integration (push)","description":"queued"}
]}`

const combinedFailure = `{"state":"failure","sha":"abc","total_count":2,"statuses":[
	{"id":1,"status":"success","context":"CI / unit-and-lint (push)","description":"ok"},
	{"id":2,"status":"failure","context":"CI / e2e-integration (push)","description":"e2e failed"}
]}`

const combinedSuccess = `{"state":"success","sha":"abc","total_count":2,"statuses":[
	{"id":1,"status":"success","context":"CI / unit-and-lint (push)","description":"ok"},
	{"id":2,"status":"success","context":"CI / e2e-integration (push)","description":"ok"}
]}`

// TestCheckCIGateSuccess asserts the gate returns "success" immediately when the
// combined status is already green — the common case after a successful main poll.
func TestCheckCIGateSuccess(t *testing.T) {
	shortenCIKnobs(t, 10*time.Millisecond, 20*time.Millisecond)
	fake := statusServer(t, combinedSuccess, http.StatusOK)
	client := newStatusClient(t, fake.URL)

	outcome, feedback := checkCIGate(context.Background(), client, "fraq", "demo", "abc", 2*time.Second)
	if outcome != "success" {
		t.Errorf("outcome = %q, want success (feedback %q)", outcome, feedback)
	}
	if feedback != "" {
		t.Errorf("feedback = %q, want empty on success", feedback)
	}
}

// TestCheckCIGateFailure asserts the gate returns "failure" with a status summary
// naming the failed job, so the coder feedback identifies what broke.
func TestCheckCIGateFailure(t *testing.T) {
	shortenCIKnobs(t, 10*time.Millisecond, 20*time.Millisecond)
	fake := statusServer(t, combinedFailure, http.StatusOK)
	client := newStatusClient(t, fake.URL)

	outcome, feedback := checkCIGate(context.Background(), client, "fraq", "demo", "abc", 2*time.Second)
	if outcome != "failure" {
		t.Fatalf("outcome = %q, want failure", outcome)
	}
	if !strings.Contains(feedback, "e2e-integration") {
		t.Errorf("feedback = %q, want it to name the failed job", feedback)
	}
}

// TestCheckCIGatePendingThenSuccess covers the most likely real-world gate
// scenario after a main-poll timeout: CI resolves while the gate is waiting.
func TestCheckCIGatePendingThenSuccess(t *testing.T) {
	shortenCIKnobs(t, 10*time.Millisecond, 20*time.Millisecond)

	var calls atomic.Int64
	fake := httptest.NewServer(giteaVersionHandler(func(w http.ResponseWriter, r *http.Request) {
		if !strings.Contains(r.URL.Path, "/commits/") || !strings.HasSuffix(r.URL.Path, "/status") {
			http.NotFound(w, r)
			return
		}
		body := combinedPending
		if calls.Add(1) > 1 {
			body = combinedSuccess
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(fake.Close)
	client := newStatusClient(t, fake.URL)

	outcome, _ := checkCIGate(context.Background(), client, "fraq", "demo", "abc", 2*time.Second)
	if outcome != "success" {
		t.Errorf("outcome = %q, want success after pending resolves", outcome)
	}
}

// TestCheckCIGateTimeoutPending asserts that a still-pending status exhausts the
// budget and yields "timeout" — the fail-safe input for markFailed at finalize.
func TestCheckCIGateTimeoutPending(t *testing.T) {
	shortenCIKnobs(t, 10*time.Millisecond, 20*time.Millisecond)
	fake := statusServer(t, combinedPending, http.StatusOK)
	client := newStatusClient(t, fake.URL)

	start := time.Now()
	outcome, _ := checkCIGate(context.Background(), client, "fraq", "demo", "abc", 50*time.Millisecond)
	if outcome != "timeout" {
		t.Errorf("outcome = %q, want timeout", outcome)
	}
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("gate took %v, expected to respect the short budget", elapsed)
	}
}

// TestCheckCIGateNoStatusesIsNone asserts that a commit with no statuses at all
// resolves to "none" after the grace period — the same semantics as the main
// poll's "no CI configured" path — instead of burning the whole budget.
func TestCheckCIGateNoStatusesIsNone(t *testing.T) {
	shortenCIKnobs(t, 5*time.Millisecond, 20*time.Millisecond)
	fake := statusServer(t, `{"state":"success","sha":"abc","total_count":0,"statuses":[]}`, http.StatusOK)
	client := newStatusClient(t, fake.URL)

	outcome, _ := checkCIGate(context.Background(), client, "fraq", "demo", "abc", 2*time.Second)
	if outcome != "none" {
		t.Errorf("outcome = %q, want none when no statuses ever appear", outcome)
	}
}

// TestCheckCIGateToleratesAPIErrors asserts transient Gitea errors do not pass an
// unconfirmed commit: the gate keeps retrying until the budget expires.
func TestCheckCIGateToleratesAPIErrors(t *testing.T) {
	shortenCIKnobs(t, 5*time.Millisecond, 20*time.Millisecond)
	fake := statusServer(t, `{"message":"internal error"}`, http.StatusInternalServerError)
	client := newStatusClient(t, fake.URL)

	outcome, _ := checkCIGate(context.Background(), client, "fraq", "demo", "abc", 50*time.Millisecond)
	if outcome != "timeout" {
		t.Errorf("outcome = %q, want timeout when the API keeps failing", outcome)
	}
}

// TestPollCIRespectsTimeout asserts pollCI uses the passed budget: a pending
// status with a short timeout yields "timeout" instead of blocking forever.
func TestPollCIRespectsTimeout(t *testing.T) {
	shortenCIKnobs(t, 5*time.Millisecond, 20*time.Millisecond)
	fake := statusServer(t, combinedPending, http.StatusOK)
	client := newStatusClient(t, fake.URL)

	_, outcome, err := pollCI(context.Background(), client, "fraq", "demo", "abc", 50*time.Millisecond)
	if err != nil {
		t.Fatalf("pollCI error: %v", err)
	}
	if outcome != "timeout" {
		t.Errorf("outcome = %q, want timeout", outcome)
	}
}

// TestPollCISuccess asserts an already-green commit resolves immediately.
func TestPollCISuccess(t *testing.T) {
	shortenCIKnobs(t, 5*time.Millisecond, 20*time.Millisecond)
	fake := statusServer(t, combinedSuccess, http.StatusOK)
	client := newStatusClient(t, fake.URL)

	_, outcome, err := pollCI(context.Background(), client, "fraq", "demo", "abc", 2*time.Second)
	if err != nil {
		t.Fatalf("pollCI error: %v", err)
	}
	if outcome != "success" {
		t.Errorf("outcome = %q, want success", outcome)
	}
}

// TestLoadConfigCITimeout asserts CI_TIMEOUT_MINUTES is parsed into the config
// duration and that invalid/zero/negative values fall back to the default.
func TestLoadConfigCITimeout(t *testing.T) {
	t.Run("explicit value", func(t *testing.T) {
		t.Setenv("CI_TIMEOUT_MINUTES", "42")
		if got := loadConfig().CITimeout; got != 42*time.Minute {
			t.Errorf("CITimeout = %v, want 42m", got)
		}
	})
	t.Run("invalid falls back to default", func(t *testing.T) {
		t.Setenv("CI_TIMEOUT_MINUTES", "abc")
		if got := loadConfig().CITimeout; got != time.Duration(defaultCITimeoutMinutes)*time.Minute {
			t.Errorf("CITimeout = %v, want default %dm", got, defaultCITimeoutMinutes)
		}
	})
	t.Run("zero falls back to default", func(t *testing.T) {
		t.Setenv("CI_TIMEOUT_MINUTES", "0")
		if got := loadConfig().CITimeout; got != time.Duration(defaultCITimeoutMinutes)*time.Minute {
			t.Errorf("CITimeout = %v, want default %dm", got, defaultCITimeoutMinutes)
		}
	})
	t.Run("negative falls back to default", func(t *testing.T) {
		t.Setenv("CI_TIMEOUT_MINUTES", "-5")
		if got := loadConfig().CITimeout; got != time.Duration(defaultCITimeoutMinutes)*time.Minute {
			t.Errorf("CITimeout = %v, want default %dm", got, defaultCITimeoutMinutes)
		}
	})
}
