package native

import (
	"context"
	"os"
	"path/filepath"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// reviewRuledTree settles the path rules inside folder before a change takes it
// as a whole. to is where its entries will lie, or "" when they are removed. A
// rule that denies refuses the change, and the files of rules that ask go on
// one card. The returned context has the approved places open.
func reviewRuledTree(ctx context.Context, tc tools.ToolContext, memory *toolcontract.ProgramMemory, op api.SourceChangeOp, folder projectpaths.Resolved, to string) (tools.ToolContext, error) {
	closed := tc.Files.ClosedPlaces
	if !closed.Below(folder.Abs) && (to == "" || !closed.Below(to)) {
		return tc, nil
	}
	root, err := fseffect.OpenReadRoot(folder.EffectLocation().Root)
	if err != nil {
		return tc, err
	}
	defer func() { _ = root.Close() }()
	var changes []tools.FileChange
	var releases []func()
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	add := func(path string, info os.FileInfo) error {
		rule, held := closed.At(path, pathrule.Write)
		if !held {
			return nil
		}
		change := ruledChange(tc, op, path, info)
		if !rule.Asks {
			return refuseRuledChange(ctx, tc, change, rule)
		}
		release, err := memory.ReserveProgramState(ctx, int64(1024+2*len(path)))
		if err != nil {
			return err
		}
		releases = append(releases, release)
		changes = append(changes, change)
		closed = closed.Open(path, pathrule.Write)
		return nil
	}
	visit := func(rel string, info os.FileInfo) error {
		if rel == "." {
			return nil
		}
		if err := add(filepath.Join(folder.Abs, rel), info); err != nil || to == "" {
			return err
		}
		return add(filepath.Join(to, rel), info)
	}
	if err := walkMutationTree(ctx, root, folder.EffectLocation().Rel, ".", nil, visit, nil, memory); err != nil || len(changes) == 0 {
		return tc, err
	}
	if tc.Files.FileChangeReview == nil {
		return tc, &toolrejection.ToolReject{Code: policycode.FileChangeApprovalUnavailable, Data: map[string]any{"path": changes[0].Path}}
	}
	if err := tc.ReviewRuledFiles(ctx, changes); err != nil {
		return tc, err
	}
	tc.Files.ClosedPlaces = closed
	return tc, nil
}

// refuseRuledChange lets the approval gate refuse the file, which names the
// rule. The change never goes on without that answer.
func refuseRuledChange(ctx context.Context, tc tools.ToolContext, change tools.FileChange, rule pathrule.Rule) error {
	if err := tc.ReviewRuledFiles(ctx, []tools.FileChange{change}); err != nil {
		return err
	}
	return &toolrejection.ToolReject{Code: policycode.ApprovalRuleDenied, Data: map[string]any{
		"path": change.Path, "rule_category": "path", "rule_pattern": rule.Named,
	}}
}

func ruledChange(tc tools.ToolContext, op api.SourceChangeOp, path string, info os.FileInfo) tools.FileChange {
	preview := api.ApprovalFileChange{Path: path, Operation: string(op)}
	if root, rel, ok := tc.SourceLocation(path); ok {
		preview.RootID, preview.Path = root.ID, rel
	}
	switch {
	case info.IsDir():
		preview.PreviewNote = "This changes a directory."
	case info.Mode().IsRegular():
		preview.BeforeBytes = info.Size()
		preview.PreviewNote = PreviewTextOmitted
	}
	return tools.FileChange{Preview: preview, Path: path, Removes: op == api.SourceChangeOpDelete}
}
