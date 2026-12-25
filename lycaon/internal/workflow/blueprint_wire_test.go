package workflow

import (
	"github.com/lycaon/lycaon/internal/blueprint"
	"github.com/lycaon/lycaon/internal/blueprint/blueprinttest"
)

// WireBlueprintDepsForTest gives a test RunManager blueprint files to create and read.
func WireBlueprintDepsForTest(mgr *RunManager, projectDir string) *blueprint.Manager {
	if mgr == nil {
		return nil
	}
	blueprintStore := blueprinttest.NewFileStore(projectDir)
	blueprintMgr := blueprint.NewManager(blueprintStore)
	blueprintMgr.AfterRetarget = mgr.Blueprints.RebindBlueprintPath
	mgr.Blueprints.Creator = blueprint.WorkflowBlueprintCreator{Manager: blueprintMgr}
	mgr.Blueprints.Getter = blueprintMgr
	mgr.Presentation.BlueprintGetter = blueprintMgr
	mgr.Approvals.Getter = blueprintMgr
	return blueprintMgr
}
