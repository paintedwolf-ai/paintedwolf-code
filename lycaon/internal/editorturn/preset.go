// Package editorturn holds the host-defined execution boundaries that
// editor-action contributions select. Prompt copy, target validation, and
// admission live on the contribution invoke route; nothing here interprets a
// declaration.
package editorturn

import (
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

// InspectToolProfileID is the read-only surface for inspect presets.
const InspectToolProfileID = "explore_readonly"

// ToolProfileID is the file-writing surface for editor presets.
const ToolProfileID = "editor_file"

// PresetBoundary is the host-defined maximum boundary for one editor preset.
// Each value is fixed here; packs select a preset id and can never widen the
// boundary through prompts, configuration, MCP requirements, or tool names.
type PresetBoundary struct {
	// ToolProfile bounds the turn's tool surface.
	ToolProfile string
	// RequiresTarget: a structured file target is mandatory.
	RequiresTarget bool
	// RequiresFinding: a recorded host finding must name the target path.
	RequiresFinding bool
	// Writes: the turn may write at all; false leaves the read-only profile
	// with no write pin.
	Writes bool
	// SiblingWrites widens the write pin to the containing directory.
	SiblingWrites bool
}

// presetBoundaries is the closed preset implementation table.
var presetBoundaries = map[api.EditorActionPreset]PresetBoundary{
	api.EditorActionPresetInspectFile: {
		ToolProfile:    InspectToolProfileID,
		RequiresTarget: true,
	},
	api.EditorActionPresetEditFile: {
		ToolProfile:    ToolProfileID,
		RequiresTarget: true,
		Writes:         true,
	},
	api.EditorActionPresetEditSibling: {
		ToolProfile:    ToolProfileID,
		RequiresTarget: true,
		Writes:         true,
		SiblingWrites:  true,
	},
	api.EditorActionPresetFixFinding: {
		ToolProfile:     ToolProfileID,
		RequiresTarget:  true,
		RequiresFinding: true,
		Writes:          true,
	},
}

// PresetBoundaryFor returns the boundary for one closed preset id.
func PresetBoundaryFor(preset api.EditorActionPreset) (PresetBoundary, bool) {
	boundary, ok := presetBoundaries[preset]
	return boundary, ok
}

// WritePins returns the maximal write pin for a target path under this
// boundary: the file itself, plus its containing directory for sibling
// presets. Nil means no writes at all. Unsupported literal names fail closed
// with an unmatchable pin rather than dropping the pin.
func (b PresetBoundary) WritePins(path string) []string {
	if !b.Writes || path == "" {
		return nil
	}
	escaped, ok := pathglob.EscapeLiteral(path)
	if !ok {
		return []string{""}
	}
	globs := []string{escaped}
	if b.SiblingWrites {
		if i := strings.LastIndex(path, "/"); i >= 0 {
			dir, dirOK := pathglob.EscapeLiteral(path[:i])
			if !dirOK {
				return []string{""}
			}
			globs = append(globs, dir+"/*")
		} else {
			globs = append(globs, "*")
		}
	}
	return globs
}
