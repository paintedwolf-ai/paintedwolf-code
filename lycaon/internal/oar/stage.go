package oar

import "strings"

// Stage groups anchors for rendering and conformance reports.
type Stage string

const (
	StagePreInvoke   Stage = "pre_invoke"
	StageToolHandler Stage = "tool_handler"
	StagePostTool    Stage = "post_tool"
	StagePostTurn    Stage = "post_turn"
	StageFinalize    Stage = "finalize"
)

var stages = map[Stage]bool{StagePreInvoke: true, StageToolHandler: true, StagePostTool: true, StagePostTurn: true, StageFinalize: true}

// StageFromAnchor returns the lifecycle stage the installed engine
// declaration assigns an anchor (anchor_stages), resolving a core anchor id to
// its local anchor first. An anchor the declaration does not stage returns "";
// the declaration refuses to load with a declared anchor unstaged.
func StageFromAnchor(anchor string) Stage {
	anchor = strings.TrimSpace(anchor)
	d := InstalledEngineDeclaration()
	if d == nil {
		return ""
	}
	if local, ok := d.ProfileMap.Core[anchor]; ok {
		anchor = local
	}
	return d.AnchorStages[anchor]
}
