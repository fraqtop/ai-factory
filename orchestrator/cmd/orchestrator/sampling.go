package main

import (
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// Per-role sampling parameters. The same model can serve several pipeline
// roles (e.g. architect and reviewer on Mac), so temperature/top_p/top_k are
// chosen by the calling role, not by the model family: they are resolved per
// agent run and pushed to opencode as a per-agent config override.

// sampling holds the resolved sampling parameters for one role.
type sampling struct {
	Temperature float64
	TopP        float64
	TopK        int
}

// defaultRoleSampling is the built-in per-role baseline (issue #2 defaults).
// Roles absent from this map (custom agent names) get nothing unless env or
// file configure them.
var defaultRoleSampling = map[string]sampling{
	"scout":     {Temperature: 0.25, TopP: 0.85, TopK: 20},
	"coder":     {Temperature: 0.2, TopP: 0.9, TopK: 20},
	"architect": {Temperature: 0.4, TopP: 0.9, TopK: 20},
	"reviewer":  {Temperature: 0.5, TopP: 0.92, TopK: 25},
}

// roleForAgent maps an agent name onto its sampling role: the whole coder
// ladder (coder, coder-mid, coder-heavy) and the generic fallback share the
// coder parameters; the reviewer and its RTX fallback share the reviewer
// parameters. Unknown/custom agents map to themselves so operators can
// configure them via ROLE_SAMPLING or the override file.
func roleForAgent(agent string) string {
	switch agent {
	case defaultScoutAgent:
		return "scout"
	case defaultArchitectAgent:
		return "architect"
	case defaultCoderAgent, coderAgentMid, coderAgentHeavy, defaultFallbackAgent:
		return "coder"
	case defaultReviewerAgent, defaultReviewerFallbackAgent:
		return "reviewer"
	default:
		return agent
	}
}

// samplingOverride holds per-field overrides; a nil field falls through to the
// next-precedence source. It is the parsed shape of both ROLE_SAMPLING entries
// and role-sampling.json values (partial fields allowed in the file).
type samplingOverride struct {
	Temperature *float64 `json:"temperature,omitempty"`
	TopP        *float64 `json:"top_p,omitempty"`
	TopK        *int     `json:"top_k,omitempty"`
}

// apply copies every set field of ov into s and reports whether any field was
// written: an override with all fields nil (e.g. an empty or fully invalid file
// entry) changes nothing and must not claim a source.
func (ov samplingOverride) apply(s *sampling) bool {
	applied := false
	if ov.Temperature != nil {
		s.Temperature = *ov.Temperature
		applied = true
	}
	if ov.TopP != nil {
		s.TopP = *ov.TopP
		applied = true
	}
	if ov.TopK != nil {
		s.TopK = *ov.TopK
		applied = true
	}
	return applied
}

// validSamplingRange reports whether a candidate value is acceptable:
// temperature in [0,2], top_p in (0,1], top_k >= 0.
func validTemperature(v float64) bool { return v >= 0 && v <= 2 }
func validTopP(v float64) bool        { return v > 0 && v <= 1 }
func validTopK(v int) bool            { return v >= 0 }

// parseRoleSamplingEnv parses the ROLE_SAMPLING env value: a comma-separated
// list of role=t:top_p:top_k entries (e.g. "scout=0.25:0.85:20,coder=0.2:0.9:20").
// Malformed entries are warned about and skipped; an empty value yields nil.
func parseRoleSamplingEnv(raw string) map[string]samplingOverride {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	out := make(map[string]samplingOverride)
	for _, entry := range strings.Split(raw, ",") {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			continue
		}
		role, vals, ok := strings.Cut(entry, "=")
		role = strings.TrimSpace(role)
		if !ok || role == "" {
			slog.Warn("ROLE_SAMPLING: malformed entry, ignoring", "entry", entry)
			continue
		}
		parts := strings.Split(strings.TrimSpace(vals), ":")
		if len(parts) != 3 {
			slog.Warn("ROLE_SAMPLING: entry must be role=temperature:top_p:top_k, ignoring", "entry", entry)
			continue
		}
		temp, err1 := strconv.ParseFloat(strings.TrimSpace(parts[0]), 64)
		topP, err2 := strconv.ParseFloat(strings.TrimSpace(parts[1]), 64)
		topK, err3 := strconv.Atoi(strings.TrimSpace(parts[2]))
		if err1 != nil || err2 != nil || err3 != nil {
			slog.Warn("ROLE_SAMPLING: entry has non-numeric values, ignoring", "entry", entry)
			continue
		}
		if !validTemperature(temp) || !validTopP(topP) || !validTopK(topK) {
			slog.Warn("ROLE_SAMPLING: entry out of range (temperature [0,2], top_p (0,1], top_k >= 0), ignoring", "entry", entry)
			continue
		}
		out[role] = samplingOverride{Temperature: &temp, TopP: &topP, TopK: &topK}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// loadRoleSamplingFile reads the JSON override file ({"role":{"temperature":…,
// "top_p":…,"top_k":…}}, partial fields allowed). A missing file is inert
// (nil, nil); malformed JSON or entries are warned about and skipped so one bad
// entry never disables the whole file.
func loadRoleSamplingFile(path string) (map[string]samplingOverride, error) {
	if strings.TrimSpace(path) == "" {
		return nil, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	var raw map[string]any
	if err := json.UnmarshalRead(strings.NewReader(string(data)), &raw); err != nil {
		return nil, fmt.Errorf("decode %s: %w", path, err)
	}
	out := make(map[string]samplingOverride, len(raw))
	for role, val := range raw {
		encoded, err := json.Marshal(val)
		if err != nil {
			slog.Warn("role-sampling file: malformed entry, ignoring", "role", role, "error", err)
			continue
		}
		var ov samplingOverride
		if err := json.UnmarshalRead(strings.NewReader(string(encoded)), &ov); err != nil {
			slog.Warn("role-sampling file: malformed entry, ignoring", "role", role, "error", err)
			continue
		}
		if ov.Temperature != nil && !validTemperature(*ov.Temperature) {
			slog.Warn("role-sampling file: temperature out of range [0,2], ignoring field", "role", role)
			ov.Temperature = nil
		}
		if ov.TopP != nil && !validTopP(*ov.TopP) {
			slog.Warn("role-sampling file: top_p out of range (0,1], ignoring field", "role", role)
			ov.TopP = nil
		}
		if ov.TopK != nil && !validTopK(*ov.TopK) {
			slog.Warn("role-sampling file: top_k must be >= 0, ignoring field", "role", role)
			ov.TopK = nil
		}
		out[role] = ov
	}
	return out, nil
}

// samplingSettings is the per-role sampling configuration: env values parsed
// once at startup (a change requires restarting ai-orchestrator.service via
// aires-orc) plus the path of the hot-reloaded override file, re-read before
// every opencode run so edits apply without a restart.
type samplingSettings struct {
	env  map[string]samplingOverride
	file string
}

func newSamplingSettings(envRaw, file string) samplingSettings {
	return samplingSettings{env: parseRoleSamplingEnv(envRaw), file: file}
}

// resolve merges default < env < file for the role and reports the resolved
// values plus the source of the highest-precedence contribution that actually
// wrote a field ("default", "env" or "file"): an override whose fields are all
// nil (empty or fully invalid entry) is applied but does not claim the source.
// ok is false when no source contributed anything (an unconfigured custom
// agent): the caller then sends no sampling override.
func (ss samplingSettings) resolve(role string) (s sampling, source string, ok bool) {
	if def, found := defaultRoleSampling[role]; found {
		s = def
		source = "default"
		ok = true
	}
	if ov, found := ss.env[role]; found && ov.apply(&s) {
		source = "env"
		ok = true
	}
	fileOverrides, err := loadRoleSamplingFile(ss.file)
	if err != nil {
		slog.Warn("role-sampling file ignored", "error", err)
	} else if ov, found := fileOverrides[role]; found && ov.apply(&s) {
		source = "file"
		ok = true
	}
	return s, source, ok
}

// defaultRoleSamplingFilePath is the default override-file location:
// ~/.local/share/ai-factory/role-sampling.json.
func defaultRoleSamplingFilePath() string {
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "share", "ai-factory", "role-sampling.json")
}

// agentModel reads the model from the agent's markdown frontmatter (the `model:`
// line) in configDir/agents/<agent>.md — the single source of truth for which
// model a role runs. It returns "" when the file or the field is missing, so
// the caller omits --model and opencode keeps its own default.
func agentModel(configDir, agent string) string {
	if configDir == "" || agent == "" {
		return ""
	}
	data, err := os.ReadFile(filepath.Join(configDir, "agents", agent+".md"))
	if err != nil {
		return ""
	}
	lines := strings.Split(string(data), "\n")
	if len(lines) == 0 || strings.TrimSpace(lines[0]) != "---" {
		return ""
	}
	for _, line := range lines[1:] {
		line = strings.TrimSpace(line)
		if line == "---" {
			break
		}
		if v, ok := strings.CutPrefix(line, "model:"); ok {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

// headlessConfigContent builds the OPENCODE_CONFIG_CONTENT for one run: the
// headless plugin policies plus a per-agent sampling override that wins over
// model defaults and local repo configs. s == nil yields the policies-only
// content (no sampling configured for this role).
func headlessConfigContent(agent string, s *sampling) string {
	if s == nil {
		return headlessPoliciesContent
	}
	var doc map[string]any
	if err := json.UnmarshalRead(strings.NewReader(headlessPoliciesContent), &doc); err != nil {
		slog.Warn("headless policies content is not valid JSON, sending it unchanged", "error", err)
		return headlessPoliciesContent
	}
	doc["agent"] = map[string]any{
		agent: map[string]any{
			"temperature": s.Temperature,
			"top_p":       s.TopP,
			"top_k":       s.TopK,
		},
	}
	out, err := json.Marshal(doc)
	if err != nil {
		slog.Warn("marshal headless config content failed, sending policies only", "error", err)
		return headlessPoliciesContent
	}
	return string(out)
}
