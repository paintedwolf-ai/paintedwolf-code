// Package summarize builds deterministic context packs.
package summarize

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/tokenest"
	"github.com/lycaon/lycaon/internal/tsparse"
)

// Caps is the summarize.yaml shape.
type Caps struct {
	Version int        `yaml:"version"`
	Gather  GatherCaps `yaml:"gather"`
	Anchors AnchorCaps `yaml:"anchors"`
	Pack    PackCaps   `yaml:"pack"`
}

// GatherCaps bounds how much material pack assembly pulls in.
type GatherCaps struct {
	MaxFilesRead      int `yaml:"max_files_read"`
	MaxListDepth      int `yaml:"max_list_depth"`
	SymbolWindowLines int `yaml:"symbol_window_lines"` // substance window around a definition
}

// AnchorCaps bounds the anchor count returned to the agent.
type AnchorCaps struct {
	Default int `yaml:"default"`
	Max     int `yaml:"max"`
}

// PackCaps bounds pack assembly.
type PackCaps struct {
	InputBudgetTokens int `yaml:"input_budget_tokens"`
	// WireBudgetTokens bounds the complete response.
	WireBudgetTokens             int `yaml:"wire_budget_tokens"`
	SizeDivisor                  int `yaml:"size_divisor"`
	BreadthFractionPct           int `yaml:"breadth_fraction_pct"` // skeleton share before depth
	MultiPathIdentitySoftPaths   int `yaml:"multi_path_identity_soft_paths"`
	MultiPathIdentityFractionPct int `yaml:"multi_path_identity_fraction_pct"`
	// SubtreeFanoutMax bounds individually represented children.
	SubtreeFanoutMax int `yaml:"subtree_fanout_max"`
	// SubtreeDamping weights material→budget share: proportional | sqrt | log.
	SubtreeDamping string `yaml:"subtree_damping"`
	// SubtreeMinRollupSharePct reserves rollup coverage.
	SubtreeMinRollupSharePct int `yaml:"subtree_min_rollup_share_pct"`
	// SubtreeDoclinkMax bounds documentation tiebreaks.
	SubtreeDoclinkMax int `yaml:"subtree_doclink_max"`
	// SubtreeFaninMax bounds inbound-reference tiebreaks.
	SubtreeFaninMax int `yaml:"subtree_fanin_max"`
	// SubtreeMinDrills preserves depth in flat directories.
	SubtreeMinDrills int `yaml:"subtree_min_drills"`
	// SubtreeMaxDrills bounds detailed children per parent.
	SubtreeMaxDrills int `yaml:"subtree_max_drills"`
	// SubtreeTaskDepthAlpha weights task affinity.
	SubtreeTaskDepthAlpha float64 `yaml:"subtree_task_depth_alpha"`
	// SubtreeNameIndexMax bounds pre-drill name outlines.
	SubtreeNameIndexMax int `yaml:"subtree_name_index_max"`
	// NextActionsMax bounds returned follow-ups.
	NextActionsMax int `yaml:"next_actions_max"`
	// SubtreeSubstanceFloor adds one citable directory window.
	SubtreeSubstanceFloor bool `yaml:"subtree_substance_floor"`
}

// DefaultCaps returns the shipped summarize caps.
func DefaultCaps() Caps {
	caps, err := LoadCaps()
	if err != nil {
		panic(err)
	}
	return caps
}

// LoadCaps reads the shipped summarize caps.
func LoadCaps() (Caps, error) {
	raw, err := config.Read(config.Summarize)
	if err != nil {
		return Caps{}, fmt.Errorf("read summarize caps: %w", err)
	}
	var caps Caps
	if err := config.DecodeYAML(raw, &caps); err != nil {
		return Caps{}, fmt.Errorf("parse summarize caps: %w", err)
	}
	if caps.Version <= 0 {
		return Caps{}, fmt.Errorf("summarize caps: version must be positive")
	}
	caps.normalize()
	return caps, nil
}

// normalize enforces positive bounds.
func (c *Caps) normalize() {
	if c.Anchors.Default <= 0 {
		c.Anchors.Default = 1
	}
	if c.Anchors.Max <= 0 {
		c.Anchors.Max = c.Anchors.Default
	}
	if c.Anchors.Default > c.Anchors.Max {
		c.Anchors.Default = c.Anchors.Max
	}
	if c.Pack.SizeDivisor <= 0 {
		c.Pack.SizeDivisor = tokenest.DefaultDivisor
	}
	if c.Pack.InputBudgetTokens <= 0 {
		c.Pack.InputBudgetTokens = 1
	}
	switch strings.TrimSpace(strings.ToLower(c.Pack.SubtreeDamping)) {
	case "proportional", "sqrt", "log", "":
		if c.Pack.SubtreeDamping == "" {
			c.Pack.SubtreeDamping = "sqrt"
		}
	default:
		c.Pack.SubtreeDamping = "sqrt"
	}
}

// ClampAnchors applies the configured default and maximum.
func (c Caps) ClampAnchors(requested int) int {
	if requested <= 0 {
		return c.Anchors.Default
	}
	if requested > c.Anchors.Max {
		return c.Anchors.Max
	}
	return requested
}
