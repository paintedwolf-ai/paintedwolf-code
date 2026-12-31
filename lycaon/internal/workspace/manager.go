package workspace

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/branchgen"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
	"github.com/lycaon/lycaon/internal/workerplacement"
	"github.com/lycaon/lycaon/pkg/api"
)

var sharedBranchViews sync.Map // map[string]branchViewState

// ErrWorkspaceStorageExhausted identifies a branch write that failed because
// the central application-data volume cannot accept more data.
var ErrWorkspaceStorageExhausted = errors.New("worker workspace storage exhausted")

// BranchUnreadableError reports a worker whose files are in its folder, but whose changes cannot be
// told from them, because what the folder was made from is damaged or gone. Trying again cannot help.
type BranchUnreadableError struct {
	Root string
	Err  error
}

func (e *BranchUnreadableError) Error() string {
	return fmt.Sprintf("worker folder %s cannot be read back: %v", e.Root, e.Err)
}

func (e *BranchUnreadableError) Unwrap() error { return e.Err }

// branchUnreadable classifies why a branch could not be opened again. A call that ended, a full disk
// and an absent volume say nothing about the branch.
func branchUnreadable(ctx context.Context, stateRoot, branchRoot string, err error) error {
	err = classifyProvisionError(err)
	if err == nil || errors.Is(err, ErrWorkspaceStorageExhausted) {
		return err
	}
	if ended := ctx.Err(); ended != nil {
		return errors.Join(ended, err)
	}
	if errors.Is(err, ErrBranchVolumeUnavailable) || (stateRoot == "" && enginepaths.WorkerPlacementFolderOf(branchRoot) != "") {
		return err
	}
	if absent := BranchVolumeAvailable(stateRoot, branchRoot); absent != nil {
		return errors.Join(absent, err)
	}
	return &BranchUnreadableError{Root: branchRoot, Err: err}
}

func classifyProvisionError(err error) error {
	var capacityErr *adapter.WorkspaceCapacityError
	if err != nil && (isStorageExhausted(err) || errors.As(err, &capacityErr)) {
		return errors.Join(ErrWorkspaceStorageExhausted, err)
	}
	return err
}

// ProvisionStrategy is the storage path a materialized worker takes, from its clone probe.
type ProvisionStrategy string

const (
	ProvisionDirectCoW  ProvisionStrategy = "direct_cow"
	ProvisionDirectCopy ProvisionStrategy = "direct_copy"
)

// StageCostDeclared is reported once a materialized worker's cost is known, before its first byte
// moves, with the cost in TotalEntries and TotalBytes.
const StageCostDeclared = "cost_declared"

// StageBranchPrepared closes a worker's preparation with what it left out.
const StageBranchPrepared = "branch_prepared"

// PreparationProgress is ephemeral worker-claim progress.
type PreparationProgress struct {
	Strategy          ProvisionStrategy
	Stage             string
	Files             int64
	Bytes             int64
	TotalBytes        int64
	TotalEntries      int64
	UnreadableEntries int64
	NotClonableReason api.WorkspaceNotClonableReason
}

type (
	preparationReporterKey struct{}
	workspaceSelectionKey  struct{}
)

type workspaceSelectionContext struct {
	selection     adapter.WorkspaceSelection
	taskPathHints []string
}

const preparationReportInterval = 250 * time.Millisecond

// WithPreparationReporter attaches a worker-visible progress sink to a claim.
func WithPreparationReporter(ctx context.Context, report func(PreparationProgress)) context.Context {
	if report == nil {
		return ctx
	}
	var mu sync.Mutex
	var lastReport time.Time
	lastStage := ""
	throttled := func(progress PreparationProgress) {
		mu.Lock()
		defer mu.Unlock()
		now := time.Now()
		if progress.Stage == lastStage && now.Sub(lastReport) < preparationReportInterval {
			return
		}
		lastStage = progress.Stage
		lastReport = now
		report(progress)
	}
	return context.WithValue(ctx, preparationReporterKey{}, throttled)
}

// WithWorkspaceSelection attaches an explicit WorkspaceSelection and optional informational
// task path hints to a workspace provisioning context.
func WithWorkspaceSelection(ctx context.Context, selection adapter.WorkspaceSelection, taskPathHints ...string) context.Context {
	return context.WithValue(ctx, workspaceSelectionKey{}, workspaceSelectionContext{
		selection:     selection,
		taskPathHints: append([]string(nil), taskPathHints...),
	})
}

type workspaceProjectKey struct{}

// WithWorkspaceProject names the project a worker view belongs to.
func WithWorkspaceProject(ctx context.Context, projectID string) context.Context {
	return context.WithValue(ctx, workspaceProjectKey{}, strings.TrimSpace(projectID))
}

func workspaceProjectFromContext(ctx context.Context, fallback string) string {
	if id, ok := ctx.Value(workspaceProjectKey{}).(string); ok && id != "" {
		return id
	}
	return fallback
}

func workspaceSelectionFromContext(ctx context.Context) (adapter.WorkspaceSelection, []string, bool) {
	val, ok := ctx.Value(workspaceSelectionKey{}).(workspaceSelectionContext)
	if !ok {
		return adapter.WorkspaceSelection{}, nil, false
	}
	return val.selection, val.taskPathHints, true
}

func reportPreparation(ctx context.Context, progress PreparationProgress) {
	if report, ok := ctx.Value(preparationReporterKey{}).(func(PreparationProgress)); ok {
		report(progress)
	}
}

// Binding is one isolated worker sandbox: a view of the project tree living
// outside the repo. There is no git interaction and no linked worktree.
type Binding struct {
	// Only the creating call can unwind an incomplete claim under its
	// original provision lock. Reopened bindings need recorded evidence.
	preparing string

	ID          string
	StateRoot   string
	Root        string
	Selection   WorkspaceStrategySelection
	View        *adapter.PreparedView
	Adapter     adapter.Adapter
	Preparation Preparation
	// ReleaseReference commits a bound job's release after its runtime
	// has settled. Only the last holder can remove the folder.
	ReleaseReference func(*recovery.WorkingProof) (bool, error)
	// SkipMaterializedSettle allows a closed-worker release to retain an
	// unreadable materialized copy inside ReleaseReference under exclusive lock
	// without failing settlement on unreadable files first. Mounted views still
	// require settlement and are refused by RefuseMountedBranch.
	SkipMaterializedSettle bool
	// RetainedInRecovery reports that ReleaseReference preserved the
	// unpublished tree in the recovery folder under the exclusive lock.
	RetainedInRecovery bool
}

// Preparation records where a worker's branch was placed and what building its view did. It is
// empty for a binding that reused an already complete branch.
type Preparation struct {
	Clonable          bool
	NotClonableReason api.WorkspaceNotClonableReason
	PlacementFolder   string
	Materialized      adapter.MaterializeStats
}

type branchViewState struct {
	selection WorkspaceStrategySelection
	views     []*adapter.PreparedView
	losses    releaseLosses
	// writers records processes for a mounted view, whose settlement names them.
	writers *recovery.Coordinator
}

// Filesystem supplies effects for workspace placement and preparation.
type Filesystem struct {
	CloneFile        adapter.FileCloner
	AvailableStorage func(path string) (bytes uint64, known bool, err error)
}

// Manager creates and destroys per-job worker sandboxes.
type Manager struct {
	branchRoot string
	// stateRoot holds the placement registry; branchRoot sits directly under it.
	stateRoot    string
	filesystem   Filesystem
	selector     *adapter.Selector
	recovery     *recovery.Coordinator
	incarnations *branchgen.Registry
	connections  startupConnections
	viewsMu      sync.Mutex
	views        map[string]branchViewState
	privateGit   *privategit.Manager

	layeredOnce sync.Once
	services    *layeredServices
	servicesErr error
}

// NewManager creates worker sandboxes with the selected adapters.
func NewManager(branchRoot string, selector *adapter.Selector, filesystem Filesystem) *Manager {
	if selector == nil {
		panic("workspace: NewManager requires a selector")
	}
	if filesystem.AvailableStorage == nil {
		filesystem.AvailableStorage = availableStorageBytes
	}
	branchRoot = strings.TrimSpace(branchRoot)
	stateRoot := filepath.Dir(branchRoot)
	if registry, err := workerplacement.Load(stateRoot); err == nil {
		workerplacement.Publish(registry)
	}
	return &Manager{
		branchRoot:   branchRoot,
		stateRoot:    stateRoot,
		selector:     selector,
		filesystem:   filesystem,
		incarnations: branchgen.New(),
		views:        make(map[string]branchViewState),
	}
}

// BranchBase is the directory this manager keeps branches under.
func (m *Manager) BranchBase() string { return m.branchRoot }

// WithIncarnations binds an explicit incarnation registry constructed at
// composition so the workspace manager and resolvers share one engine nonce.
func (m *Manager) WithIncarnations(reg *branchgen.Registry) *Manager {
	if reg != nil {
		m.incarnations = reg
	}
	return m
}

func (m *Manager) advanceIncarnation(branchRoot string) {
	if m != nil && m.incarnations != nil {
		m.incarnations.Advance(branchRoot)
	}
}

// WithRecovery settles and rebuilds this manager's worker views through coord.
func (m *Manager) WithRecovery(coord *recovery.Coordinator) *Manager {
	m.recovery = coord
	return m
}

func (m *Manager) recordBranchViews(branchRoot string, sel WorkspaceStrategySelection, views ...*adapter.PreparedView) {
	m.viewsMu.Lock()
	defer m.viewsMu.Unlock()
	if m.views == nil {
		m.views = make(map[string]branchViewState)
	}
	clean := filepath.Clean(branchRoot)
	st := branchViewState{
		selection: sel,
		views:     append([]*adapter.PreparedView(nil), views...),
	}
	if sel.Facts.PreparationKind == adapter.PreparationMounted {
		st.writers = m.recovery
		if st.writers == nil && m.services != nil {
			st.writers = m.services.recovery
		}
	}
	m.views[clean] = st
	sharedBranchViews.Store(clean, st)
}

// forgetBranchViews drops the record of views a claim settlement already released.
func (m *Manager) forgetBranchViews(branchRoot string) {
	key := filepath.Clean(branchRoot)
	m.viewsMu.Lock()
	delete(m.views, key)
	m.viewsMu.Unlock()
	sharedBranchViews.Delete(key)
}

// releaseBranchViews releases the adapter views recorded for a branch and names the ones it settled.
// A view that fails stays recorded with its data in custody, and the caller keeps the branch.
func (m *Manager) releaseBranchViews(ctx context.Context, branchRoot string, losses *releaseLosses) (map[string]bool, error) {
	key := filepath.Clean(branchRoot)
	m.viewsMu.Lock()
	st, ok := m.views[key]
	m.viewsMu.Unlock()
	settled := make(map[string]bool, len(st.views))
	if !ok || st.selection.Adapter == nil {
		return settled, nil
	}
	// The binding can still name a view released before a sibling failed.
	for _, receipt := range st.losses {
		settled[receipt.ViewID] = true
	}
	remaining := make([]*adapter.PreparedView, 0, len(st.views))
	var errs []error
	for _, v := range st.views {
		if v == nil {
			continue
		}
		if err := releaseAdapterView(ctx, st.selection.Adapter, v.ViewID, &st.losses); err != nil {
			errs = append(errs, err)
			remaining = append(remaining, v)
			continue
		}
		settled[v.ViewID] = true
		if m.services != nil {
			if err := m.services.privateGit.ReleaseView(v.ViewID); err != nil {
				errs = append(errs, err)
			}
		}
	}
	m.viewsMu.Lock()
	defer m.viewsMu.Unlock()
	*losses = append(*losses, st.losses...)
	if len(remaining) > 0 {
		st.views = remaining
		m.views[key] = st
		sharedBranchViews.Store(key, st)
		return settled, errors.Join(errs...)
	}
	delete(m.views, key)
	sharedBranchViews.Delete(key)
	return settled, errors.Join(errs...)
}

// releaseAdapterView releases one view and requires proof it settled. A view the adapter no longer
// holds has nothing left to release.
func releaseAdapterView(ctx context.Context, adp adapter.Adapter, viewID string, losses *releaseLosses) error {
	receipt, err := adp.Release(context.WithoutCancel(ctx), viewID)
	var adapterErr *adapter.AdapterError
	if errors.As(err, &adapterErr) && adapterErr.ReasonCode == adapter.ReasonViewNotFound {
		return nil
	}
	if err != nil {
		return err
	}
	if !receipt.Settled {
		return fmt.Errorf("adapter %s left view %s unsettled: %s", adp.ID(), viewID, receipt.ReasonCode)
	}
	losses.record(receipt)
	return nil
}

// LookupBranchPreparedView returns the active PreparedView (when in-process) and its
// durable AdapterFacts and ViewID for a prepared worker branch root.
func LookupBranchPreparedView(branchRoot string) (*adapter.PreparedView, adapter.AdapterFacts, string, bool) {
	clean, err := cleanBranchRoot(branchRoot)
	if err != nil {
		return nil, adapter.AdapterFacts{}, "", false
	}
	if raw, ok := sharedBranchViews.Load(clean); ok {
		st := raw.(branchViewState)
		if len(st.views) > 0 && st.views[0] != nil {
			v := st.views[0]
			facts := v.Facts
			if facts.AdapterID == "" {
				facts = st.selection.Facts
			}
			return v, facts, v.ViewID, true
		}
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(clean))
	if err != nil || !meta.folderState().finished() || meta.AdapterFacts == nil || meta.AdapterFacts.AdapterID == "" {
		return nil, adapter.AdapterFacts{}, "", false
	}
	viewID := strings.TrimSpace(meta.PreparedViewID)
	if viewID == "" {
		viewID = BranchName(clean)
	}
	return nil, *meta.AdapterFacts, viewID, true
}

// BranchViewKind returns "mounted" or "materialized" when a prepared branch
// view is recorded for branchRoot, or empty when none is prepared yet.
func BranchViewKind(branchRoot string) string {
	if _, facts, _, ok := LookupBranchPreparedView(branchRoot); ok && facts.PreparationKind != "" {
		return string(facts.PreparationKind)
	}
	return ""
}

func absDir(dir string) (string, error) {
	dir = strings.TrimSpace(dir)
	if dir == "" {
		return "", fmt.Errorf("project dir required")
	}
	return filepath.Abs(dir)
}

// GiveUpBranchRoot releases any host-process registration held for this
// manager's branch root during shutdown.
func (m *Manager) GiveUpBranchRoot() {}
