package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestLoadConfigAgentRoles(t *testing.T) {
	t.Setenv("SCOUT_AGENT", "custom-scout")
	t.Setenv("ARCHITECT_AGENT", "custom-architect")
	t.Setenv("ARCHITECT_FALLBACK_AGENT", "custom-architect-fallback")
	t.Setenv("REVIEWER_AGENT", "custom-reviewer")
	t.Setenv("FALLBACK_AGENT", "custom-fallback")

	cfg := loadConfig()
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"scout", cfg.ScoutAgent, "custom-scout"},
		{"architect", cfg.ArchitectAgent, "custom-architect"},
		{"architectFallback", cfg.ArchitectFallbackAgent, "custom-architect-fallback"},
		{"reviewer", cfg.ReviewerAgent, "custom-reviewer"},
		{"fallback", cfg.FallbackAgent, "custom-fallback"},
	}
	for _, tt := range tests {
		if tt.got != tt.want {
			t.Errorf("%s agent = %q, want %q", tt.name, tt.got, tt.want)
		}
	}
}

func TestLoadConfigAgentRoleDefaults(t *testing.T) {
	for _, key := range []string{
		"SCOUT_AGENT",
		"ARCHITECT_AGENT",
		"ARCHITECT_FALLBACK_AGENT",
		"REVIEWER_AGENT",
		"FALLBACK_AGENT",
	} {
		t.Setenv(key, "")
	}

	cfg := loadConfig()
	tests := []struct {
		name string
		got  string
		want string
	}{
		{"scout", cfg.ScoutAgent, defaultScoutAgent},
		{"architect", cfg.ArchitectAgent, defaultArchitectAgent},
		{"architectFallback", cfg.ArchitectFallbackAgent, defaultArchitectFallbackAgent},
		{"reviewer", cfg.ReviewerAgent, defaultReviewerAgent},
		{"fallback", cfg.FallbackAgent, defaultFallbackAgent},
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
func TestLoadConfigAgentTimeout(t *testing.T) {
	t.Run("env override", func(t *testing.T) {
		t.Setenv("AGENT_TIMEOUT_MINUTES", "45")
		if got := loadConfig().AgentTimeout; got != 45*time.Minute {
			t.Fatalf("AgentTimeout = %v, want 45m", got)
		}
	})
	t.Run("default when unset", func(t *testing.T) {
		t.Setenv("AGENT_TIMEOUT_MINUTES", "")
		if got := loadConfig().AgentTimeout; got != defaultAgentTimeoutMinutes*time.Minute {
			t.Fatalf("AgentTimeout = %v, want %v", got, defaultAgentTimeoutMinutes*time.Minute)
		}
	})
	t.Run("invalid values fall back to the default", func(t *testing.T) {
		for _, v := range []string{"abc", "0", "-5"} {
			t.Setenv("AGENT_TIMEOUT_MINUTES", v)
			if got := loadConfig().AgentTimeout; got != defaultAgentTimeoutMinutes*time.Minute {
				t.Fatalf("AGENT_TIMEOUT_MINUTES=%q: AgentTimeout = %v, want the default", v, got)
			}
		}
	})
}
func TestRunAgentWithFallbackTimeouts(t *testing.T) {
	timeoutErr := func() error { return fmt.Errorf("opencode reviewer: %w: signal: killed", errAgentTimeout) }
	t.Run("primary timeout does not try fallback", func(t *testing.T) {
		var calls []string
		out, err := runAgentWithFallback(t.Context(), "reviewer", "reviewer-fallback", func(agent string) (string, error) {
			calls = append(calls, agent)
			return "partial output", timeoutErr()
		})
		if !errors.Is(err, errAgentTimeout) {
			t.Fatalf("error = %v, want it to wrap errAgentTimeout", err)
		}
		if out != "partial output" {
			t.Fatalf("output = %q, want the primary output", out)
		}
		if !slices.Equal(calls, []string{"reviewer"}) {
			t.Fatalf("calls = %v, want only the primary attempt", calls)
		}
	})
	t.Run("fallback timeout reports a timeout", func(t *testing.T) {
		primaryErr := errors.New("connection refused")
		var calls []string
		out, err := runAgentWithFallback(t.Context(), "reviewer", "reviewer-fallback", func(agent string) (string, error) {
			calls = append(calls, agent)
			if agent == "reviewer" {
				return "partial primary output", primaryErr
			}
			return "", timeoutErr()
		})
		if !errors.Is(err, errAgentsFailed) {
			t.Fatalf("error = %v, want it to wrap errAgentsFailed", err)
		}
		if !errors.Is(err, errAgentTimeout) {
			t.Fatalf("error = %v, want it to wrap errAgentTimeout", err)
		}
		if out != "partial primary output" {
			t.Fatalf("output = %q, want the primary output", out)
		}
		if !slices.Equal(calls, []string{"reviewer", "reviewer-fallback"}) {
			t.Fatalf("calls = %v, want primary then fallback", calls)
		}
	})
}
func TestAgentStageFailure(t *testing.T) {
	o := &orchestrator{cfg: config{AgentTimeout: 30 * time.Minute}}
	tests := []struct {
		name     string
		err      error
		contains []string
	}{
		{
			name:     "timeout names the knob",
			err:      fmt.Errorf("opencode reviewer: %w: signal: killed", errAgentTimeout),
			contains: []string{"ревьюер", "агент упёрся в таймаут", "30 мин", "AGENT_TIMEOUT_MINUTES"},
		},
		{
			name:     "other failure points at the log",
			err:      errors.New("connection refused"),
			contains: []string{"ревьюер", "завершился с ошибкой", "логах оркестратора"},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			msg := o.agentStageFailure("ревьюер", tt.err)
			for _, s := range tt.contains {
				if !strings.Contains(msg, s) {
					t.Errorf("message %q does not contain %q", msg, s)
				}
			}
		})
	}
}

// TestRunAgentFallbackInheritsPrimaryRoleSampling asserts a fallback run keeps
// the primary agent's sampling role: architect (defaults 0.4/0.9/20) failing
// over to the generic fallback (own mapping "coder", temperature 0.2) must
// still sample at architect parameters — the fallback agent name must not
// re-derive the role.
func TestRunAgentFallbackInheritsPrimaryRoleSampling(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("FAKE_AGENT_LOG", filepath.Join(dir, "cfg"))
	fakeBin := filepath.Join(dir, "opencode-fake")
	script := `#!/bin/sh
prev=""
agent=""
for a in "$@"; do
  if [ "$prev" = "--agent" ]; then agent="$a"; fi
  prev="$a"
done
printf '%s' "$OPENCODE_CONFIG_CONTENT" > "$FAKE_AGENT_LOG.$agent"
case "$agent" in
  architect) exit 1 ;;
  fallback) echo fallback-ok ;;
esac
`
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake opencode script: %v", err)
	}

	o := &orchestrator{cfg: config{OpenCodeBin: fakeBin, AgentTimeout: 30 * time.Second}}
	out, err := o.runAgent(t.Context(), dir, defaultArchitectAgent, defaultFallbackAgent, "brief")
	if err != nil || out != "fallback-ok" {
		t.Fatalf("runAgent = (%q, %v), want (%q, nil)", out, err, "fallback-ok")
	}

	raw, rerr := os.ReadFile(filepath.Join(dir, "cfg."+defaultFallbackAgent))
	if rerr != nil {
		t.Fatalf("read fallback config content: %v", rerr)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatalf("parse fallback config content %q: %v", raw, err)
	}
	agents, _ := doc["agent"].(map[string]any)
	cfg, _ := agents[defaultFallbackAgent].(map[string]any)
	if cfg == nil {
		t.Fatalf("fallback config has no agent.%s section: %s", defaultFallbackAgent, raw)
	}
	// Architect defaults: temperature 0.4, top_p 0.9, top_k 20. The fallback's
	// own "coder" mapping would give temperature 0.2.
	if got := cfg["temperature"]; got != float64(0.4) {
		t.Errorf("fallback temperature = %v, want 0.4 (architect role, not coder 0.2)", got)
	}
	if got := cfg["top_p"]; got != float64(0.9) {
		t.Errorf("fallback top_p = %v, want 0.9", got)
	}
	if got := cfg["top_k"]; got != float64(20) {
		t.Errorf("fallback top_k = %v, want 20", got)
	}
}

func TestRunAgentSharedStageDeadline(t *testing.T) {
	t.Run("primary timeout skips fallback", func(t *testing.T) {
		dir := t.TempDir()
		logPath := filepath.Join(dir, "agents.log")
		t.Setenv("FAKE_AGENT_LOG", logPath)
		fakeBin := filepath.Join(dir, "opencode-fake")
		script := `#!/bin/sh
prev=""
agent=""
for a in "$@"; do
  if [ "$prev" = "--agent" ]; then agent="$a"; fi
  prev="$a"
done
echo "$agent" >> "$FAKE_AGENT_LOG"
case "$agent" in
  coder) sleep 300 >/dev/null 2>&1 ;;
  fallback) echo fallback-ok ;;
esac
`
		if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake opencode script: %v", err)
		}

		o := &orchestrator{cfg: config{OpenCodeBin: fakeBin, AgentTimeout: 100 * time.Millisecond}}
		out, err := o.runAgent(t.Context(), dir, defaultCoderAgent, defaultFallbackAgent, "brief")
		if !errors.Is(err, errAgentTimeout) {
			t.Fatalf("error = %v, want it to wrap errAgentTimeout", err)
		}
		if out == "fallback-ok" {
			t.Fatalf("output = %q, fallback must not run after a primary timeout", out)
		}
		raw, rerr := os.ReadFile(logPath)
		if rerr != nil {
			t.Fatalf("read agent log: %v", rerr)
		}
		if got := strings.TrimSpace(string(raw)); got != defaultCoderAgent {
			t.Fatalf("agents called = %q, want only %q", got, defaultCoderAgent)
		}
	})

	t.Run("fallback shares the remaining deadline", func(t *testing.T) {
		dir := t.TempDir()
		logPath := filepath.Join(dir, "agents.log")
		t.Setenv("FAKE_AGENT_LOG", logPath)
		fakeBin := filepath.Join(dir, "opencode-fake")
		script := `#!/bin/sh
prev=""
agent=""
for a in "$@"; do
  if [ "$prev" = "--agent" ]; then agent="$a"; fi
  prev="$a"
done
echo "$agent" >> "$FAKE_AGENT_LOG"
case "$agent" in
  architect) sleep 0.25; exit 1 ;;
  fallback) sleep 0.35; echo fallback-ok ;;
esac
`
		if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
			t.Fatalf("write fake opencode script: %v", err)
		}

		o := &orchestrator{cfg: config{OpenCodeBin: fakeBin, AgentTimeout: 500 * time.Millisecond}}
		out, err := o.runAgent(t.Context(), dir, defaultArchitectAgent, defaultFallbackAgent, "brief")
		if !errors.Is(err, errAgentTimeout) {
			t.Fatalf("error = %v, want fallback to hit the shared deadline", err)
		}
		if out == "fallback-ok" {
			t.Fatalf("output = %q, fallback must not succeed past the shared deadline", out)
		}
		raw, rerr := os.ReadFile(logPath)
		if rerr != nil {
			t.Fatalf("read agent log: %v", rerr)
		}
		want := defaultArchitectAgent + "\n" + defaultFallbackAgent
		if got := strings.TrimSpace(string(raw)); got != want {
			t.Fatalf("agents called = %q, want primary then fallback", got)
		}
	})
}

func TestRunOpencodeTimeout(t *testing.T) {
	dir := t.TempDir()
	slowAgent := filepath.Join(dir, "slow-agent")
	// The redirection keeps the sleeping child from inheriting the command's
	// stdout/stderr pipes: exec only returns once every pipe writer is gone, so
	// an unredirected child would make Wait block until it exits on its own.
	if err := os.WriteFile(slowAgent, []byte("#!/bin/sh\nsleep 300 >/dev/null 2>&1\n"), 0o755); err != nil {
		t.Fatalf("write slow agent script: %v", err)
	}
	t.Run("own budget is labeled errAgentTimeout", func(t *testing.T) {
		_, err := runOpencode(t.Context(), slowAgent, dir, "reviewer", "", "brief", 100*time.Millisecond, samplingSettings{})
		if !errors.Is(err, errAgentTimeout) {
			t.Fatalf("error = %v, want it to wrap errAgentTimeout", err)
		}
	})
	t.Run("an earlier parent deadline is not an agent timeout", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		_, err := runOpencode(ctx, slowAgent, dir, "reviewer", "", "brief", 10*time.Minute, samplingSettings{})
		if errors.Is(err, errAgentTimeout) {
			t.Fatalf("error = %v, must not be labeled errAgentTimeout for a parent deadline", err)
		}
	})
	t.Run("cancellation surfaces context.Canceled", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		go func() {
			time.Sleep(50 * time.Millisecond)
			cancel()
		}()
		_, err := runOpencode(ctx, slowAgent, dir, "reviewer", "", "brief", 10*time.Minute, samplingSettings{})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("error = %v, want it to wrap context.Canceled", err)
		}
	})
}

// TestRunOpencodeKillsProcessGroup asserts cancellation kills the whole process
// group, not just the opencode parent: a backgrounded child of the agent shares
// the group (Setpgid) and must die with it — in production the --standalone
// server and the agents' test runners / MCP children live in the same group.
func TestRunOpencodeKillsProcessGroup(t *testing.T) {
	dir := t.TempDir()
	pidFile := filepath.Join(dir, "child.pid")
	script := filepath.Join(dir, "spawner")
	// Background a long-lived child, record its PID, then wait: shell and child
	// share one process group, so the group SIGKILL from Cancel takes both down.
	body := "#!/bin/sh\nsleep 300 &\necho $! > " + pidFile + "\nwait\n"
	if err := os.WriteFile(script, []byte(body), 0o755); err != nil {
		t.Fatalf("write spawner script: %v", err)
	}
	_, err := runOpencode(t.Context(), script, dir, "reviewer", "", "brief", 500*time.Millisecond, samplingSettings{})
	if !errors.Is(err, errAgentTimeout) {
		t.Fatalf("error = %v, want it to wrap errAgentTimeout", err)
	}
	data, rerr := os.ReadFile(pidFile)
	if rerr != nil {
		t.Fatalf("read child pid file: %v (child never started)", rerr)
	}
	pidStr := strings.TrimSpace(string(data))
	pid, perr := strconv.Atoi(pidStr)
	if perr != nil {
		t.Fatalf("parse child pid %q: %v", pidStr, perr)
	}
	// The group kill is synchronous with Cancel; poll briefly for the child to
	// disappear. A zombie (killed but unreaped) counts as dead too.
	deadline := time.Now().Add(2 * time.Second)
	for {
		raw, serr := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
		if serr != nil {
			break // gone: killed
		}
		s := string(raw)
		i := strings.LastIndex(s, ")")
		if i < 0 {
			break
		}
		if fields := strings.Fields(s[i+1:]); len(fields) > 0 && fields[0] != "Z" {
			if time.Now().After(deadline) {
				t.Fatalf("child pid %d still running (state %s): process group not killed", pid, fields[0])
			}
			time.Sleep(20 * time.Millisecond)
			continue
		}
		break // zombie: killed
	}
}

// TestAgentStageFailureWithSummary asserts the extended stage-failure message
// appends the fast-role reason for non-timeout failures and keeps the exact
// legacy messages for timeouts and when the summary is unavailable.
func TestAgentStageFailureWithSummary(t *testing.T) {
	srv := captureFastServer(t, "Причина: агент завершился с ошибкой компиляции.", nil)
	defer srv.Close()
	o := &orchestrator{cfg: config{AgentTimeout: 30 * time.Minute, LLMGatewayURL: srv.URL, GiteaToken: "tok"}}

	// Timeout: exact legacy message, no fast-role call.
	timeoutErr := fmt.Errorf("opencode reviewer: %w: signal: killed", errAgentTimeout)
	if got, want := o.agentStageFailureWithSummary(context.Background(), "ревьюер", timeoutErr), o.agentStageFailure("ревьюер", timeoutErr); got != want {
		t.Errorf("timeout message = %q, want the exact legacy message %q", got, want)
	}

	// Non-timeout failure: legacy message plus the fast-role reason.
	msg := o.agentStageFailureWithSummary(context.Background(), "кодер", errors.New("opencode coder: boom tok"))
	base := o.agentStageFailure("кодер", errors.New("x"))
	if !strings.HasPrefix(msg, base) {
		t.Errorf("message %q must start with the legacy message %q", msg, base)
	}
	if !strings.Contains(msg, "ошибкой компиляции") {
		t.Errorf("message %q must carry the fast-role reason", msg)
	}

	// Gateway failure: falls back to the exact legacy message.
	bad := echoServer(t, 502, "")
	defer bad.Close()
	o.cfg.LLMGatewayURL = bad.URL
	err := errors.New("opencode coder: boom")
	if got, want := o.agentStageFailureWithSummary(context.Background(), "кодер", err), o.agentStageFailure("кодер", err); got != want {
		t.Errorf("failure message = %q, want the exact legacy message %q", got, want)
	}

	// Disabled gateway: exact legacy message, zero HTTP.
	o.cfg.LLMGatewayURL = ""
	if got, want := o.agentStageFailureWithSummary(context.Background(), "кодер", err), o.agentStageFailure("кодер", err); got != want {
		t.Errorf("disabled message = %q, want the exact legacy message %q", got, want)
	}
}
