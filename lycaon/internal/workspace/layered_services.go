package workspace

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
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
	"github.com/lycaon/lycaon/internal/osprocess"
)

const publishOperation = "publish_checkpoint"

// layeredServices are the host services every view on this Manager's branch root shares.
type layeredServices struct {
	stateRoot   string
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

// workerRuntimeDir places new and rebuilt views under the same project key.
// Recovery uses the actual directory saved with the mount identity.
func workerRuntimeDir(base, root string) string {
	return filepath.Join(base, adapterRuntimeDirName, filepath.Base(filepath.Dir(root)))
}

// BranchGitObjectStores are the engine's retained object stores a branch's repositories borrow from,
// which hold the history its checkpoints' own objects build on.
func BranchGitObjectStores(stateRoot, branchRoot string) []string {
	if stateRoot == "" || strings.TrimSpace(branchRoot) == "" {
		return nil
	}
	base := enginepaths.WorkerBranchesRootUnder(stateRoot)
	return []string{
		privategit.RetainedObjectsDir(enginepaths.PrivateGitDirUnder(base)),
		adapter.RetainedGitObjectsDir(workerRuntimeDir(base, branchRoot)),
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
		stateRoot: m.stateRoot, privateGit: gitManager, recovery: claims, retention: durableRetention{claims: claims},
		coordinator: claim.NewCoordinator(),
	}, nil
}

// branchLayeredView is the live state a mounted branch holds besides its claim.
type branchLayeredView struct {
	engine    *consumer.Engine
	publisher *checkpoint.Publisher
	services  *layeredServices
	workerID  string
	viewID    string
	losses    releaseLosses
	// released proves the release to a retry of what comes after it.
	released adapter.ReleaseReceipt
}

// release settles the view's recorded writers and gives the view up once. A retry gets the same receipt.
func (v *branchLayeredView) release(ctx context.Context) (adapter.ReleaseReceipt, error) {
	if v.released.Settled {
		return v.released, nil
	}
	// A materialized view has no recorded writers to settle first.
	if v.engine != nil {
		if err := v.services.recovery.SettleRecordedWriters(ctx, v.workerID, v.viewID); err != nil {
			return adapter.ReleaseReceipt{}, err
		}
	}
	receipt, err := v.services.coordinator.ReleaseWorkerView(ctx, v.viewID, v.services.retention)
	if len(v.losses) == 0 {
		v.losses.record(receipt)
	}
	if err == nil {
		v.released = receipt
	}
	return receipt, err
}

// branchViewReleaser releases the live view of a branch whose preparation failed after its claim.
type branchViewReleaser struct{ branchRoot string }

func (r branchViewReleaser) Release(ctx context.Context, viewID string) (adapter.ReleaseReceipt, error) {
	branchClaimsMu.RLock()
	view := branchClaimStates[filepath.Clean(r.branchRoot)].layered
	branchClaimsMu.RUnlock()
	if view == nil || view.viewID != viewID {
		return adapter.ReleaseReceipt{}, fmt.Errorf("branch %s does not hold view %q", r.branchRoot, viewID)
	}
	consumer.UnregisterEngine(view.engine)
	receipt, err := view.release(ctx)
	if err != nil {
		consumer.RestoreEngine(view.engine, r.branchRoot)
	}
	return receipt, err
}

// barrierHookHolder is a mounted adapter, which takes no checkpoint of a view without its hooks.
type barrierHookHolder interface {
	SetBarrierHooks(viewID string, quiesce, flush func(context.Context, string) error) error
}

// viewWritersHeldByBarrier is the barrier's writer step for an engine-served view. The server holds
// every mutation at the gate for the barrier's whole span, including from a worker's background
// process, so there is nothing further to stop and no writable mapping the engine holds.
func viewWritersHeldByBarrier(context.Context, string) error { return nil }

// bindViewConsumer gives a claimed or recovered mounted view its barrier hooks, its one consumer
// Engine and its checkpoint publisher. The Engine registers itself for every path of the view, and
// its settlement unregisters all of them.
func bindViewConsumer(
	branchRoot string,
	cv *claim.ClaimedView,
	projectID string,
	tracker *observation.Tracker,
	services *layeredServices,
) (*branchLayeredView, error) {
	prepared := cv.Prepared
	holder, ok := cv.Adapter.(barrierHookHolder)
	if !ok {
		return nil, fmt.Errorf("adapter %s cannot take a checkpoint of view %s", cv.Adapter.ID(), prepared.ViewID)
	}
	if err := holder.SetBarrierHooks(prepared.ViewID, viewWritersHeldByBarrier, viewWritersHeldByBarrier); err != nil {
		return nil, err
	}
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
	mountPaths := make([]string, 0, len(connections))
	for _, connection := range connections {
		mountPaths = append(mountPaths, connection.MountPath)
	}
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
func settleBranchLayeredView(ctx context.Context, branchRoot string, view *branchLayeredView, losses *releaseLosses) error {
	if view.engine == nil {
		return settleMaterializedBranchView(ctx, view)
	}
	consumer.UnregisterEngine(view.engine)
	receipt, err := view.release(ctx)
	if err == nil {
		err = view.services.recovery.ForgetReleasedView(view.workerID, receipt)
	}
	if len(view.losses) != 0 {
		*losses = append(*losses, view.losses...)
	}
	if err != nil {
		consumer.RestoreEngine(view.engine, branchRoot)
		return err
	}
	view.losses = nil
	return nil
}

// BranchProcessRecorder returns the launch hook naming each process started in branchRoot, so that
// the folder stays until it has ended: in the recovery record of a mounted view, else in the branch's
// metadata. The view is looked up at each start because recovery can rebuild it on another adapter.
func BranchProcessRecorder(branchRoot string) func(osprocess.Incarnation) error {
	clean := filepath.Clean(branchRoot)
	return func(first osprocess.Incarnation) error {
		raw, _ := sharedBranchViews.Load(clean)
		st, _ := raw.(branchViewState)
		if st.selection.Facts.PreparationKind != adapter.PreparationMounted || len(st.views) == 0 || st.views[0] == nil {
			return recordBranchWriter(clean, adapter.IdentityOf(first))
		}
		if st.writers == nil {
			return fmt.Errorf("mounted view of %s has no recovery record for its writers", clean)
		}
		return st.writers.RecordWorkerProcess(BranchName(clean), st.views[0].ViewID, adapter.IdentityOf(first))
	}
}

// PublishBranchCheckpoint publishes a branch's private changes under the adapter's barrier. It runs at
// worker completion. An empty ID without an error selects baseline capture for an earlier format.
// When settled is non-nil, the publication chains onto the branch's last settled checkpoint (if any).
func PublishBranchCheckpoint(ctx context.Context, stateRoot, branchRoot string, settled ...SettledCheckpoint) (string, error) {
	view, handled, err := branchCaptureView(ctx, stateRoot, branchRoot)
	if err != nil || !handled {
		return "", err
	}
	var parents []string
	if len(settled) > 0 && settled[0] != nil {
		if prev, err := lastHeldCheckpoint(branchRoot, settled[0]); err != nil {
			return "", err
		} else if prev != "" {
			parents = []string{prev}
		}
	}
	return publishLayeredCheckpoint(ctx, branchRoot, view, fmt.Sprintf("%s-%s", view.viewID, uuid.NewString()[:8]), "", parents)
}

// branchCaptureView finds the view a branch's checkpoint is captured through, reopening one that an
// earlier process left. handled is false for a branch of an earlier format.
func branchCaptureView(ctx context.Context, stateRoot, branchRoot string) (view *branchLayeredView, handled bool, err error) {
	branchClaimsMu.RLock()
	rec, ok := branchClaimStates[filepath.Clean(branchRoot)]
	branchClaimsMu.RUnlock()
	if ok && rec.layered == nil && rec.reopen != nil {
		layered, err := rec.reopen(ctx)
		if err != nil {
			return nil, true, err
		}
		rec.layered = layered
		ok = true
	}
	if ok && rec.layered != nil {
		return rec.layered, true, nil
	}
	checkpoints, err := BranchUsesCheckpoints(branchRoot)
	if err != nil {
		return nil, true, branchUnreadable(ctx, stateRoot, branchRoot, err)
	}
	if checkpoints {
		// An empty baseline would seal the whole tree as this worker's change.
		return nil, true, branchUnreadable(ctx, stateRoot, branchRoot, errors.New("no view to capture through"))
	}
	return nil, false, nil
}

// publishLayeredCheckpoint journals the publication around the transaction: a crash between the two
// leaves a begun phase that recovery treats as interrupted, and only a committed transition names
// the checkpoint a worker can rebuild from. The branch metadata then points promotion at it.
// contentDigest, when set, is the only content that may stand under checkpointID.
func publishLayeredCheckpoint(ctx context.Context, branchRoot string, view *branchLayeredView, checkpointID, contentDigest string, parents []string) (string, error) {
	if err := checkMaterializedRepositories(branchRoot, view); err != nil {
		return "", err
	}
	coordinator := view.services.recovery
	if err := coordinator.RecordTransition(view.workerID, view.viewID, recovery.PhasePublication, recovery.StateBegin, checkpointID, publishOperation, nil, false); err != nil {
		return "", err
	}
	result, err := publishWithPrivateGit(ctx, view, checkpointID, contentDigest, parents)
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
	dir, err := openBranchMeta(view.services.stateRoot, branchRoot)
	if err != nil {
		return "", err
	}
	defer func() { _ = dir.Close() }()
	if err := recordBranchCheckpoint(dir, view.services.stateRoot, coordinator.CheckpointStore(), result.Manifest, nil); err != nil {
		return "", err
	}
	return result.Manifest.CheckpointID, nil
}

func recordBranchCheckpoint(dir *os.Root, stateRoot string, store *checkpoint.Store, manifest checkpoint.Manifest, finish func(*JobMeta)) error {
	digest, err := manifest.ContentDigest()
	if err != nil {
		return err
	}
	lifecycle := bloblifecycle.ForDevice(stateRoot)
	lifecycle.RLock()
	defer lifecycle.RUnlock()
	meta, err := loadHeldMeta(dir)
	if err != nil {
		return err
	}
	meta.LastPublishedCheckpointID, meta.LastPublishedCheckpointDigest = manifest.CheckpointID, digest
	meta.CheckpointStoreDir = store.RootDir()
	if finish != nil {
		finish(&meta)
	}
	return writeHeldMeta(dir, meta, replaceRecord)
}

func publishWithPrivateGit(ctx context.Context, view *branchLayeredView, checkpointID, contentDigest string, parents []string) (checkpoint.PublishResult, error) {
	git, err := privateGitSnapshot(ctx, view.services.privateGit, view.viewID, checkpointID, view.services.recovery.CheckpointStore().RootDir())
	if err != nil {
		return checkpoint.PublishResult{}, err
	}
	req := checkpoint.PublishRequest{
		CheckpointID: checkpointID, ContentDigest: contentDigest, Trigger: checkpoint.TriggerWorkerCompletion, PrivateGit: git,
		ParentCheckpoints: parents,
	}
	if len(parents) > 0 {
		req.CommitRetention = func(cCtx context.Context, cpID string, blobs, gitObjects []string) error {
			return view.services.recovery.CommitCheckpointRetention(cCtx, view.workerID, cpID, blobs, gitObjects, parents)
		}
	}
	return view.publisher.Publish(ctx, req)
}

// Only a missing publication permits looking in the store the host now owns.
func locatePublication(meta JobMeta, defaultDir, id string) (*checkpoint.Store, checkpoint.Manifest, error) {
	for _, dir := range []string{meta.CheckpointStoreDir, defaultDir} {
		if dir == "" {
			continue
		}
		store, manifest, err := checkpoint.OpenStoredManifest(dir, id)
		if err == nil {
			if id == meta.LastPublishedCheckpointID && meta.LastPublishedCheckpointDigest != "" {
				digest, err := manifest.ContentDigest()
				if err != nil {
					return nil, checkpoint.Manifest{}, err
				}
				if digest != meta.LastPublishedCheckpointDigest {
					return nil, checkpoint.Manifest{}, fmt.Errorf("%w: %w", checkpoint.ErrInvalidManifest, checkpoint.ErrContentChanged)
				}
			}
			return store, manifest, nil
		}
		if !errors.Is(err, checkpoint.ErrCheckpointNotFound) {
			return nil, checkpoint.Manifest{}, err
		}
		if dir == defaultDir {
			break
		}
	}
	return nil, checkpoint.Manifest{}, fmt.Errorf("%w: %q", checkpoint.ErrCheckpointNotFound, id)
}

// OpenPublication looks up the selected round, which may predate this folder's latest result.
func (meta JobMeta) OpenPublication(stateRoot, id string) (*checkpoint.Store, checkpoint.Manifest, error) {
	var defaultDir string
	if stateRoot != "" {
		defaultDir = filepath.Join(enginepaths.WorkerRecoveryRootUnder(stateRoot), "checkpoints")
	}
	return locatePublication(meta, defaultDir, id)
}

// ReadBranchCheckpoint reads the folder's publication pointer. The caller
// selects its round before opening the corresponding manifest.
func ReadBranchCheckpoint(branchRoot string) (storeDir, checkpointID string, err error) {
	if branchRoot == "" {
		return "", "", nil
	}
	meta, err := LoadJobMeta(enginepaths.MetaDirForBranchRoot(branchRoot))
	if err != nil || meta.LastPublishedCheckpointID == "" {
		return "", "", err
	}
	return meta.CheckpointStoreDir, meta.LastPublishedCheckpointID, nil
}

// BranchCheckpoint reports whether the branch records a published checkpoint.
func BranchCheckpoint(branchRoot string) (storeDir, checkpointID string, ok bool) {
	dir, id, err := ReadBranchCheckpoint(branchRoot)
	return dir, id, err == nil && id != ""
}

// privateGitSnapshot captures each root's private refs and exports the objects those refs add, beside
// the checkpoint, where promotion imports them from. It captures only what was
// initialized, here or by an earlier process: a view whose worker never touched Git has none, and
// capturing must not initialize it.
func privateGitSnapshot(ctx context.Context, mgr *privategit.Manager, viewID, checkpointID, storeDir string) (checkpoint.PrivateGitSnapshot, error) {
	snapshot := checkpoint.PrivateGitSnapshot{}
	held, err := mgr.HoldsRepository(ctx, viewID)
	if err != nil {
		return checkpoint.PrivateGitSnapshot{}, err
	}
	if held {
		state, err := mgr.CaptureCheckpointGitState(ctx, viewID, checkpointID)
		if err != nil {
			return checkpoint.PrivateGitSnapshot{}, err
		}
		if err := mgr.ExportCheckpointObjects(ctx, viewID, state, checkpoint.CheckpointGitObjectsDir(storeDir, checkpointID, "")); err != nil {
			return checkpoint.PrivateGitSnapshot{}, err
		}
		maps.Copy(state.Refs, state.Tags)
		snapshot.HeadRef, snapshot.Refs, snapshot.RetainedObjects = state.HeadSymbolic, state.Refs, state.Artifact.ReachableOIDs
	}
	for _, secondary := range mgr.SecondaryViews(viewID) {
		if held, err := mgr.HoldsRepository(ctx, secondary); err != nil {
			return checkpoint.PrivateGitSnapshot{}, err
		} else if !held {
			continue
		}
		state, err := mgr.CaptureCheckpointGitState(ctx, secondary, checkpointID)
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
		maps.Copy(state.Refs, state.Tags)
		snapshot.Roots[rootID] = checkpoint.RootGitRefs{HeadRef: state.HeadSymbolic, Refs: state.Refs}
		snapshot.RetainedObjects = append(snapshot.RetainedObjects, state.Artifact.ReachableOIDs...)
	}
	return snapshot, nil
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
		raw, ok := sharedBranchViews.Load(clean)
		if !ok {
			return
		}
		st := raw.(branchViewState)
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
