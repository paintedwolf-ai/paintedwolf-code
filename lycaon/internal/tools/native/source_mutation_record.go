package native

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/contextio"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourceworkspace"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
)

func checkAgentMutationPolicies(ctx context.Context, tc tools.ToolContext, mutations ...agentMutation) error {
	targets := make([]agentpolicy.Target, 0, 2*len(mutations))
	for _, mutation := range mutations {
		for _, path := range []string{mutation.AbsPath, mutation.FromAbsPath} {
			if path != "" {
				targets = append(targets, agentpolicy.Target{Path: path, Mutation: true})
			}
		}
	}
	return tc.CheckPolicyTargets(ctx, targets)
}

// prepareAgentMutation records a change before it is made. checked says why the
// change may take away what its path holds.
func prepareAgentMutation(ctx context.Context, tctx tools.ToolContext, checked sourceview.Checked, mutation *agentMutation, target, from fseffect.Location, metadata bool) (sourceeffect.Pending, error) {
	if err := mutation.admit(checked, metadata); err != nil {
		return nil, err
	}
	if err := checkAgentMutationPolicies(ctx, tctx, *mutation); err != nil {
		return nil, err
	}
	if tctx.Source.SourceMutations == nil {
		return nil, nil
	}
	in, change, ok := agentCommitInputs(tctx, *mutation)
	if !ok {
		return nil, nil
	}
	journal, err := tctx.Source.SourceMutations.PrepareEffect(ctx, sourceeffect.Plan{
		Record: in, Change: change, Target: target, From: from, MetadataOnly: metadata,
	})
	if err == nil && tctx.Effects.Out != nil {
		tctx.Effects.Out.OwnerRef = journal.ID()
	}
	return journal, err
}

func (m *agentMutation) admit(checked sourceview.Checked, metadata bool) error {
	if err := checked.Admit(sourceview.Effect{Path: m.AbsPath, MovedTo: m.MovedToAbsPath, Op: m.Op, Folder: m.IsDir, Recursive: m.Recursive, Metadata: metadata}); err != nil {
		return err
	}
	m.checked = checked
	return nil
}

var errMutationUnchanged = errors.New("file entry unchanged")

func isOnlyMutationUnchanged(err error) bool {
	if err == nil {
		return true
	}
	if multi, ok := err.(interface{ Unwrap() []error }); ok {
		for _, item := range multi.Unwrap() {
			if !isOnlyMutationUnchanged(item) {
				return false
			}
		}
		return true
	}
	return errors.Is(err, errMutationUnchanged)
}

func (m agentMutation) begin() {
	if m.Begin != nil {
		m.Begin()
	}
}

func applyPreparedAgentMutation(ctx context.Context, tc tools.ToolContext, mutation agentMutation, journal sourceeffect.Pending, apply func() (writeOutcome, error)) error {
	err := checkAgentMutationPolicies(ctx, tc, mutation)
	outcome := writeUnchanged
	if err == nil {
		mutation.begin()
		outcome, err = applyWorkerEffectOutcome(ctx, tc, mutation, apply)
	}
	if outcome == writeUnchanged {
		notCommitted := fseffect.PublicationNotCommitted
		if err == nil {
			finishErr := finishAgentMutation(ctx, tc, mutation, journal, &notCommitted, errMutationUnchanged)
			if isOnlyMutationUnchanged(finishErr) {
				return nil
			}
			return finishErr
		}
		return fseffect.WithOutcome(fseffect.OutcomeOf(err), finishAgentMutation(ctx, tc, mutation, journal, &notCommitted, err))
	}
	var pub *fseffect.PublicationState
	switch outcome {
	case writeCommitted:
		state := fseffect.PublicationDurable
		if err != nil {
			state = fseffect.PublicationReplaced
		}
		pub = &state
	case writeUnconfirmed:
		state := fseffect.PublicationUnknown
		pub = &state
	case writeUnchanged:
	}
	return fseffect.WithOutcome(fseffect.OutcomeOf(err), finishAgentMutation(ctx, tc, mutation, journal, pub, err))
}

func finishAgentMutation(ctx context.Context, tctx tools.ToolContext, mutation agentMutation, journal sourceeffect.Pending, publication *fseffect.PublicationState, effectErr error) error {
	applied := effectErr == nil
	if publication != nil {
		applied = publication.Committed()
	}
	if applied || (publication != nil && *publication != fseffect.PublicationNotCommitted) {
		mutation.checked.Report(context.WithoutCancel(ctx), tctx)
		sourceview.ReportRemainder(tctx, mutation.AbsPath, mutation.Remainder)
	}
	if applied && !mutation.IsDir && !mutation.IsLink && mutation.Op != api.SourceChangeOpDelete {
		tctx.RecordModelAuthoredCredentials(ctx, mutation.AbsPath, mutation.After)
		tools.RecordOwnRevision(ctx, mutation.AbsPath, mutation.AfterSHA256)
		if mutation.FromAbsPath == "" {
			tctx.Files.ProgramReads.Rewritten(mutation.AbsPath)
		}
	}
	if applied {
		activityID := tctx.Identity.ToolCallID
		if journal != nil && journal.ID() != "" {
			activityID = journal.ID()
		}
		bgCtx := context.WithoutCancel(ctx)
		tctx.RecordCheckoutUsed(bgCtx, mutation.AbsPath, activityID)
		if mutation.FromAbsPath != "" {
			fromID := activityID
			if fromID != "" {
				fromID += ":from"
			}
			tctx.RecordCheckoutUsed(bgCtx, mutation.FromAbsPath, fromID)
		}
	}
	if journal != nil {
		err := journal.Finish(ctx, publication, effectErr)
		committed := recordCommittedOutsideMutation(context.WithoutCancel(ctx), tctx, mutation, journal.ID())
		if !committed && applied {
			recordAgentMutationPaths(context.WithoutCancel(ctx), tctx, mutation)
		}
		return err
	}
	if !applied {
		return effectErr
	}
	return errors.Join(effectErr, commitAgentMutation(context.WithoutCancel(ctx), tctx, mutation))
}

type agentMutation struct {
	// Begin, when set, is called immediately before the first change on disk.
	Begin           func()
	checked         sourceview.Checked
	Memory          *toolcontract.ProgramMemory
	MetadataChange  string
	ChangeClass     string
	Op              api.SourceChangeOp
	AbsPath         string
	FromAbsPath     string
	MovedToAbsPath  string
	After           []byte
	Before          []byte
	BeforeSHA256    string
	AfterSHA256     string
	BeforeSize      int64
	AfterSize       int64
	BeforeFromDraft bool
	AfterFromDraft  bool
	IsDir           bool
	IsLink          bool
	Recursive       bool
	Unrecoverable   bool
	// Repositories counts the Git repositories a person is asked about.
	Repositories int
	// Replaces is set when After is no edit of Before.
	Replaces        bool
	RemovalSnapshot *sourceeffect.RemovalSnapshot
	RemovalIdentity string
	ReviewedFiles   []sourceeffect.ReviewedFile
	// Inside are files of the changed folder that the same review shows.
	Inside []tools.FileChange
	// Remainder is the aside path where the earlier version stayed on disk when
	// the save landed but the final unlink failed.
	Remainder string
}

type agentFileEvidence struct {
	release func()
	exists  bool
	isDir   bool
	isLink  bool
	content []byte
	sha256  string
	size    int64
}

// text returns the file's text, and false when it was not kept or is not text.
func (e agentFileEvidence) text() (string, bool) {
	if e.isDir || e.isLink || (e.content == nil && e.size > 0) {
		return "", false
	}
	return DecodeEditableText(e.content)
}

func captureAgentFileAt(loc fseffect.Location, ctx context.Context, memory *toolcontract.ProgramMemory, retainBody bool) (agentFileEvidence, error) {
	f, err := projectpaths.OpenForHost(loc.Root, loc.Rel)
	if os.IsNotExist(err) || errors.Is(err, os.ErrNotExist) {
		return agentFileEvidence{}, nil
	}
	if err != nil {
		return agentFileEvidence{}, err
	}
	return captureAgentFile(ctx, f, memory, retainBody)
}

// captureAgentFile owns one already-open descriptor and its admitted snapshot.
func captureAgentFile(ctx context.Context, f *os.File, memory *toolcontract.ProgramMemory, retainBody bool) (agentFileEvidence, error) {
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return agentFileEvidence{}, err
	}
	if !info.Mode().IsRegular() {
		return agentFileEvidence{exists: true, isDir: info.IsDir()}, nil
	}
	release, err := (ExecutionRevisions{Memory: memory}).reserveWorking(ctx, 36<<10)
	if err != nil {
		return agentFileEvidence{}, err
	}
	defer release()
	h := sha256.New()
	captured := revisionCapture{ctx: ctx, memory: memory}
	retainBody = retainBody && info.Size() <= sourceblob.MaxRevisionContentBytes
	var output io.Writer = h
	if retainBody {
		output = io.MultiWriter(h, &captured)
	}
	scratch := make([]byte, 32<<10)
	size, err := io.CopyBuffer(output, contextio.Reader{Context: ctx, Source: f}, scratch)
	if err != nil {
		captured.Close()
		return agentFileEvidence{}, err
	}
	var content []byte
	if retainBody {
		content = captured.bytes()
	}
	return agentFileEvidence{release: captured.Close, exists: true, content: content, sha256: hex.EncodeToString(h.Sum(nil)), size: size}, nil
}

func hashExistingBytes(content []byte) string {
	if content == nil {
		return ""
	}
	return textfile.SHA256(content)
}

type txLedger interface {
	LedgerDB() db.Handle
}

// Attribution and its source event commit as one fact.
func commitAgentMutation(ctx context.Context, tctx tools.ToolContext, m agentMutation) error {
	recordAgentMutationPaths(ctx, tctx, m)
	in, change, ok := agentCommitInputs(tctx, m)
	if !ok {
		return nil
	}
	if database := agentLedgerDB(tctx.Source.SourceLedger); database != nil {
		return commitAgentMutationTx(ctx, database, tctx.Source.SourceLedger, in, change)
	}
	return commitAgentMutationWithoutStore(ctx, tctx.Source.SourceLedger, in, change)
}

// Scratch, caches and host state produce no durable mutation.
func agentCommitInputs(tctx tools.ToolContext, m agentMutation) (sourceledger.RecordInput, sourcefeed.Change, bool) {
	return agentCommitInputsWithWorkspace(tctx, m, "")
}

func agentCommitInputsWithWorkspace(tctx tools.ToolContext, m agentMutation, workspaceID string) (sourceledger.RecordInput, sourcefeed.Change, bool) {
	root, path, located := tctx.RecordedWriteLocation(m.AbsPath)
	if tctx.Identity.ProjectID == "" || !located {
		return sourceledger.RecordInput{}, sourcefeed.Change{}, false
	}
	var fromRootID, fromPath string
	if m.FromAbsPath != "" {
		if fromRoot, from, ok := tctx.RecordedWriteLocation(m.FromAbsPath); ok {
			fromPath = from
			if fromRoot.ID != root.ID {
				fromRootID = fromRoot.ID
			}
		}
	}
	// Branchless worker calls produce no durable mutation.
	branch, branchErr := tctx.SourceBranch(root.ID)
	if branchErr != nil {
		return sourceledger.RecordInput{}, sourcefeed.Change{}, false
	}
	in := sourceledger.RecordInput{
		RecordLocation: sourceledger.RecordLocation{RootID: root.ID, Path: path, FromPath: fromPath, FromRootID: fromRootID, EntryKind: sourceledger.EntryKindFile},
		ProjectID:      tctx.Identity.ProjectID,
		BranchID:       branch,
		Op:             m.Op, ChangeClass: m.ChangeClass, Origin: api.SourceChangeOriginAgent,
		SessionID: tctx.Identity.SessionID, JobID: tctx.Identity.WorkerJobID, ToolCallID: tctx.Identity.ToolCallID,
		ToolName:     tctx.Invocation.ToolName,
		Turn:         tctx.Identity.UserTurn,
		BeforeSHA256: m.BeforeSHA256, AfterSHA256: m.AfterSHA256, Before: m.Before, After: m.After,
		BeforeSize: max(m.BeforeSize, int64(len(m.Before))), AfterSize: max(m.AfterSize, int64(len(m.After)))}
	if m.Replaces {
		in.Cause = sourceledger.CauseAgentReplacement
	}
	if m.Op == api.SourceChangeOpRename {
		// The approval previews the overwritten target; history follows the moved entry.
		in.Before, in.BeforeSHA256, in.BeforeSize = in.After, in.AfterSHA256, in.AfterSize
	}
	if m.MovedToAbsPath != "" {
		toRoot, to, ok := tctx.RecordedWriteLocation(m.MovedToAbsPath)
		if toBranch, err := tctx.SourceBranch(toRoot.ID); ok && err == nil {
			in.MovedTo = &sourceledger.MovedTo{BranchID: toBranch, RootID: toRoot.ID, Path: to}
		}
	}
	isDir := m.IsDir
	if m.IsDir {
		in.EntryKind = sourceledger.EntryKindDirectory
	} else if m.IsLink {
		in.EntryKind = sourceledger.EntryKindLink
	}
	if workspaceID == "" {
		workspaceID = sourceworkspace.ID(tctx.Identity.ProjectID, tctx.Source.Roots)
	}
	workspaceKind := tctx.Source.SourceWorkspaceKind
	if root.ID != "" && root.ID == tctx.Source.OutsideRoot.ID {
		workspaceKind = api.SourceWorkspaceKindProject
	}
	change := sourcefeed.Change{
		ProjectID:     tctx.Identity.ProjectID,
		WorkspaceID:   workspaceID,
		WorkspaceKind: workspaceKind,
		RootID:        root.ID,
		Path:          path,
		FromPath:      fromPath,
		FromRootID:    fromRootID,
		Op:            m.Op,
		Origin:        api.SourceChangeOriginAgent,
		SessionID:     tctx.Identity.SessionID,
		JobID:         tctx.Identity.WorkerJobID,
		ToolCallID:    tctx.Identity.ToolCallID,
		Turn:          tctx.Identity.UserTurn,
		AfterSHA256:   m.AfterSHA256,
		IsDir:         &isDir,
		AbsPath:       m.AbsPath,
		FromAbsPath:   m.FromAbsPath,
	}
	return in, change, true
}

func agentLedgerDB(ledger sourceledger.Recorder) db.Handle {
	source, ok := ledger.(txLedger)
	if !ok {
		return nil
	}
	return source.LedgerDB()
}

func commitAgentMutationTx(
	ctx context.Context,
	database db.Handle,
	ledger sourceledger.Recorder,
	in sourceledger.RecordInput,
	change sourcefeed.Change,
) error {
	prepared, err := ledger.Prepare(ctx, []sourceledger.RecordInput{in})
	if err != nil {
		return fmt.Errorf("source ledger preparation failed after successful write: %w", err)
	}
	defer prepared.Close()
	tx, err := database.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("source change transaction failed after successful write: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := prepared.CommitTx(ctx, tx); err != nil {
		return fmt.Errorf("source ledger record failed after successful write: %w", err)
	}
	delivery, err := sourcefeed.EmitTx(ctx, tx, change)
	if err != nil {
		return fmt.Errorf("source change announce failed after successful write: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("source change commit failed after successful write: %w", err)
	}
	delivery.DeliverCommitted()
	return nil
}

// Record before announcing when no transaction is available.
func commitAgentMutationWithoutStore(
	ctx context.Context,
	ledger sourceledger.Recorder,
	in sourceledger.RecordInput,
	change sourcefeed.Change,
) error {
	if ledger != nil {
		if err := ledger.Record(ctx, in); err != nil {
			return fmt.Errorf("source ledger record failed after successful write: %w", err)
		}
	}
	if err := sourcefeed.Emit(ctx, change); err != nil {
		return fmt.Errorf("source change announce failed after successful write: %w", err)
	}
	return nil
}

func recordAgentMutationPaths(ctx context.Context, tctx tools.ToolContext, m agentMutation) {
	kind := api.NavigationEntryKindFile
	if m.IsDir {
		kind = api.NavigationEntryKindFolder
	}
	tctx.RecordWriteSourcePath(m.AbsPath, kind)
	tctx.RecordChangedFile(ctx, m.AbsPath)
	if m.FromAbsPath != "" {
		tctx.RecordWriteSourcePath(m.FromAbsPath, kind)
		tctx.RecordChangedFile(ctx, m.FromAbsPath)
	}
}

func recordCommittedOutsideMutation(ctx context.Context, tc tools.ToolContext, mutation agentMutation, operationID string) bool {
	outsideID := tc.Source.OutsideRoot.ID
	if tc.Effects.Out == nil || outsideID == "" || mutation.IsDir || mutation.IsLink || operationID == "" {
		return false
	}
	if tc.Source.CheckoutUsage != nil {
		if resolved, ok := tc.Source.CheckoutUsage.ResolvePathCheckout(tc.Identity.ProjectID, mutation.AbsPath); ok && resolved.RootID != "" && resolved.RootRel != "" && resolved.RootRel != "." {
			return false
		}
	}
	_, _, inside := tc.SourceLocation(mutation.AbsPath)
	if inside {
		_, _, fromInside := tc.SourceLocation(mutation.FromAbsPath)
		if mutation.FromAbsPath == "" || fromInside {
			return false
		}
	}
	database := agentLedgerDB(tc.Source.SourceLedger)
	if database == nil {
		return false
	}
	effect, err := sourceledger.FindOutsideFileEffect(ctx, database, tc.Identity.ProjectID, outsideID, operationID)
	if err != nil {
		return false
	}
	record := func(rootID, path string) {
		if path == "" || rootID == "" {
			return
		}
		tc.RecordSourceLocation(api.NavigationTarget{
			ProjectID: tc.Identity.ProjectID, RootID: rootID, Path: path,
			FileID: effect.FileID, EntryKind: api.NavigationEntryKindFile,
		})
	}
	record(effect.RootID, effect.Path)
	record(effect.FromRootID, effect.FromPath)
	tc.RecordChangedFile(ctx, mutation.AbsPath)
	if mutation.FromAbsPath != "" {
		tc.RecordChangedFile(ctx, mutation.FromAbsPath)
	}
	return true
}
