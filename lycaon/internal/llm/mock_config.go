package llm

import (
	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
)

// UtilityCallsPolicy decides whether background utility calls may dispatch
// to configured providers. Hosts always run UtilityCallsDefault; the explicit
// values are a test seam that pins the decision regardless of the environment.
type UtilityCallsPolicy uint32

const (
	// UtilityCallsDefault enables utility calls unless mock-only or
	// manual-only development routing is active.
	UtilityCallsDefault UtilityCallsPolicy = iota
	// UtilityCallsEnabled permits utility calls in a test host.
	UtilityCallsEnabled
	// UtilityCallsDisabled refuses utility calls in a test host.
	UtilityCallsDisabled
)

// Enabled reports whether provider utility calls are permitted under p.
func (p UtilityCallsPolicy) Enabled() bool {
	switch p {
	case UtilityCallsEnabled:
		return true
	case UtilityCallsDisabled:
		return false
	default:
		return !MockOnlyFromEnv() && !ManualOnlyFromEnv()
	}
}

// MockConfig is the on-disk mock_llm.yaml shape.
type MockConfig struct {
	Responses    []MockResponseEntry `yaml:"responses"`
	VisionModels []string            `yaml:"vision_models,omitempty"`
}

// MockResponseEntry is one pattern-based mock completion rule.
type MockResponseEntry struct {
	Pattern      string         `yaml:"pattern"`
	Text         string         `yaml:"text,omitempty"`
	FollowUpText string         `yaml:"follow_up_text,omitempty"`
	AlwaysTool   bool           `yaml:"always_tool,omitempty"`
	ToolCalls    []MockToolCall `yaml:"tool_calls,omitempty"`
}

// MockToolCall is a tool call stub in mock config.
type MockToolCall struct {
	ID   string         `yaml:"id"`
	Name string         `yaml:"name"`
	Args map[string]any `yaml:"args"`
}

// LoadMockConfig reads the shipped mock LLM responses.
func LoadMockConfig() (*MockConfig, error) {
	data, err := config.Read(config.MockLLM)
	if err != nil {
		return nil, err
	}
	var cfg MockConfig
	if err := config.DecodeYAML(data, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// MockEnabled permits an injected client or explicit mock mode.
func MockEnabled(testClient modelcall.LLMClient) bool {
	if testClient != nil {
		return true
	}
	return MockOnlyFromEnv()
}
