package native

import (
	"bytes"
	"context"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourcegraph/relation"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
)

// PublishAgentDatabaseChanges publishes a commit-time agent edit request
// (preview=0 or apply_requests) while preserving agent write admission,
// exact-path approval checks, mutation recording, and revision verification.
func (e ExecutionRevisions) PublishAgentDatabaseChanges(tc tools.ToolContext, entry workspace.Entry, tool string) workspace.Publish {
	return func(ctx context.Context, in relation.Intent, p relation.Preview, bases []string, prepared func([]string) error) (int, bool, error) {
		if tc.Source.SourceMutations == nil || tc.Source.ReadOnly || tc.Source.AskMode || e.Boundary == nil || in.RootID != entry.Key || prepared == nil || tool == "" {
			return 0, false, workspace.ErrUnavailable
		}
		edits, err := e.databaseEdits(ctx, tc, entry, p, bases)
		if err != nil {
			return 0, false, err
		}
		defer func() {
			for _, d := range edits {
				d.close()
			}
		}()
		if len(edits) == 0 {
			return 0, false, workspace.ErrStale
		}
		var plans []sourceeffect.Plan
		var pins []toolcontract.ExecutionRevision
		for _, d := range edits {
			resolved, err := projectpaths.ResolveWrite(ctx, e.Boundary, tc, d.path.Abs)
			if err != nil {
				return 0, false, err
			}
			if resolved.Root.ID != entry.RootID() {
				return 0, false, ErrDatabaseDestinationScope
			}
			if err := assertResolvedProfileWriteScope(ctx, e.Boundary, tc, resolved, d.pin.Path, tool); err != nil {
				return 0, false, err
			}
			pins = append(pins, d.pin)
			if d.editor != nil {
				if err := tc.ReviewFileChanges(ctx, d.change); err != nil {
					return 0, false, err
				}
				continue
			}
			target := resolvedMutationTarget(resolved)
			stream, _, err := stageAgentStream(ctx, tc, agentStreamRequest{
				Memory: e.Memory,
				Target: target,
				Source: bytes.NewReader(d.disk),
				BeforeCommit: func(current fseffect.Target, _ fseffect.Result) error {
					return verifyTextWriteBase(current, resolved.Abs, d.pin.DiskSHA256)
				},
			})
			if err != nil {
				return 0, false, err
			}
			d.stream = stream
			record, change, ok := agentCommitInputs(tc, stream.mutation)
			if !ok || record.RootID != entry.RootID() || stream.mutation.AfterSHA256 != d.change.Preview.AfterSHA256 {
				return 0, false, workspace.ErrUnavailable
			}
			plans = append(plans, sourceeffect.Plan{Record: record, Change: change, Target: target.Location})
		}
		if err := e.Verify(ctx, tc, pins...); err != nil {
			return 0, false, err
		}
		if err := tc.Host.Databases.Guard(ctx, []string{entry.Key}, func() error { return nil }); err != nil {
			return 0, false, err
		}
		var pending sourceeffect.PendingEffects
		var diskIDs []string
		if len(plans) > 0 {
			pending, err = tc.Source.SourceMutations.PrepareEffects(ctx, e.Memory, plans)
			if err != nil {
				return 0, false, err
			}
			defer pending.Close()
			diskIDs = pending.IDs()
		}
		return e.publishDatabaseEdits(ctx, tc, edits, pending, diskIDs, entry.Key, prepared)
	}
}
