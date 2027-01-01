package native

import (
	"context"
	"errors"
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
	tree, err := ruledTreeChanges(ctx, tc, memory, op, folder.EffectLocation(), folder.Abs, to)
	if err != nil || len(tree.changes) == 0 {
		return tc, err
	}
	defer tree.release()
	if tc.Files.FileChangeReview == nil {
		return tc, &toolrejection.ToolReject{Code: policycode.FileChangeApprovalUnavailable, Data: map[string]any{"path": tree.changes[0].Path}}
	}
	if err := tc.ReviewRuledFiles(ctx, tree.changes); err != nil {
		return tc, err
	}
	if tree.denied != nil {
		// The gate refuses a denied file and names the rule. Without that
		// answer the change still does not go on.
		return tc, &toolrejection.ToolReject{Code: policycode.ApprovalRuleDenied, Data: map[string]any{
			"path": tree.changes[0].Path, "rule_category": "path", "rule_pattern": tree.denied.Named,
		}}
	}
	tc.Files.ClosedPlaces = tree.opened
	return tc, nil
}

// ruledTree is what path rules hold inside a folder: the files that one of them
// covers, or only the first that a rule denies.
type ruledTree struct {
	changes  []tools.FileChange
	denied   *pathrule.Rule
	opened   *pathrule.Closed
	releases []func()
}

func (t *ruledTree) release() {
	for _, release := range t.releases {
		release()
	}
}

// errRuleDenies ends the walk at the first file that a rule denies.
var errRuleDenies = errors.New("a path rule denies a file in the folder")

func ruledTreeChanges(ctx context.Context, tc tools.ToolContext, memory *toolcontract.ProgramMemory, op api.SourceChangeOp, location fseffect.Location, folder, to string) (ruledTree, error) {
	tree := ruledTree{opened: tc.Files.ClosedPlaces}
	if !tree.opened.Below(folder) && (to == "" || !tree.opened.Below(to)) {
		return tree, nil
	}
	root, err := fseffect.OpenReadRoot(location.Root)
	if err != nil {
		return tree, err
	}
	defer func() { _ = root.Close() }()
	add := func(path string, info os.FileInfo) error {
		rule, held := tree.opened.At(path, pathrule.Write)
		if !held {
			return nil
		}
		if !rule.Asks {
			tree.changes, tree.denied = []tools.FileChange{ruledChange(tc, op, path, info)}, &rule
			return errRuleDenies
		}
		release, err := memory.ReserveProgramState(ctx, int64(1024+2*len(path)))
		if err != nil {
			return err
		}
		tree.releases = append(tree.releases, release)
		tree.changes = append(tree.changes, ruledChange(tc, op, path, info))
		tree.opened = tree.opened.Open(path, pathrule.Write)
		return nil
	}
	visit := func(rel string, info os.FileInfo) error {
		if rel == "." {
			return nil
		}
		if err := add(filepath.Join(folder, rel), info); err != nil || to == "" {
			return err
		}
		return add(filepath.Join(to, rel), info)
	}
	err = walkMutationTree(ctx, root, location.Rel, ".", nil, visit, nil, memory)
	if err != nil && !errors.Is(err, errRuleDenies) {
		tree.release()
		return ruledTree{}, err
	}
	return tree, nil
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
