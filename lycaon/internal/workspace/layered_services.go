package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/bloblifecycle"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/adapter"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/claim"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/layeredfs/observation"
	"github.com/lycaon/lycaon/internal/layeredfs/privategit"
	"github.com/lycaon/lycaon/internal/layeredfs/recovery"
)

const publishOperation = "publish_checkpoint"

// layeredServices are the host services every view on this Manager's branch root shares.
type layeredServices struct {
	privateGit  *privategit.Manager
	recovery    *recovery.Coordinator
	retention   claim.RetentionRegistrar
	coordinator *claim.Coordinator
}

// durableRetention records view retention in the recovery coordinator's claims, which its garbage
// collection honors and which survive an engine restart.
type durableRetention struct{ claims *recovery.Coordinator }

func (r durableRetention) RegisterClaim(_ context.Context, workerID, viewID string, _ []string) (string, error) {
	claimID := "claim-view-" + viewID
	err := r.claims.AcquireClaim(recovery.RetentionClaim{
		ClaimID: claimID, Kind: recovery.ClaimActiveView, HolderID: workerID, WorkerID: workerID, ViewID: viewID,
	})
	return claimID, err
}

func (r durableRetention) ReleaseClaim(claimID string) error { return r.claims.ReleaseClaim(claimID) }

func (r durableRetention) HoldUnresolved(_ context.Context, workerID, viewID string) (string, error) {
	claimID := "claim-unsettled-" + viewID
	err := r.claims.AcquireClaim(recovery.RetentionClaim{
		ClaimID: claimID, Kind: recovery.ClaimUnresolvedSettlement, HolderID: workerID, WorkerID: workerID, ViewID: viewID,
	})
	return claimID, err
}

// OpenPrivateGit opens the private Git manager for a worker branch root.
func OpenPrivateGit(branchRoot string) (*privategit.Manager, error) {
	return privategit.NewManager(privategit.ManagerConfig{BackingDir: enginepaths.PrivateGitDirUnder(branchRoot)})
}

// branchRuntimeDir is the adapter runtime directory of a branch's project, beside its branches.
func branchRuntimeDir(branchRoot string) string {
	clean := filepath.Clean(branchRoot)
	return filepath.Join(filepath.Dir(filepath.Dir(clean)), adapterRuntimeDirName, filepath.Base(filepath.Dir(clean)))
}

// BranchGitObjectStores are the engine's retained object stores a branch's repositories borrow from,
// which hold the history its checkpoints' own objects build on.
func BranchGitObjectStores(branchRoot string) []string {
	if strings.TrimSpace(branchRoot) == "" {
		return nil
	}
	base := filepath.Dir(filepath.Dir(filepath.Clean(branchRoot)))
	return []string{
		privategit.RetainedObjectsDir(enginepaths.PrivateGitDirUnder(base)),
		adapter.RetainedGitObjectsDir(branchRuntimeDir(branchRoot)),
	}
}

// WithPrivateGit shares the host's private Git manager, the one the Git tools consult, with this Manager.
func (m *Manager) WithPrivateGit(mgr *privategit.Manager) *Manager {
	m.privateGit = mgr
	return m
}

// layered returns the shared services, opening them under the branch root on first use.
func (m *Manager) layered() (*layeredServices, error) {
	m.layeredOnce.Do(func() {
		m.services, m.servicesErr = m.openLayeredServices()
	})
	return m.services, m.servicesErr
}

func (m *Manager) openLayeredServices() (*layeredServices, error) {
	if strings.TrimSpace(m.branchRoot) == "" {
		return nil, fmt.Errorf("worker branch root is unavailable")
	}
	gitManager := m.privateGit
	if gitManager == nil {
		var err error
		gitManager, err = OpenPrivateGit(m.branchRoot)
		if err != nil {
			return nil, err
		}
	}
	claims := m.recovery
	if claims == nil {
		recoveryDir := filepath.Join(m.branchRoot, adapterRuntimeDirName, "recovery")
		store, err := checkpoint.NewStore(filepath.Join(recoveryDir, "checkpoints"))
		if err != nil {
			return nil, err
		}
		claims, err = recovery.NewCoordinator(recovery.CoordinatorConfig{
			RootDir: recoveryDir, CheckpointStore: store, GitStore: gitManager.Store(), GitManager: gitManager,
			ProcessCtrl: recovery.RecordedProcessController{},
		})
		if err != nil {
			return nil, err
		}
	}
	return &layeredServices{
		privateGit: gitManager, recovery: claims, retention: durableRetention{claims: claims},
		coordinator: claim.NewCoordinator(m.selector),
	}, nil
}

// branchLayeredView is the live state a mounted branch holds besides its claim.
type branchLayeredView struct {
	engine    *consumer.Engine
	publisher *checkpoint.Publisher
	services  *layeredServices
	workerID  string
	viewID    string
}

// bindViewConsumer creates the view's one consumer Engine and its checkpoint publisher. The Engine
// registers itself for every path of the view, and its settlement unregisters all of them.
func bindViewConsumer(
	branchRoot string,
	cv *claim.ClaimedView,
	projectID string,
	tracker *observation.Tracker,
	services *layeredServices,
) (*branchLayeredView, error) {
	prepared := cv.Prepared
	store := services.recovery.CheckpointStore()
	if err := adoptClaimedView(cv, projectID, services.recovery); err != nil {
		return nil, err
	}
	roots := make([]layeredfs.RootSpec, 0, len(prepared.Roots))
	for _, r := range prepared.Roots {
		roots = append(roots, layeredfs.RootSpec{ID: r.RootID, Label: r.Label, TrunkPath: r.SourcePath, Subroot: r.Subroot, IsPrimary: r.IsPrimary})
	}
	tracker.BindCore(prepared.Core, roots...)
	if err := tracker.BindViewCapabilities(observation.ViewCapabilitiesFromPreparedView(prepared)); err != nil {
		return nil, err
	}
	engine, err := consumer.NewEngine(consumer.EngineConfig{
		ViewID: prepared.ViewID, PreparedView: prepared, Adapter: cv.Adapter, Roots: roots,
		CheckpointStore: store, Tracker: tracker, Index: newCatalogSourceIndex(projectID, prepared.Roots),
	})
	if err != nil {
		return nil, err
	}
	consumer.RegisterBranchEngine(branchRoot, engine)
	publisher, err := newViewPublisher(cv, store, services, roots)
	if err != nil {
		consumer.UnregisterEngine(engine)
		return nil, err
	}
	return &branchLayeredView{engine: engine, publisher: publisher, services: services, workerID: cv.Identity.WorkerID, viewID: prepared.ViewID}, nil
}

// adoptClaimedView gives recovery the view's journal and identity before any process can enter it, so
// writers have a record to join and a later engine settles this view like any other.
func adoptClaimedView(cv *claim.ClaimedView, projectID string, coordinator *recovery.Coordinator) error {
	prepared := cv.Prepared
	connections, err := adapter.LoadRecordedConnections(prepared.RuntimeViewDir)
	if err != nil {
		return err
	}
	mountPaths := connectionMountPaths(connections)
	if len(mountPaths) == 0 {
		for _, root := range prepared.Roots {
			mountPaths = append(mountPaths, root.WorkspacePath)
		}
	}
	return coordinator.AdoptRecordedView(recovery.RecordedView{
		WorkerID: cv.Identity.WorkerID, ViewID: prepared.ViewID, TaskID: cv.Identity.WorkerID, ProjectID: projectID,
		AdapterID: cv.Adapter.ID(), Mounted: true, BackingDir: prepared.BackingDir, RuntimeViewDir: prepared.RuntimeViewDir,
		MountPaths: mountPaths, Connections: connections,
	})
}

// settleBranchLayeredView releases a mounted branch. Its Engine is withdrawn first so nothing new
// starts on the view, and restored if settlement fails, because the view is then still live.
func settleBranchLayeredView(ctx context.Context, branchRoot string, view *branchLayeredView) error {
	if view.engine == nil {
		return settleMaterializedBranchView(ctx, view)
	}
	consumer.UnregisterEngine(view.engine)
	err := view.services.recovery.SettleRecordedWriters(ctx, view.workerID, view.viewID)
	if err == nil {
		err = view.services.coordinator.ReleaseWorkerView(ctx, view.viewID, view.services.retention)
	}
	if err == nil {
		err = view.services.recovery.ForgetReleasedView(view.workerID, view.viewID)
	}
	if err != nil {
		consumer.RestoreEngine(view.engine, branchRoot)
		return err
	}
	return nil
}

// BranchProcessRecorder returns the launch hook naming each process started in branchRoot's mounted
// view. The view is looked up at each start because recovery can rebuild it on another adapter.
func BranchProcessRecorder(branchRoot string) func(pid int) error {
	clean := filepath.Clean(branchRoot)
	return func(pid int) error {
		st, ok := liveViews(clean)
		if !ok {
			return nil
		}
		if st.selection.Facts.PreparationKind != adapter.PreparationMounted || len(st.views) == 0 || st.views[0] == nil {
			return nil
		}
		if st.writers == nil {
			return fmt.Errorf("mounted view of %s has no recovery record for its writers", clean)
		}
		identity, err := adapter.CurrentProcessIdentity(pid)
		if err != nil {
			return err
		}
		return st.writers.RecordWorkerProcess(jobIDForBranch(clean), st.views[0].ViewID, identity)
	}
}

// BranchHasPrivateGitDivergence reports whether a branch's private Git history
// diverged from its initial state (for example, a commit-only round with no
// working-tree file changes).
func BranchHasPrivateGitDivergence(ctx context.Context, branchRoot string) (bool, error) {
	rec, ok := liveClaim(branchRoot)
	if ok && rec.layered == nil && rec.reopen != nil {
		layered, err := rec.reopen(ctx)
		if err != nil {
			return false, fmt.Errorf("reopen materialized view: %w", err)
		}
		rec.layered = layered
	}
	if !ok || rec.layered == nil || rec.layered.services == nil || rec.layered.services.privateGit == nil {
		return false, nil
	}
	return rec.layered.services.privateGit.HasDivergence(ctx, rec.layered.viewID)
}

// SettledCheckpoint reports whether a result holds a checkpoint a branch published. An attempt that
// published and then failed to commit leaves one no result holds, and its changes still belong to
// the round that is running.
type SettledCheckpoint func(checkpointID string) bool

// PublishBranchCheckpoint publishes a branch's changes since the last checkpoint it published.
func PublishBranchCheckpoint(ctx context.Context, branchRoot string) (checkpointID string, err error) {
	return PublishRoundCheckpoint(ctx, branchRoot, nil)
}

// PublishRoundCheckpoint publishes a branch's changes since the last checkpoint a result holds, under
// the adapter's barrier. It runs when a worker's round ends, the boundary every view shares; only a
// mounted view has any other. The checkpoint is empty only for a branch of an earlier format, whose
// changes its baseline captures instead.
func PublishRoundCheckpoint(ctx context.Context, branchRoot string, settled SettledCheckpoint) (checkpointID string, err error) {
	rec, ok := liveClaim(branchRoot)
	if ok && rec.layered == nil && rec.reopen != nil {
		layered, err := rec.reopen(ctx)
		if err != nil {
			return "", fmt.Errorf("reopen materialized view: %w", err)
		}
		rec.layered = layered
		ok = true
	}
	unsettled, err := UnsettledCheckpoint(branchRoot, settled)
	if err != nil {
		return "", err
	}
	if unsettled != "" {
		// An earlier attempt published this round. Without a view, or without changes since, that
		// checkpoint already holds everything the round did.
		changed, _, live, err := HasBranchChangesSinceCheckpoint(ctx, branchRoot, nil)
		if err != nil {
			return "", err
		}
		if !live || !changed {
			return unsettled, nil
		}
	}
	if ok && rec.layered != nil {
		return publishLayeredCheckpoint(ctx, branchRoot, rec.layered, settled)
	}
	uses, err := BranchUsesCheckpoints(branchRoot)
	if err != nil {
		return "", fmt.Errorf("read the record of worker branch %s: %w", branchRoot, err)
	}
	if uses {
		// An empty baseline would seal the whole tree as this worker's change.
		return "", fmt.Errorf("worker branch %s has no view to capture through", branchRoot)
	}
	return "", nil
}

// publishLayeredCheckpoint journals the publication around the transaction: a crash between the two
// leaves a begun phase that recovery treats as interrupted, and only a committed transition names
// the checkpoint a worker can rebuild from. The branch metadata then points promotion at it.
func publishLayeredCheckpoint(ctx context.Context, branchRoot string, view *branchLayeredView, settled SettledCheckpoint) (string, error) {
	checkpointID := fmt.Sprintf("%s-%s", view.viewID, uuid.NewString()[:8])
	coordinator := view.services.recovery
	if err := coordinator.RecordTransition(view.workerID, view.viewID, recovery.PhasePublication, recovery.StateBegin, checkpointID, publishOperation, nil, false); err != nil {
		return "", err
	}
	result, err := publishWithPrivateGit(ctx, branchRoot, view, checkpointID, settled)
	if err != nil {
		_, stateErr := view.services.coordinator.RecordCheckpointFailure(view.viewID, checkpointID, adapter.ReasonBarrierFailed, err.Error())
		return "", errors.Join(err, stateErr, coordinator.RecordTransition(view.workerID, view.viewID, recovery.PhasePublication, recovery.StateFailed, checkpointID, publishOperation, nil, false))
	}
	if err := coordinator.RecordTransition(view.workerID, view.viewID, recovery.PhasePublication, recovery.StateCommitted, checkpointID, publishOperation, nil, false); err != nil {
		return "", err
	}
	if _, err := view.services.coordinator.RecordCheckpointPublished(view.viewID, result.Manifest.CheckpointID); err != nil {
		return "", err
	}
	if err := recordBranchCheckpoint(branchRoot, coordinator.CheckpointStore(), result.Manifest.CheckpointID); err != nil {
		return "", err
	}
	return result.Manifest.CheckpointID, nil
}

func recordBranchCheckpoint(branchRoot string, store *checkpoint.Store, checkpointID string) error {
	lifecycle := bloblifecycle.ForDevice(branchLifecycleDataDir(branchRoot))
	lifecycle.Lock()
	defer lifecycle.Unlock()
	metaDir := enginepaths.MetaDirForBranchRoot(branchRoot)
	meta, err := LoadJobMeta(metaDir)
	if err != nil {
		return err
	}
	meta.LastPublishedCheckpointID, meta.CheckpointStoreDir = checkpointID, store.RootDir()
	return WriteJobMeta(metaDir, meta)
}

func publishWithPrivateGit(ctx context.Context, branchRoot string, view *branchLayeredView, checkpointID string, settled SettledCheckpoint) (checkpoint.PublishResult, error) {
	store := view.services.recovery.CheckpointStore()
	git, err := privateGitSnapshot(ctx, view.services.privateGit, view.viewID, checkpointID, store.RootDir())
	if err != nil {
		return checkpoint.PublishResult{}, err
	}
	req := checkpoint.PublishRequest{
		CheckpointID: checkpointID, Trigger: checkpoint.TriggerWorkerCompletion, PrivateGit: git,
	}
	held, err := lastHeldCheckpoint(branchRoot, settled)
	if err != nil {
		return checkpoint.PublishResult{}, err
	}
	if prevCP := held.parent(); prevCP != "" {
		req.ParentCheckpointID = prevCP
		req.CommitRetention = func(cCtx context.Context, cpID string, blobs, gitObjects []string) error {
			return view.services.recovery.CommitCheckpointRetention(cCtx, view.workerID, cpID, blobs, gitObjects, []string{prevCP})
		}
	}
	return view.publisher.Publish(ctx, req)
}

// HasBranchChangesSinceCheckpoint reports whether branchRoot's live layered
// view differs from the last checkpoint a result holds, or from its lane base
// when none does.
func HasBranchChangesSinceCheckpoint(ctx context.Context, branchRoot string, settled SettledCheckpoint) (hasChanges, hasPrevCP, handled bool, err error) {
	clean := filepath.Clean(strings.TrimSpace(branchRoot))
	if clean == "" || clean == "." {
		return false, false, false, nil
	}
	rec, ok := liveClaim(clean)
	if ok && rec.layered == nil && rec.reopen != nil {
		layered, rErr := rec.reopen(ctx)
		if rErr != nil {
			return false, false, true, fmt.Errorf("reopen materialized view: %w", rErr)
		}
		rec.layered = layered
	}
	if !ok || rec.layered == nil || rec.layered.publisher == nil {
		unsettled, err := UnsettledCheckpoint(clean, settled)
		return unsettled != "", false, unsettled != "" || err != nil, err
	}
	held, err := lastHeldCheckpoint(clean, settled)
	if err != nil {
		return false, false, true, err
	}
	prevCP := held.parent()
	gitState, err := inspectPrivateGitState(ctx, rec.layered.services.privateGit, rec.layered.viewID)
	if err != nil {
		return false, prevCP != "", true, err
	}
	changed, err := rec.layered.publisher.HasChangesSinceParent(ctx, prevCP, gitState)
	if err != nil {
		return false, prevCP != "", true, err
	}
	return changed, prevCP != "", true, nil
}

// UnsettledCheckpoint names the last checkpoint a branch published when it belongs to no result.
func UnsettledCheckpoint(branchRoot string, settled SettledCheckpoint) (string, error) {
	if settled == nil {
		return "", nil
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(branchRoot))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the record of worker branch %s: %w", branchRoot, err)
	}
	if id := meta.LastPublishedCheckpointID; id != "" && !settled(id) {
		return id, nil
	}
	return "", nil
}

// ErrCheckpointGone reports a recorded checkpoint that no store has, so what a branch holds cannot be
// checked.
var ErrCheckpointGone = errors.New("a recorded checkpoint is gone")

// heldCheckpoint is the last checkpoint of a branch that a result holds. The id is empty when there is
// none.
type heldCheckpoint struct {
	id string
	// replaced says that its content is gone and the tree was published again without it.
	replaced bool
}

// parent is the checkpoint the branch's next one can be recorded on.
func (h heldCheckpoint) parent() string {
	if h.replaced {
		return ""
	}
	return h.id
}

// lastHeldCheckpoint walks back from the last checkpoint published on branchRoot to the first one that
// settled accepts; a nil settled accepts every one. A checkpoint is asked for by its name first, because
// its result stays known when its content is gone. ErrCheckpointGone means that the content was needed.
func lastHeldCheckpoint(branchRoot string, settled SettledCheckpoint) (heldCheckpoint, error) {
	clean := strings.TrimSpace(branchRoot)
	if clean == "" {
		return heldCheckpoint{}, nil
	}
	clean = filepath.Clean(clean)
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(clean))
	if errors.Is(err, os.ErrNotExist) {
		return heldCheckpoint{}, nil
	}
	if err != nil {
		return heldCheckpoint{}, err
	}
	accepts := func(id string) bool { return settled == nil || settled(id) }
	id, laneID := strings.TrimSpace(meta.LastPublishedCheckpointID), ""
	for id != "" && !slices.Contains(meta.ReplacedCheckpointIDs, id) {
		if laneID == "" && accepts(id) {
			return heldCheckpoint{id: id}, nil
		}
		manifest, err := loadBranchManifest(clean, meta, id)
		if err != nil {
			return heldCheckpoint{}, err
		}
		if laneID == "" {
			laneID = manifest.WorkerID
		}
		if manifest.WorkerID != laneID {
			// The base of a stacked worker is no checkpoint of this lane.
			break
		}
		if accepts(id) {
			return heldCheckpoint{id: id}, nil
		}
		if len(manifest.ParentCheckpoints) != 1 {
			break
		}
		id = manifest.ParentCheckpoints[0]
	}
	for _, id := range slices.Backward(meta.ReplacedCheckpointIDs) {
		if accepts(id) {
			return heldCheckpoint{id: id, replaced: true}, nil
		}
	}
	return heldCheckpoint{}, nil
}

func loadBranchManifest(branchRoot string, meta JobMeta, checkpointID string) (checkpoint.Manifest, error) {
	storeDir := branchCheckpointStoreDir(branchRoot, meta, checkpointID)
	if storeDir == "" {
		return checkpoint.Manifest{}, fmt.Errorf("%w: %s", ErrCheckpointGone, checkpointID)
	}
	store, err := checkpoint.NewStore(storeDir)
	if err != nil {
		return checkpoint.Manifest{}, err
	}
	manifest, err := store.LoadManifest(checkpointID)
	if errors.Is(err, checkpoint.ErrCheckpointNotFound) || errors.Is(err, os.ErrNotExist) {
		return checkpoint.Manifest{}, fmt.Errorf("%w: %s", ErrCheckpointGone, checkpointID)
	}
	return manifest, err
}

func checkpointManifestExists(storeDir, checkpointID string) bool {
	if strings.TrimSpace(storeDir) == "" || strings.TrimSpace(checkpointID) == "" {
		return false
	}
	info, err := os.Stat(filepath.Join(storeDir, "checkpoints", checkpointID, "manifest.json"))
	return err == nil && info.Mode().IsRegular()
}

// branchCheckpointStoreDir names the store holding checkpointID for branchRoot: the store the branch
// recorded, or the recovery store beside its worker branches when a restore moved the data folder.
func branchCheckpointStoreDir(branchRoot string, meta JobMeta, checkpointID string) string {
	if checkpointManifestExists(meta.CheckpointStoreDir, checkpointID) {
		return meta.CheckpointStoreDir
	}
	stateRoot := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Clean(branchRoot))))
	beside := filepath.Join(enginepaths.WorkerRecoveryRootUnder(stateRoot), "checkpoints")
	if checkpointManifestExists(beside, checkpointID) {
		return beside
	}
	return ""
}

// BranchOrigin is what a branch's own record says about where it started.
type BranchOrigin struct {
	// Chain is the checkpoint it was prepared from and that one's ancestors,
	// newest first. It is empty for a branch prepared from source.
	Chain []string
	// Lost reports a tree that is gone with no checkpoint to rebuild it from. A
	// mounted tree leaves with its view.
	Lost bool
}

// ReadBranchOrigin reads a branch's origin from its record.
func ReadBranchOrigin(branchRoot string) (BranchOrigin, error) {
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(filepath.Clean(branchRoot)))
	if err != nil {
		return BranchOrigin{}, fmt.Errorf("read branch origin: %w", err)
	}
	present, err := BranchTreePresent(branchRoot)
	if err != nil {
		return BranchOrigin{}, fmt.Errorf("read branch origin: %w", err)
	}
	return BranchOrigin{
		Chain: slices.Clone(meta.ParentCheckpointIDs),
		Lost:  meta.LastPublishedCheckpointID == "" && !present,
	}, nil
}

// RoundStart returns the checkpoints a branch's next one will record as its
// start: the last one a result holds, else what the branch was prepared from.
func RoundStart(branchRoot string, settled SettledCheckpoint) ([]string, error) {
	origin, err := ReadBranchOrigin(branchRoot)
	if err != nil {
		return nil, err
	}
	last, err := lastHeldCheckpoint(branchRoot, settled)
	if err != nil {
		return nil, fmt.Errorf("read what the workspace holds: %w", err)
	}
	if last.id == "" {
		return origin.Chain, nil
	}
	return []string{last.id}, nil
}

// BranchCheckpoint names the store and checkpoint a branch last published.
func BranchCheckpoint(branchRoot string) (storeDir, checkpointID string, ok bool) {
	clean := strings.TrimSpace(branchRoot)
	if clean == "" {
		return "", "", false
	}
	clean = filepath.Clean(clean)
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(clean))
	if err != nil || meta.LastPublishedCheckpointID == "" {
		return "", "", false
	}
	storeDir = branchCheckpointStoreDir(clean, meta, meta.LastPublishedCheckpointID)
	if storeDir == "" {
		// A recorded checkpoint that is gone stays named, so loading it fails instead of finding none.
		storeDir = meta.CheckpointStoreDir
	}
	return storeDir, meta.LastPublishedCheckpointID, storeDir != ""
}

// privateGitSnapshot captures each root's private refs and exports the objects those refs add, beside
// the checkpoint, where promotion imports them from. It captures only once a repository was
// initialized: a view whose worker never touched Git has none, and capturing must not initialize it.
func privateGitSnapshot(ctx context.Context, mgr *privategit.Manager, viewID, checkpointID, storeDir string) (checkpoint.PrivateGitSnapshot, error) {
	snapshot := checkpoint.PrivateGitSnapshot{}
	metrics, initialized := mgr.RepoMetrics(viewID, ".")
	if initialized && metrics.State == privategit.StateReady {
		state, err := mgr.CaptureCheckpointGitState(ctx, viewID, checkpointID)
		if err != nil {
			return checkpoint.PrivateGitSnapshot{}, err
		}
		if err := mgr.ExportCheckpointObjects(ctx, viewID, state, checkpoint.CheckpointGitObjectsDir(storeDir, checkpointID, "")); err != nil {
			return checkpoint.PrivateGitSnapshot{}, err
		}
		headRef := state.HeadSymbolic
		if headRef == "" {
			headRef = state.HeadOID
		}
		snapshot.HeadRef, snapshot.Refs, snapshot.IndexDigest, snapshot.RetainedObjects = headRef, state.Refs, state.IndexDigest, state.Artifact.ReachableOIDs
	}
	for _, secondary := range mgr.SecondaryViews(viewID) {
		if metrics, initialized := mgr.RepoMetrics(secondary, "."); !initialized || metrics.State != privategit.StateReady {
			continue
		}
		state, err := mgr.CaptureCheckpointGitState(ctx, secondary, checkpointID+"-"+secondary)
		if err != nil {
			return checkpoint.PrivateGitSnapshot{}, err
		}
		rootID := strings.TrimPrefix(secondary, viewID+"-")
		if err := mgr.ExportCheckpointObjects(ctx, secondary, state, checkpoint.CheckpointGitObjectsDir(storeDir, checkpointID, rootID)); err != nil {
			return checkpoint.PrivateGitSnapshot{}, err
		}
		if snapshot.Roots == nil {
			snapshot.Roots = map[string]checkpoint.RootGitRefs{}
		}
		secHead := state.HeadSymbolic
		if secHead == "" {
			secHead = state.HeadOID
		}
		snapshot.Roots[rootID] = checkpoint.RootGitRefs{HeadRef: secHead, Refs: state.Refs, IndexDigest: state.IndexDigest}
		snapshot.RetainedObjects = append(snapshot.RetainedObjects, state.Artifact.ReachableOIDs...)
	}
	return snapshot, nil
}

func inspectPrivateGitState(ctx context.Context, mgr *privategit.Manager, viewID string) (*checkpoint.GitChangeState, error) {
	if mgr == nil {
		return nil, nil
	}
	out := &checkpoint.GitChangeState{}
	hasAny := false
	if state, ok, err := mgr.InspectGitState(ctx, viewID); err != nil {
		return nil, err
	} else if ok {
		hasAny = true
		out.Snapshot.HeadRef = state.HeadRef
		out.Snapshot.Refs = state.Refs
		out.Snapshot.IndexDigest = state.IndexDigest
		out.ChangedFromInitial = out.ChangedFromInitial || state.ChangedFromInitial
	}
	for _, secondary := range mgr.SecondaryViews(viewID) {
		state, ok, err := mgr.InspectGitState(ctx, secondary)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue
		}
		hasAny = true
		rootID := strings.TrimPrefix(secondary, viewID+"-")
		if out.Snapshot.Roots == nil {
			out.Snapshot.Roots = map[string]checkpoint.RootGitRefs{}
		}
		out.Snapshot.Roots[rootID] = checkpoint.RootGitRefs{
			HeadRef:     state.HeadRef,
			Refs:        state.Refs,
			IndexDigest: state.IndexDigest,
		}
		out.ChangedFromInitial = out.ChangedFromInitial || state.ChangedFromInitial
	}
	if !hasAny {
		return nil, nil
	}
	return out, nil
}

// PathInvalidator drops what a mounted view's kernel cache holds for one path.
type PathInvalidator interface {
	InvalidatePath(viewID string, qpath layeredfs.QualifiedPath) error
}

// BranchPathInvalidator tells a branch's mounted view that a trunk path changed, so the kernel
// asks again instead of serving its cache until the TTL runs out. A view without kernel
// invalidation relies on its TTL alone.
func BranchPathInvalidator(branchRoot string) func(layeredfs.QualifiedPath) {
	clean := filepath.Clean(branchRoot)
	return func(qpath layeredfs.QualifiedPath) {
		st, ok := liveViews(clean)
		if !ok {
			return
		}
		invalidator, ok := st.selection.Adapter.(PathInvalidator)
		if !ok || st.selection.Facts.PreparationKind != adapter.PreparationMounted {
			return
		}
		for _, view := range st.views {
			if view != nil {
				_ = invalidator.InvalidatePath(view.ViewID, qpath)
			}
		}
	}
}
