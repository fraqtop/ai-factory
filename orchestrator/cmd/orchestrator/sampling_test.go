package main

import (
	"encoding/json/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestRoleForAgent(t *testing.T) {
	cases := []struct{ agent, role string }{
		{defaultScoutAgent, "scout"},
		{defaultArchitectAgent, "architect"},
		{defaultArchitectFallbackAgent, "architect"},
		{defaultCoderAgent, "coder"},
		{coderAgentMid, "coder"},
		{coderAgentHeavy, "coder"},
		{defaultFallbackAgent, "coder"},
		{defaultReviewerAgent, "reviewer"},
		{defaultReviewerFallbackAgent, "reviewer"},
		{"custom-scout", "custom-scout"},
	}
	for _, tc := range cases {
		if got := roleForAgent(tc.agent); got != tc.role {
			t.Errorf("roleForAgent(%q) = %q, want %q", tc.agent, got, tc.role)
		}
	}
}

func TestParseRoleSamplingEnv(t *testing.T) {
	got := parseRoleSamplingEnv("scout=0.25:0.85:20,coder=0.2:0.9:20,architect=0.4:0.9:20,reviewer=0.5:0.92:25")
	if len(got) != 4 {
		t.Fatalf("parsed %d entries, want 4", len(got))
	}
	r := got["reviewer"]
	if r.Temperature == nil || *r.Temperature != 0.5 || r.TopP == nil || *r.TopP != 0.92 || r.TopK == nil || *r.TopK != 25 {
		t.Errorf("reviewer override = %+v, want 0.5/0.92/25", r)
	}
	if parseRoleSamplingEnv("") != nil {
		t.Error("empty env must yield nil")
	}
	if parseRoleSamplingEnv("garbage,=1:2:3,coder=0.2:0.9,coder=x:0.9:20,coder=3:0.9:20") != nil {
		t.Error("all-malformed env must yield nil")
	}
	if got := parseRoleSamplingEnv("coder=0.1:0.8:10"); len(got) != 1 || *got["coder"].TopK != 10 {
		t.Errorf("single valid entry not parsed: %+v", got)
	}
}

func TestLoadRoleSamplingFile(t *testing.T) {
	dir := t.TempDir()
	missing, err := loadRoleSamplingFile(filepath.Join(dir, "absent.json"))
	if err != nil || missing != nil {
		t.Errorf("missing file = (%v, %v), want (nil, nil)", missing, err)
	}
	path := filepath.Join(dir, "role-sampling.json")
	if err := os.WriteFile(path, []byte(`{"reviewer":{"temperature":0.7,"top_p":0.95},"scout":"bad"}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := loadRoleSamplingFile(path)
	if err != nil {
		t.Fatalf("load valid file: %v", err)
	}
	r := got["reviewer"]
	if r.Temperature == nil || *r.Temperature != 0.7 || r.TopP == nil || *r.TopP != 0.95 || r.TopK != nil {
		t.Errorf("partial entry = %+v, want temperature/top_p set, top_k nil", r)
	}
	if _, ok := got["scout"]; ok {
		t.Error("malformed entry must be skipped")
	}
	if err := os.WriteFile(path, []byte(`{not json`), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRoleSamplingFile(path); err == nil {
		t.Error("malformed JSON must return an error")
	}
	if err := os.WriteFile(path, []byte(`{"coder":{"temperature":9,"top_p":-1,"top_k":-5}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err = loadRoleSamplingFile(path)
	if err != nil {
		t.Fatalf("load out-of-range file: %v", err)
	}
	c := got["coder"]
	if c.Temperature != nil || c.TopP != nil || c.TopK != nil {
		t.Errorf("out-of-range fields must be dropped, got %+v", c)
	}
}

func TestSamplingResolvePrecedence(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "role-sampling.json")

	// default only
	s, source, ok := samplingSettings{}.resolve("reviewer")
	if !ok || source != "default" || s.Temperature != 0.5 || s.TopP != 0.92 || s.TopK != 25 {
		t.Errorf("default resolve = (%+v, %q, %v), want reviewer defaults", s, source, ok)
	}

	// env overrides default
	env := parseRoleSamplingEnv("reviewer=0.6:0.9:30")
	s, source, ok = samplingSettings{env: env}.resolve("reviewer")
	if !ok || source != "env" || s.Temperature != 0.6 || s.TopK != 30 {
		t.Errorf("env resolve = (%+v, %q, %v), want env values", s, source, ok)
	}

	// file overrides env per field; unset fields fall through to env/default
	if err := os.WriteFile(path, []byte(`{"reviewer":{"temperature":0.8}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	s, source, ok = samplingSettings{env: env, file: path}.resolve("reviewer")
	if !ok || source != "file" || s.Temperature != 0.8 || s.TopP != 0.9 || s.TopK != 30 {
		t.Errorf("file-over-env resolve = (%+v, %q, %v), want file temperature + env top_p/top_k", s, source, ok)
	}

	// unknown role with no configuration sends nothing
	if _, _, ok := (samplingSettings{}).resolve("custom-agent"); ok {
		t.Error("unconfigured custom role must not resolve")
	}
}

// TestSamplingResolveNoOpFileEntryKeepsSource asserts a file entry that writes
// nothing — an empty object or one whose fields are all dropped by range
// validation — does not claim the "file" source: it stays "default" (or "env"
// when env contributed), so the "agent sampling" log never lies.
func TestSamplingResolveNoOpFileEntryKeepsSource(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "role-sampling.json")

	// Empty object for the role: nothing applied, source stays "default".
	if err := os.WriteFile(path, []byte(`{"reviewer":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	s, source, ok := samplingSettings{file: path}.resolve("reviewer")
	if !ok || source != "default" || s.Temperature != 0.5 || s.TopP != 0.92 || s.TopK != 25 {
		t.Errorf("empty file entry resolve = (%+v, %q, %v), want unchanged defaults with source %q", s, source, ok, "default")
	}

	// All fields out of range: every field is dropped by validation, so nothing
	// is applied and the source stays "default".
	if err := os.WriteFile(path, []byte(`{"reviewer":{"temperature":9,"top_p":-1,"top_k":-5}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	s, source, ok = samplingSettings{file: path}.resolve("reviewer")
	if !ok || source != "default" || s.Temperature != 0.5 || s.TopP != 0.92 || s.TopK != 25 {
		t.Errorf("out-of-range file entry resolve = (%+v, %q, %v), want unchanged defaults with source %q", s, source, ok, "default")
	}

	// With an env override present, a no-op file entry must not steal the
	// source: it stays "env" with the env values.
	env := parseRoleSamplingEnv("reviewer=0.6:0.9:30")
	if err := os.WriteFile(path, []byte(`{"reviewer":{}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	s, source, ok = samplingSettings{env: env, file: path}.resolve("reviewer")
	if !ok || source != "env" || s.Temperature != 0.6 || s.TopP != 0.9 || s.TopK != 30 {
		t.Errorf("empty file entry over env resolve = (%+v, %q, %v), want env values with source %q", s, source, ok, "env")
	}
}

func TestOpencodeArgsModel(t *testing.T) {
	args := opencodeArgs("reviewer", "mac/qwen4-35b-a3b", "brief text")
	idx := slices.Index(args, "--model")
	if idx < 0 || idx+1 >= len(args) || args[idx+1] != "mac/qwen4-35b-a3b" {
		t.Errorf("args must pin the model: %v", args)
	}
	if args[len(args)-1] != "brief text" {
		t.Errorf("brief must stay last: %v", args)
	}
	if slices.Contains(opencodeArgs("coder", "", "brief text"), "--model") {
		t.Error("empty model must omit --model")
	}
}

func TestHeadlessConfigContentSampling(t *testing.T) {
	content := headlessConfigContent("reviewer", &sampling{Temperature: 0.5, TopP: 0.92, TopK: 25})
	var doc map[string]any
	if err := json.UnmarshalRead(strings.NewReader(content), &doc); err != nil {
		t.Fatalf("content must be valid JSON: %v", err)
	}
	policies, ok := doc["policies"].([]any)
	if !ok || len(policies) != 3 {
		t.Errorf("policies must survive the merge: %v", doc["policies"])
	}
	agents, ok := doc["agent"].(map[string]any)
	if !ok {
		t.Fatalf("agent override missing: %v", doc)
	}
	rev, ok := agents["reviewer"].(map[string]any)
	if !ok {
		t.Fatalf("reviewer override missing: %v", agents)
	}
	if rev["temperature"] != 0.5 || rev["top_p"] != 0.92 || rev["top_k"] != float64(25) {
		t.Errorf("sampling fields = %v, want 0.5/0.92/25", rev)
	}
	if got := headlessConfigContent("reviewer", nil); got != headlessPoliciesContent {
		t.Error("nil sampling must yield the policies-only content")
	}
}

func TestAgentModel(t *testing.T) {
	dir := t.TempDir()
	agentsDir := filepath.Join(dir, "agents")
	if err := os.MkdirAll(agentsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, "reviewer.md"), []byte("---\ndescription: x\nmodel: mac/qwen4-35b-a3b\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := agentModel(dir, "reviewer"); got != "mac/qwen4-35b-a3b" {
		t.Errorf("agentModel = %q, want mac/qwen4-35b-a3b", got)
	}
	if got := agentModel(dir, "absent"); got != "" {
		t.Errorf("missing agent file = %q, want empty", got)
	}
	if err := os.WriteFile(filepath.Join(agentsDir, "nomodel.md"), []byte("---\ndescription: x\n---\nbody\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := agentModel(dir, "nomodel"); got != "" {
		t.Errorf("frontmatter without model = %q, want empty", got)
	}
}
