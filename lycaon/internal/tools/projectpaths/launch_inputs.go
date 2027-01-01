package projectpaths

import (
	"context"
	"maps"
	"os"
	"slices"

	"github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/tools"
)

// WithFolderVariables names the call's folders in the environment of the
// programs it starts. Folder names never take a name that the launcher reserves.
func WithFolderVariables(tctx tools.ToolContext, launch exec.LaunchPlan) exec.LaunchPlan {
	folders := FolderVariables(tctx)
	entries := make([]string, 0, len(folders))
	for _, name := range slices.Sorted(maps.Keys(folders)) {
		entries = append(entries, name+"="+folders[name])
	}
	return launch.WithExtraEnv(entries...)
}

// OpenExecutable captures a launch input through current read authority and the
// exact jailed path walker. It grants no external-execution capability; callers
// must also pass the existing command-window launch admission.
func (p *ProgramPaths) OpenExecutable(ctx context.Context, operand string) (*os.File, error) {
	bound, err := p.Bind(ctx, operand, false)
	if err != nil {
		return nil, err
	}
	if bound.Null {
		return nil, invalidOperand(operand, OperandNullDevice)
	}
	file, err := bound.OpenLaunchMetadata(false)
	if err != nil {
		return nil, err
	}
	if err := ctx.Err(); err != nil {
		_ = file.Close()
		return nil, err
	}
	return file, nil
}
