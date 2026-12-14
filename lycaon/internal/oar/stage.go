package oar

import (
	"fmt"
	"strings"
)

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
// its local anchor first. The declaration refuses to load with a declared
// anchor unstaged, so a missing declaration or an anchor it does not declare is
// a host defect and is refused.
func StageFromAnchor(anchor string) Stage {
	anchor = strings.TrimSpace(anchor)
	d := InstalledEngineDeclaration()
	if d == nil {
		panic("oar engine declaration is not installed")
	}
	if local, ok := d.ProfileMap.Core[anchor]; ok {
		anchor = local
	}
	stage, ok := d.AnchorStages[anchor]
	if !ok {
		panic(fmt.Sprintf("oar engine declaration does not stage anchor %q", anchor))
	}
	return stage
}
