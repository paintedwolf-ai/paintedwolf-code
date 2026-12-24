// Package surfacecatalog loads coordinator tool-surface declarations.
package surfacecatalog

import (
	"bytes"
	"fmt"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/executionmode"
	"github.com/lycaon/lycaon/internal/llm/turnclass"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// NoFolderAllowlistID identifies the reserved rootless floor row.
const NoFolderAllowlistID = "no_folder_allowlist"

// Execution modes a surface can declare: the steady execution-mode family a
// turn on it runs in.
const (
	ExecutionModeInvestigate = executionmode.Investigate
	ExecutionModeOrchestrate = executionmode.Orchestrate
	ExecutionModeWrapup      = executionmode.Wrapup
)

// Card is surface banner copy.
type Card struct {
	Label string `yaml:"label"`
	Rule  string `yaml:"rule"`
}

// ExitClass describes how a surface delivers its result.
type ExitClass string

const (
	// ExitReport delivers a grounded closeout envelope.
	ExitReport ExitClass = "report"
	// ExitVerdict delivers a review-loop verdict.
	ExitVerdict ExitClass = "verdict"
	// ExitPlan delivers a confirmed plan artifact.
	ExitPlan ExitClass = "plan"
	// ExitNone has no user-facing result.
	ExitNone ExitClass = "none"
)

// ParseExitClass validates a declared exit value.
func ParseExitClass(s string) (ExitClass, error) {
	switch c := ExitClass(strings.TrimSpace(s)); c {
	case ExitReport, ExitVerdict, ExitPlan, ExitNone:
		return c, nil
	default:
		return "", fmt.Errorf("invalid surface exit %q (want report|verdict|plan|none)", s)
	}
}

// Surface is a coordinator surface declaration.
type Surface struct {
	CommandEffects []toolcontract.CommandEffectClass `yaml:"command_effects"`
	// CommandScope limits command to host records and skill files.
	CommandScope  recordrelations.CommandScope `yaml:"command_scope"`
	ActivityLabel string                       `yaml:"activity_label"`
	ModeRef       string                       `yaml:"mode_ref"`
	Card          Card                         `yaml:"card"`
	Exit          ExitClass                    `yaml:"exit"`
	RequiresAgent bool                         `yaml:"requires_agent"`
	// ExecutionMode is the steady execution-mode family of a turn on this
	// surface; empty when it has none.
	ExecutionMode string `yaml:"execution_mode"`
	// Template is the surface's coordinator prompt template; empty uses the
	// session posture's template. A workflow phase's bound template wins.
	Template string `yaml:"template"`
	// AskTemplate is the template a turn on this surface uses in an ask session.
	AskTemplate string `yaml:"ask_template"`
	// TurnClass sets request controls for turns on this surface that offer tools.
	TurnClass turnclass.Class `yaml:"turn_class"`
	// ProseFinish lets a turn on this surface end with grounded prose to the person.
	ProseFinish bool `yaml:"prose_finish"`
	// PublishesMidTurnText publishes valid text accompanying tool calls as a note.
	PublishesMidTurnText bool `yaml:"publishes_mid_turn_text"`
	// WatchManagement permits live-watch resource promotion on this surface.
	WatchManagement bool `yaml:"watch_management"`
	// Floor is offered on every model call.
	Floor []string `yaml:"floor"`
	// Loadable names the tools the turn may add; whatever is not loaded stays
	// requestable through request_tools.
	Loadable []string `yaml:"loadable"`
}

// LoadableTools returns the tools a surface can load, with resource families
// expanded so every member shares one availability decision.
func (s Surface) LoadableTools() []string {
	return toolcontract.ExpandFamilies(s.Loadable)
}

// FloorTools returns the floor offered on every call, families expanded.
func (s Surface) FloorTools() []string {
	return toolcontract.ExpandFamilies(s.Floor)
}

// Catalog is the validated coordinator surface catalog.
type Catalog struct {
	rows map[string]Surface
}

var decoded struct {
	mu      sync.Mutex
	raw     []byte
	catalog Catalog
}

// Load reads and validates the coordinator surface catalog.
func Load() (Catalog, error) {
	data, err := config.Read(config.CoordinatorSurface)
	if err != nil {
		return Catalog{}, fmt.Errorf("read coordinator surfaces: %w", err)
	}
	decoded.mu.Lock()
	defer decoded.mu.Unlock()
	if decoded.catalog.rows != nil && bytes.Equal(decoded.raw, data) {
		return decoded.catalog, nil
	}
	var rows map[string]Surface
	if err := config.DecodeYAML(data, &rows); err != nil {
		return Catalog{}, fmt.Errorf("parse coordinator surfaces: %w", err)
	}
	catalog, err := validate(rows)
	if err != nil {
		return Catalog{}, err
	}
	decoded.raw = append([]byte(nil), data...)
	decoded.catalog = catalog
	return catalog, nil
}

func validate(rows map[string]Surface) (Catalog, error) {
	if len(rows) == 0 {
		return Catalog{}, fmt.Errorf("coordinator surfaces: empty after parse (%s)", config.CoordinatorSurface)
	}
	out := Catalog{rows: make(map[string]Surface, len(rows))}
	for rawID, row := range rows {
		id := strings.TrimSpace(rawID)
		if id == "" {
			return Catalog{}, fmt.Errorf("coordinator surfaces: empty surface id")
		}
		if _, err := toolcontract.NewCommandEffects(row.CommandEffects...); err != nil {
			return Catalog{}, fmt.Errorf("coordinator surface %q command effects: %w", id, err)
		}
		if !recordrelations.ValidCommandScope(row.CommandScope) {
			return Catalog{}, fmt.Errorf("coordinator surface %q has unknown command_scope %q", id, row.CommandScope)
		}
		var err error
		row.Floor, err = normalizeNames(id, "floor", row.Floor)
		if err != nil {
			return Catalog{}, err
		}
		row.Loadable, err = normalizeNames(id, "loadable", row.Loadable)
		if err != nil {
			return Catalog{}, err
		}
		if id == NoFolderAllowlistID {
			if len(row.Floor) == 0 {
				return Catalog{}, fmt.Errorf("coordinator surfaces: missing or empty %s in %s", NoFolderAllowlistID, config.CoordinatorSurface)
			}
			if len(row.Loadable) > 0 {
				return Catalog{}, fmt.Errorf("coordinator surfaces: %s carries only a floor", NoFolderAllowlistID)
			}
			out.rows[id] = row
			continue
		}
		if row.ExecutionMode != "" && !executionmode.Known(row.ExecutionMode) {
			return Catalog{}, fmt.Errorf("coordinator surface %q: execution_mode %q is not investigate, orchestrate or wrapup", id, row.ExecutionMode)
		}
		if strings.TrimSpace(row.ModeRef) == "" {
			return Catalog{}, fmt.Errorf("coordinator surface %q: mode_ref is required", id)
		}
		if row.Exit, err = ParseExitClass(string(row.Exit)); err != nil {
			return Catalog{}, fmt.Errorf("coordinator surface %q: %w", id, err)
		}
		if !turnclass.Valid(row.TurnClass) {
			return Catalog{}, fmt.Errorf("coordinator surface %q: turn_class %q is not %v", id, row.TurnClass, turnclass.All())
		}
		floor := nameSet(toolcontract.ExpandFamilies(row.Floor))
		for _, name := range row.LoadableTools() {
			if floor[name] {
				return Catalog{}, fmt.Errorf("coordinator surface %q: tool %q is both on the floor and loadable", id, name)
			}
		}
		if len(row.Loadable) > 0 && !floor["request_tools"] {
			return Catalog{}, fmt.Errorf("coordinator surface %q: loadable tools require request_tools on the floor", id)
		}
		out.rows[id] = row
	}
	if _, ok := out.rows[NoFolderAllowlistID]; !ok {
		return Catalog{}, fmt.Errorf("coordinator surfaces: missing or empty %s in %s", NoFolderAllowlistID, config.CoordinatorSurface)
	}
	return out, nil
}

func normalizeNames(surfaceID, field string, names []string) ([]string, error) {
	seen := make(map[string]bool, len(names))
	out := make([]string, 0, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			return nil, fmt.Errorf("coordinator surface %q: %s contains an empty name", surfaceID, field)
		}
		if seen[name] {
			return nil, fmt.Errorf("coordinator surface %q: %s repeats %q", surfaceID, field, name)
		}
		if toolcontract.IsCommandOperation(name) {
			return nil, fmt.Errorf("coordinator surface %q: %s offers %q, which runs only through command", surfaceID, field, name)
		}
		seen[name] = true
		out = append(out, name)
	}
	return out, nil
}

func nameSet(names []string) map[string]bool {
	out := make(map[string]bool, len(names))
	for _, name := range names {
		out[name] = true
	}
	return out
}

// Surface returns one coordinator surface declaration.
func (c Catalog) Surface(id string) (Surface, error) {
	id = strings.TrimSpace(id)
	row, ok := c.rows[id]
	if !ok || id == NoFolderAllowlistID {
		return Surface{}, fmt.Errorf("unknown coordinator surface %q", id)
	}
	row.CommandEffects = append([]toolcontract.CommandEffectClass(nil), row.CommandEffects...)
	row.Floor = append([]string(nil), row.Floor...)
	row.Loadable = append([]string(nil), row.Loadable...)
	return row, nil
}

// ExecutionMode returns the execution mode surfaceID declares: "" for a turn
// without a surface and for a surface whose row declares no execution-mode
// family. Surface ids come from this catalog, so an unknown id is a host
// defect and is refused.
func ExecutionMode(surfaceID string) string {
	if strings.TrimSpace(surfaceID) == "" {
		return ""
	}
	catalog, err := Load()
	if err != nil {
		panic(fmt.Sprintf("coordinator surfaces: %v", err))
	}
	row, err := catalog.Surface(surfaceID)
	if err != nil {
		panic(err.Error())
	}
	return row.ExecutionMode
}

// Declares reports whether surfaceID is a coordinator surface in this catalog.
func Declares(surfaceID string) bool {
	catalog, err := Load()
	if err != nil {
		panic(fmt.Sprintf("coordinator surfaces: %v", err))
	}
	_, err = catalog.Surface(surfaceID)
	return err == nil
}

// CommandEffects resolves the command effects declared for surfaceID.
func (c Catalog) CommandEffects(surfaceID string) (toolcontract.CommandEffects, error) {
	surf, err := c.Surface(surfaceID)
	if err != nil {
		return 0, err
	}
	if len(surf.CommandEffects) == 0 {
		return toolcontract.AllCommandEffects(), nil
	}
	return toolcontract.NewCommandEffects(surf.CommandEffects...)
}

// CommandEffects resolves the command effects declared for surfaceID in the stock catalog.
func CommandEffects(surfaceID string) (toolcontract.CommandEffects, error) {
	cat, err := Load()
	if err != nil {
		return 0, err
	}
	return cat.CommandEffects(surfaceID)
}

// RestrictCommandAuthority narrows a profile's command authority by the surface,
// when surfaceID is set, and by the rootless row when no folder is attached.
func RestrictCommandAuthority(authority sandbox.CommandAuthority, surfaceID string, rootless bool) (sandbox.CommandAuthority, error) {
	surfaceID = strings.TrimSpace(surfaceID)
	if surfaceID == "" && !rootless {
		return authority, nil
	}
	catalog, err := Load()
	if err != nil {
		return sandbox.CommandAuthority{}, err
	}
	if surfaceID != "" {
		effects, err := catalog.CommandEffects(surfaceID)
		if err != nil {
			return sandbox.CommandAuthority{}, err
		}
		authority = authority.Narrow(effects, catalog.rows[surfaceID].CommandScope)
	}
	if rootless {
		authority = authority.Narrow(toolcontract.AllCommandEffects(), catalog.rows[NoFolderAllowlistID].CommandScope)
	}
	return authority, nil
}

// AdmittedCommandAuthority resolves the command authority admitted for
// profileID on surfaceID across profiles.
func AdmittedCommandAuthority(profiles []sandbox.ToolProfile, profileID, surfaceID string, rootless bool) (sandbox.CommandAuthority, error) {
	authority, err := sandbox.ProfileCommandAuthority(profiles, profileID)
	if err != nil {
		return sandbox.CommandAuthority{}, err
	}
	return RestrictCommandAuthority(authority, surfaceID, rootless)
}

// SurfaceIDs returns the sorted coordinator surface ids.
func (c Catalog) SurfaceIDs() []string {
	out := make([]string, 0, len(c.rows)-1)
	for id := range c.rows {
		if id != NoFolderAllowlistID {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// NoFolderAllowlist returns the sorted rootless floor.
func (c Catalog) NoFolderAllowlist() []string {
	row := c.rows[NoFolderAllowlistID]
	out := append([]string(nil), row.Floor...)
	sort.Strings(out)
	return out
}
