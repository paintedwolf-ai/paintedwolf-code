// Package sourcefeed publishes durable source change events.
package sourcefeed

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceworkspace"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	selfWriteWindow    = time.Second
	maxChangesPerEvent = 512
)

// Change is one source mutation prepared for publication.
type Change struct {
	ProjectID     string                  `json:",omitempty"`
	WorkspaceID   string                  `json:",omitempty"`
	WorkspaceKind api.SourceWorkspaceKind `json:",omitempty"`
	BranchID      sourcebranch.ID         `json:",omitempty"`
	RootID        string                  `json:",omitempty"`
	FromRootID    string                  `json:",omitempty"`
	Path          string                  `json:",omitempty"`
	FromPath      string                  `json:",omitempty"`
	Op            api.SourceChangeOp      `json:",omitempty"`
	Origin        api.SourceChangeOrigin  `json:",omitempty"`
	IsDir         *bool                   `json:",omitempty"`
	SessionID     string                  `json:",omitempty"`
	JobID         string                  `json:",omitempty"`
	Turn          int                     `json:",omitempty"`
	ToolCallID    string                  `json:",omitempty"`
	AfterSHA256   string                  `json:",omitempty"`
	// AbsPath and FromAbsPath suppress watcher echoes.
	AbsPath     string `json:",omitempty"`
	FromAbsPath string `json:",omitempty"`
	// EchoSHA256, EchoGitOID, and AfterMode carry internal pre-rename/committed
	// identity for watcher echo suppression without altering the wire event contract.
	EchoSHA256   string      `json:"-"`
	EchoGitOID   string      `json:"-"`
	AfterMode    os.FileMode `json:"-"`
	HasAfterMode bool        `json:"-"`
	// staying are the paths of open documents that did not go with a rename.
	staying []string
	TS      time.Time `json:",omitempty"`
}

// Sink delivers source events durably.
type Sink interface {
	SourceChanged(ctx context.Context, ev api.SourceChangesEvent) error
	SourceChangedTx(ctx context.Context, tx *sql.Tx, ev api.SourceChangesEvent) error
	// Deliver wakes committed transactional events.
	Deliver()
}

type sinkBinding struct {
	sink Sink
}

// StagedDelivery holds one transaction's source event.
type StagedDelivery struct {
	project, workspace string
	sink               Sink
	notice             Notice
	writePaths         []hostWriteTarget
	delivered          atomic.Bool
}

type preparedChanges struct {
	event      api.SourceChangesEvent
	writePaths []hostWriteTarget
}

var bound atomic.Pointer[sinkBinding]

// Bind installs the process-wide sink.
func Bind(s Sink) func() {
	if s == nil {
		panic("sourcefeed: bind nil sink")
	}
	binding := &sinkBinding{sink: s}
	bound.Store(binding)
	return func() {
		bound.CompareAndSwap(binding, nil)
	}
}

// Emit publishes one source change event in a transaction of its own.
func Emit(ctx context.Context, c Change) error {
	prepared, err := prepareChanges([]Change{c}, false)
	if err != nil {
		return err
	}
	binding := bound.Load()
	if binding == nil {
		notifySourceObservers(prepared.event.ProjectID, prepared.event.WorkspaceID, changeNotice(prepared.event))
		return nil
	}
	if err := binding.sink.SourceChanged(ctx, prepared.event); err != nil {
		return err
	}
	noteHostWritePaths(prepared.writePaths)
	notifySourceObservers(prepared.event.ProjectID, prepared.event.WorkspaceID, changeNotice(prepared.event))
	return nil
}

// EmitBatch publishes a converged set of changes as one bounded wire event.
func EmitBatch(ctx context.Context, changes []Change) error {
	return emitBatch(ctx, changes, false, false)
}

func emitBatch(ctx context.Context, changes []Change, resync, gitChanged bool) error {
	prepared, err := prepareChanges(changes, resync)
	if err != nil {
		return err
	}
	prepared.event.GitChanged = gitChanged
	if len(prepared.event.Changes) == 0 && !prepared.event.Resync && !gitChanged {
		return nil
	}
	binding := bound.Load()
	if binding == nil {
		notifySourceObservers(prepared.event.ProjectID, prepared.event.WorkspaceID, changeNotice(prepared.event))
		return nil
	}
	if err := binding.sink.SourceChanged(ctx, prepared.event); err != nil {
		return err
	}
	noteHostWritePaths(prepared.writePaths)
	notifySourceObservers(prepared.event.ProjectID, prepared.event.WorkspaceID, changeNotice(prepared.event))
	return nil
}

// EmitProjectSignal invalidates projections after ledger changes without a path batch.
func EmitProjectSignal(ctx context.Context, projectID string, roots []projectroot.RootRef) error {
	return emitProjectSignal(ctx, projectID, sourceworkspace.ID(projectID, roots), false, false)
}

// EmitProjectSignalTx stages a projection invalidation with the ledger write.
func EmitProjectSignalTx(ctx context.Context, tx *sql.Tx, projectID string, roots []projectroot.RootRef) (*StagedDelivery, error) {
	event, err := projectSignal(projectID, sourceworkspace.ID(projectID, roots), false, false)
	if err != nil {
		return nil, err
	}
	return stageDelivery(ctx, tx, preparedChanges{event: event})
}

// EmitGitSignal publishes a recorded ref movement without manufacturing file changes.
func EmitGitSignal(ctx context.Context, projectID string, roots []projectroot.RootRef) error {
	return emitProjectSignal(ctx, projectID, sourceworkspace.ID(projectID, roots), false, true)
}

func emitProjectSignal(ctx context.Context, projectID, workspaceID string, resync, gitChanged bool) error {
	event, err := projectSignal(projectID, workspaceID, resync, gitChanged)
	if err != nil {
		return err
	}
	binding := bound.Load()
	if binding != nil {
		if err := binding.sink.SourceChanged(ctx, event); err != nil {
			return err
		}
	}
	notifySourceObservers(event.ProjectID, event.WorkspaceID, Notice{})
	return nil
}

// PublishWorkspaceResync publishes a project-scoped source_changed resync
// signal so active workspace consumers refresh watch coverage even when a
// root watcher could not be bound or background seeding hit watch limits.
func PublishWorkspaceResync(ctx context.Context, projectID, workspaceID string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return emitProjectSignal(ctx, projectID, workspaceID, true, false)
}

func projectSignal(projectID, workspaceID string, resync, gitChanged bool) (api.SourceChangesEvent, error) {
	projectID, workspaceID = strings.TrimSpace(projectID), strings.TrimSpace(workspaceID)
	if projectID == "" || workspaceID == "" {
		return api.SourceChangesEvent{}, fmt.Errorf("sourcefeed: project_id and workspace_id are required")
	}
	return api.SourceChangesEvent{
		ProjectID: projectID, WorkspaceID: workspaceID, WorkspaceKind: api.SourceWorkspaceKindProject,
		Changes: []api.SourceChange{}, Resync: resync, GitChanged: gitChanged,
	}, nil
}

// EmitProjectBatchTx stages changes in a project's attached roots as one event.
func EmitProjectBatchTx(ctx context.Context, tx *sql.Tx, projectID string, roots []projectroot.RootRef, changes []Change) (*StagedDelivery, error) {
	workspaceID := sourceworkspace.ID(projectID, roots)
	for i := range changes {
		changes[i].ProjectID, changes[i].WorkspaceID, changes[i].WorkspaceKind = projectID, workspaceID, api.SourceWorkspaceKindProject
	}
	return EmitBatchTx(ctx, tx, changes)
}

// EmitTx stages one source event in the caller's transaction.
func EmitTx(ctx context.Context, tx *sql.Tx, c Change) (*StagedDelivery, error) {
	return EmitBatchTx(ctx, tx, []Change{c})
}

// EmitBatchTx stages one bounded batch in the caller's transaction, which
// already holds the records of the changes.
func EmitBatchTx(ctx context.Context, tx *sql.Tx, changes []Change) (*StagedDelivery, error) {
	changes, err := withStayingDocuments(ctx, tx, changes)
	if err != nil {
		return nil, err
	}
	prepared, err := prepareChanges(changes, false)
	if err != nil {
		return nil, err
	}
	if len(prepared.event.Changes) == 0 {
		return nil, nil
	}
	return stageDelivery(ctx, tx, prepared)
}

// withStayingDocuments names the open documents that a recorded rename left at
// their old path.
func withStayingDocuments(ctx context.Context, tx *sql.Tx, changes []Change) ([]Change, error) {
	if tx == nil {
		return changes, nil
	}
	out := slices.Clone(changes)
	for i, change := range out {
		if change.Op != api.SourceChangeOpRename || change.FromPath == "" {
			continue
		}
		from := db.EditorPlace{ProjectID: change.ProjectID, BranchID: change.BranchID.String(), RootID: change.FromRootID, Path: change.FromPath}
		if from.RootID == "" {
			from.RootID = change.RootID
		}
		paths, err := db.EditorDocumentPathsAt(ctx, tx, from)
		if err != nil {
			return nil, err
		}
		out[i].staying = paths
	}
	return out, nil
}

func stageDelivery(ctx context.Context, tx *sql.Tx, prepared preparedChanges) (*StagedDelivery, error) {
	delivery := &StagedDelivery{project: prepared.event.ProjectID, workspace: prepared.event.WorkspaceID, writePaths: prepared.writePaths, notice: changeNotice(prepared.event)}
	binding := bound.Load()
	if binding != nil {
		if err := binding.sink.SourceChangedTx(ctx, tx, prepared.event); err != nil {
			return nil, err
		}
		delivery.sink = binding.sink
	}
	return delivery, nil
}

// DeliverCommitted records and wakes the committed events once.
func (d *StagedDelivery) DeliverCommitted() {
	if d == nil || !d.delivered.CompareAndSwap(false, true) {
		return
	}
	noteHostWritePaths(d.writePaths)
	if d.sink != nil {
		d.sink.Deliver()
	}
	notifySourceObservers(d.project, d.workspace, d.notice)
}

func (c Change) validate() error {
	if strings.TrimSpace(c.RootID) == "" || c.Path == "" {
		return fmt.Errorf("sourcefeed: root_id and path are required")
	}
	switch c.Op {
	case api.SourceChangeOpWrite, api.SourceChangeOpCreate, api.SourceChangeOpDelete:
	case api.SourceChangeOpRename:
		if c.FromPath == "" {
			return fmt.Errorf("sourcefeed: from_path is required for rename")
		}
	default:
		return fmt.Errorf("sourcefeed: invalid op %q", c.Op)
	}
	switch c.Origin {
	case api.SourceChangeOriginAgent, api.SourceChangeOriginUser, api.SourceChangeOriginExternal:
	default:
		return fmt.Errorf("sourcefeed: invalid origin %q", c.Origin)
	}
	return nil
}

func (c Change) event() api.SourceChange {
	ts := c.TS
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	isDir := c.IsDir
	if isDir == nil && c.Op != api.SourceChangeOpDelete && strings.TrimSpace(c.AbsPath) != "" {
		if info, err := os.Lstat(c.AbsPath); err == nil {
			value := info.IsDir()
			isDir = &value
		}
	}
	return api.SourceChange{
		RootID:           strings.TrimSpace(c.RootID),
		Path:             filepath.ToSlash(c.Path),
		FromRootID:       strings.TrimSpace(c.FromRootID),
		FromPath:         filepath.ToSlash(c.FromPath),
		StayingDocuments: c.staying,
		Op:               c.Op,
		Origin:           c.Origin,
		IsDir:            isDir,
		SessionID:        strings.TrimSpace(c.SessionID),
		WorkerID:         strings.TrimSpace(c.JobID),
		Turn:             c.Turn,
		ToolCallID:       strings.TrimSpace(c.ToolCallID),
		AfterSHA256:      strings.TrimSpace(c.AfterSHA256),
		ChangedAt:        ts,
	}
}

func prepareChanges(changes []Change, resync bool) (preparedChanges, error) {
	if len(changes) == 0 {
		return preparedChanges{}, nil
	}
	projectID := strings.TrimSpace(changes[0].ProjectID)
	workspaceID := strings.TrimSpace(changes[0].WorkspaceID)
	workspaceKind := changes[0].WorkspaceKind
	if projectID == "" || workspaceID == "" {
		return preparedChanges{}, fmt.Errorf("sourcefeed: project_id and workspace_id are required")
	}
	if !validWorkspaceKind(workspaceKind) {
		return preparedChanges{}, fmt.Errorf("sourcefeed: invalid workspace_kind %q", workspaceKind)
	}
	limit := min(len(changes), maxChangesPerEvent)
	var writePaths []hostWriteTarget
	for _, change := range changes {
		if strings.TrimSpace(change.ProjectID) != projectID ||
			strings.TrimSpace(change.WorkspaceID) != workspaceID || change.WorkspaceKind != workspaceKind {
			return preparedChanges{}, fmt.Errorf("sourcefeed: batch spans source workspaces")
		}
		if err := change.validate(); err != nil {
			return preparedChanges{}, err
		}
		if change.Origin == api.SourceChangeOriginExternal {
			continue
		}
		if change.AbsPath == "" && change.FromAbsPath == "" {
			continue
		}
		if writePaths == nil {
			writePaths = make([]hostWriteTarget, 0, len(changes))
		}
		// Rename echoes are suppressed only when the committed ledger or immutable inventory
		// snapshot supplies the file's known pre-rename digest/GitOID (zero foreground disk
		// read/hashing). When absent, fail open for the destination while suppressing the
		// known source absence.
		if change.Op == api.SourceChangeOpRename {
			echoDigest := change.EchoSHA256
			if echoDigest == "" {
				echoDigest = change.AfterSHA256
			}
			if change.AbsPath != "" && (echoDigest != "" || change.EchoGitOID != "") {
				if change.HasAfterMode || change.AfterMode != 0 {
					state := hostWriteState{digest: echoDigest, gitOID: change.EchoGitOID, mode: change.AfterMode}
					writePaths = append(writePaths, hostWriteTarget{path: change.AbsPath, preCaptured: &state})
				} else {
					writePaths = append(writePaths, hostWriteTarget{path: change.AbsPath, digest: echoDigest, gitOID: change.EchoGitOID})
				}
			}
			if change.FromAbsPath != "" {
				absent := hostWriteState{absent: true}
				writePaths = append(writePaths, hostWriteTarget{path: change.FromAbsPath, preCaptured: &absent})
			}
			continue
		}
		if change.Op == api.SourceChangeOpDelete {
			if change.AbsPath != "" {
				absent := hostWriteState{absent: true}
				writePaths = append(writePaths, hostWriteTarget{path: change.AbsPath, preCaptured: &absent})
			}
			continue
		}
		if change.AbsPath != "" {
			writePaths = append(writePaths, hostWriteTarget{path: change.AbsPath, digest: change.AfterSHA256})
		}
		if change.FromAbsPath != "" {
			writePaths = append(writePaths, hostWriteTarget{path: change.FromAbsPath})
		}
	}
	out := api.SourceChangesEvent{
		ProjectID: projectID, WorkspaceID: workspaceID, WorkspaceKind: workspaceKind,
		Changes: make([]api.SourceChange, 0, limit), Resync: resync || len(changes) > limit,
	}
	for _, change := range changes[:limit] {
		out.Changes = append(out.Changes, change.event())
	}
	return preparedChanges{event: out, writePaths: writePaths}, nil
}

func validWorkspaceKind(kind api.SourceWorkspaceKind) bool {
	switch kind {
	case api.SourceWorkspaceKindProject, api.SourceWorkspaceKindWorker:
		return true
	default:
		return false
	}
}
