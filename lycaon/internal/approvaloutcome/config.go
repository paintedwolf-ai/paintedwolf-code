// Package approvaloutcome renders approval resolution copy.
package approvaloutcome

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/pkg/api"
)

// Stable outcome codes identify catalog entries.
const (
	CodeApprovalDenied   = "approval_denied"
	CodeApprovalExpired  = "approval_expired"
	CodeApprovalCanceled = "approval_canceled"
)

// requiredCodes are the outcomes the host raises; an overlay catalog must keep
// their rendered copy.
var requiredCodes = []string{policycode.ApprovalDenied.String(), policycode.ApprovalExpired.String(), policycode.ApprovalCanceled.String()}

// IsCode reports whether code is one of the declared approval-outcome codes.
func IsCode(code string) bool {
	return slices.Contains(policycode.Strings(policycode.ApprovalOutcomes()), code)
}

// Config is the on-disk approval-outcome-codes.yaml shape.
type Config struct {
	Outcomes map[string]Entry `yaml:"approval_outcomes"`
}

// Entry is one outcome row keyed by a stable code.
type Entry struct {
	// UIVisibility is how Den shows a tool result carrying the outcome.
	UIVisibility api.ToolResultUiVisibility `yaml:"ui_visibility"`
	Message      string                     `yaml:"message"`
	Scenarios    []ScenarioEntry            `yaml:"scenarios"`
}

// ScenarioEntry is a contract-test fixture for rendered outcome copy.
type ScenarioEntry struct {
	ID   string         `yaml:"id"`
	Vars map[string]any `yaml:"vars"`
}

// Load reads and validates the shipped outcome catalog.
func Load() (*Config, error) {
	data, err := config.Read(config.ApprovalOutcomeCodes)
	if err != nil {
		return nil, err
	}
	var cfg Config
	if err := config.DecodeYAML(data, &cfg); err != nil {
		return nil, err
	}
	if err := Validate(&cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// Validate checks catalog structure and render scenarios.
func Validate(cfg *Config) error {
	if err := ValidateRows(cfg); err != nil {
		return err
	}
	for _, code := range policycode.Strings(policycode.ApprovalOutcomes()) {
		if _, ok := cfg.Outcomes[code]; !ok {
			return fmt.Errorf("approval_outcomes: required code %q missing", code)
		}
	}
	return nil
}

// ValidateRows checks the catalog independently of generated membership.
// The generator reads the embedded rows before runtime overlays are applied.
func ValidateRows(cfg *Config) error {
	if cfg == nil || len(cfg.Outcomes) == 0 {
		return fmt.Errorf("approval outcomes are required")
	}
	codes := make([]string, 0, len(cfg.Outcomes))
	for code := range cfg.Outcomes {
		if code == "" || strings.TrimSpace(code) != code {
			return fmt.Errorf("invalid approval outcome identifier %q", code)
		}
		codes = append(codes, code)
	}
	sort.Strings(codes)
	for _, code := range codes {
		entry := cfg.Outcomes[code]
		if entry.UIVisibility != api.ToolResultUiVisibilityNormal && entry.UIVisibility != api.ToolResultUiVisibilityBenign {
			return fmt.Errorf("approval_outcomes.%q: ui_visibility %q is not a tool result visibility", code, entry.UIVisibility)
		}
		if strings.TrimSpace(entry.Message) == "" {
			return fmt.Errorf("approval_outcomes.%q: message is required", code)
		}
		if err := validatePongoField(code, entry.Message); err != nil {
			return err
		}
		if len(entry.Scenarios) == 0 {
			return fmt.Errorf("approval_outcomes.%q: scenarios required (>=1)", code)
		}
		for _, sc := range entry.Scenarios {
			if strings.TrimSpace(sc.ID) == "" {
				return fmt.Errorf("approval_outcomes.%q: scenario id required", code)
			}
			if _, err := renderTemplateChecked(entry.Message, sc.Vars); err != nil {
				return fmt.Errorf("approval_outcomes.%q: scenario %q pongo render: %w", code, sc.ID, err)
			}
		}
	}
	return nil
}
