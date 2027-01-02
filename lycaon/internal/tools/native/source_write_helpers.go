package native

import (
	"cmp"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourceworkspace"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

// entryRename is what a rename did, also when it failed.
type entryRename struct {
	displaced fseffect.Outcome // removal of what stood at the destination
	moved     fseffect.Outcome
}

type renameDraftState struct {
	identity     string
	after        agentFileEvidence
	before       agentFileEvidence
	fromDraftRev toolcontract.ExecutionRevision
	toDraftRev   toolcontract.ExecutionRevision
	hasFromDraft bool
	hasToDraft   bool
	releases     []func()
}

func (s *renameDraftState) releaseAll() {
	for _, fn := range s.releases {
		if fn != nil {
			fn()
		}
	}
}

func captureRenameInputs(ctx context.Context, tctx tools.ToolContext, from, to mutationTarget, memory *toolcontract.ProgramMemory, revisions ExecutionRevisions, srcResolved, dstResolved projectpaths.Resolved) (renameDraftState, error) {
	var st renameDraftState
	if srcResolved.Abs != "" {
		if draftBytes, draftRev, draftRelease, ok, draftErr := revisions.captureDocument(ctx, tctx, srcResolved, anyDraftSize); draftErr != nil {
			return st, draftErr
		} else if ok {
			st.releases = append(st.releases, draftRelease)
			st.hasFromDraft = true
			st.fromDraftRev = draftRev
			st.after = agentFileEvidence{exists: true, content: draftBytes, sha256: draftRev.ContentSHA256, size: draftRev.ContentBytes}
		}
	}
	if !st.hasFromDraft {
		var err error
		st.identity, err = fspath.EntryIdentity(from.Abs)
		if err != nil {
			st.releaseAll()
			return st, err
		}
		st.after, err = captureAgentFileAt(from.Location, ctx, memory, true)
		if err != nil {
			st.releaseAll()
			return st, err
		}
		st.releases = append(st.releases, st.after.release)
	}
	if dstResolved.Abs != "" {
		if draftBytes, draftRev, draftRelease, ok, draftErr := revisions.captureDocument(ctx, tctx, dstResolved, anyDraftSize); draftErr != nil {
			return st, draftErr
		} else if ok {
			st.releases = append(st.releases, draftRelease)
			st.hasToDraft = true
			st.toDraftRev = draftRev
			st.before = agentFileEvidence{exists: true, content: draftBytes, sha256: draftRev.ContentSHA256, size: draftRev.ContentBytes}
		}
	}
	if !st.hasToDraft {
		var err error
		st.before, err = captureRemovedEntry(ctx, to.Location, memory, true)
		if err != nil {
			st.releaseAll()
			return st, err
		}
		st.releases = append(st.releases, st.before.release)
	}
	return st, nil
}

// captureRemovedEntry reads the entry itself, including literal link text.
func captureRemovedEntry(ctx context.Context, loc fseffect.Location, memory *toolcontract.ProgramMemory, retainBody bool) (agentFileEvidence, error) {

	info, err := os.Lstat(filepath.Join(loc.Root, loc.Rel))
	if os.IsNotExist(err) {
		return agentFileEvidence{}, nil
	}
	if err != nil {
		return agentFileEvidence{}, err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		root, openErr := os.OpenRoot(loc.Root)
		if openErr != nil {
			return agentFileEvidence{}, openErr
		}
		defer func() { _ = root.Close() }()
		target, readErr := root.Readlink(loc.Rel)
		if readErr != nil {
			return agentFileEvidence{}, readErr
		}
		content := []byte(target)
		return agentFileEvidence{exists: true, isLink: true, content: content, sha256: textfile.SHA256(content), size: int64(len(content))}, nil
	}
	return captureAgentFileAt(loc, ctx, memory, retainBody)
}

// Recovery snapshots cover removals in attached roots on durable branches.
func recoverableRemoval(tctx tools.ToolContext, m agentMutation) (sourceeffect.Removal, bool) {
	if tctx.Source.SourceMutations == nil {
		return sourceeffect.Removal{}, false
	}
	in, change, ok := agentCommitInputs(tctx, m)
	if !ok || in.BranchID.IsWorker() {
		return sourceeffect.Removal{}, false
	}
	root, _, located := tctx.SourceLocation(m.AbsPath)
	if !located {
		return sourceeffect.Removal{}, false
	}
	return sourceeffect.Removal{
		Memory:           m.Memory,
		Record:           in,
		Change:           change,
		RootPath:         root.Path,
		ReviewedKind:     m.removalKind(),
		ReviewedIdentity: m.RemovalIdentity,
		ReviewedSHA256:   m.BeforeSHA256,
		ReviewedFiles:    m.ReviewedFiles,
		Recursive:        m.Recursive,
		Unrecoverable:    m.Unrecoverable,
		ReviewedSnapshot: m.RemovalSnapshot,
	}, true
}

func timesDescription(access, modify *time.Time) string {
	parts := make([]string, 0, 2)
	if access != nil {
		parts = append(parts, "access time "+access.UTC().Format(time.RFC3339))
	}
	if modify != nil {
		parts = append(parts, "modification time "+modify.UTC().Format(time.RFC3339))
	}
	return "Set " + strings.Join(parts, " and ") + "."
}

func metadataMutation(ctx context.Context, target mutationTarget, metadataChange, changeClass string) (agentMutation, error) {
	evidence, err := captureAgentFileAt(target.Location, ctx, nil, true)
	return agentMutation{Op: api.SourceChangeOpWrite, ChangeClass: changeClass, AbsPath: target.Abs,
		Before: evidence.content, BeforeSHA256: evidence.sha256, BeforeSize: evidence.size,
		After: evidence.content, AfterSHA256: evidence.sha256, AfterSize: evidence.size, IsDir: evidence.isDir, MetadataChange: metadataChange}, err
}

// publishAgentStreams closes the durable-intent transaction before touching any
// destination. Each held replacement still revalidates its own target at commit.
func publishAgentStreams(ctx context.Context, tc tools.ToolContext, memory *toolcontract.ProgramMemory, streams []*agentStreamStage) ([]sourceeffect.Completion, sourceeffect.PendingEffects, error) {
	plans := make([]sourceeffect.Plan, 0, len(streams))
	mutations := make([]agentMutation, 0, len(streams))
	var workspaceID string
	if tc.Identity.ProjectID != "" {
		workspaceID = sourceworkspace.ID(tc.Identity.ProjectID, tc.Source.Roots)
	}
	for _, stream := range streams {
		record, change, ok := agentCommitInputsWithWorkspace(tc, stream.mutation, workspaceID)
		if tc.Source.SourceMutations == nil || !ok {
			completions, err := publishIndividualStreams(ctx, tc, streams)
			return completions, nil, err
		}
		plans = append(plans, sourceeffect.Plan{Record: record, Change: change, Target: stream.request.Target.Location})
		mutations = append(mutations, stream.mutation)
	}
	completions := make([]sourceeffect.Completion, len(streams))
	if err := checkAgentMutationPolicies(ctx, tc, mutations...); err != nil {
		return completions, nil, err
	}
	pending, err := tc.Source.SourceMutations.PrepareEffects(ctx, memory, plans)
	if err != nil {
		return completions, nil, err
	}
	ids := pending.IDs()
	replacements := make([]*fseffect.Replacement, len(streams))
	for i, stream := range streams {
		replacements[i] = stream.replacement
	}
	// After the intents, so that the flush covers them too.
	fseffect.FlushTexts(replacements)
	var publicationErr error
	for i, stream := range streams {
		stream.batchPrepared = true
		if tc.Effects.Out != nil {
			tc.Effects.Out.OwnerRef = ids[i]
		}
		completions[i].Attempted = true
		completions[i].Result, completions[i].Err = stream.publish(ctx, tc)
		if completions[i].Err != nil {
			publicationErr = completions[i].Err
			break
		}
	}
	err = pending.Record(ctx, completions)
	if err != nil {
		pending.Close()
		pending = nil
	}
	for i, completion := range completions {
		if completion.Result.Publication.Committed() {
			bgCtx := context.WithoutCancel(ctx)
			sourceview.ReportRemainder(tc, streams[i].mutation.AbsPath, completion.Result.Remainder)
			tc.RecordCheckoutUsed(bgCtx, streams[i].mutation.AbsPath, cmp.Or(ids[i], tc.Identity.ToolCallID))
			recordAgentMutationPaths(bgCtx, tc, streams[i].mutation)
			tc.RecordModelAuthoredCredentials(ctx, streams[i].mutation.AbsPath, streams[i].mutation.After)
		}
	}
	return completions, pending, errors.Join(publicationErr, err)
}

// Mixed attribution scopes publish and settle each stream separately.
func publishIndividualStreams(ctx context.Context, tc tools.ToolContext, streams []*agentStreamStage) ([]sourceeffect.Completion, error) {
	completions := make([]sourceeffect.Completion, len(streams))
	for i, stream := range streams {
		completions[i].Attempted = true
		result, err := stream.publish(ctx, tc)
		completions[i].Result = result
		stream.mutation.Remainder = result.Remainder
		completions[i].Err = finishAgentMutation(ctx, tc, stream.mutation, stream.journal, &result.Publication, err)
		if completions[i].Err != nil {
			return completions, completions[i].Err
		}
	}
	return completions, nil
}

// Commit publishes and settles one attributed stream.
func (s *agentStreamStage) Commit(ctx context.Context, tc tools.ToolContext) (fseffect.Result, error) {
	result, err := s.publish(ctx, tc)
	s.mutation.Remainder = result.Remainder
	return result, committedWriteError(result, finishAgentMutation(ctx, tc, s.mutation, s.journal, &result.Publication, err))
}
