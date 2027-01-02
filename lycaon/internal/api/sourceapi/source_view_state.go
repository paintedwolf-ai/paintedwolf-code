package sourceapi

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"time"

	"github.com/lycaon/lycaon/internal/api/httpio"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcetree"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func viewProjectionRevision(intent, projection string) string {
	sum := sha256.Sum256([]byte(intent + "\x00" + projection))
	return hex.EncodeToString(sum[:])
}

func treeAddress(address wire.SourceTreeAddress) sourcetree.Address {
	return sourcetree.Address{WorkspaceKey: address.WorkspaceKey, Root: address.RootID, Path: address.Path}
}
func wireTreeAddress(address sourcetree.Address) wire.SourceTreeAddress {
	return wire.SourceTreeAddress{WorkspaceKey: address.WorkspaceKey, RootID: address.Root, Path: address.Path}
}
func wireViewExtent(extent pagedview.Extent) wire.SourceViewExtent {
	return wire.SourceViewExtent{Rows: extent.Rows, Complete: extent.Complete}
}

func (view *sourceView) snapshot(ctx context.Context) (wire.SourceView, error) {
	return view.snapshotMode(ctx, false)
}

func (view *sourceView) observeSnapshot(ctx context.Context) (wire.SourceView, error) {
	return view.snapshotMode(ctx, true)
}

func (view *sourceView) snapshotMode(ctx context.Context, observe bool) (wire.SourceView, error) {
	for {
		if err := ctx.Err(); err != nil {
			return wire.SourceView{}, err
		}
		read, release := view.read()
		state, err := read.snapshotMode(ctx, observe)
		if err == nil {
			err = read.validate()
		}
		release()
		if !errors.Is(err, pagedview.ErrRevision) {
			return state, err
		}
	}
}

func (view *sourceViewRead) snapshot(ctx context.Context) (wire.SourceView, error) {
	return view.snapshotMode(ctx, false)
}

func (view *sourceViewRead) snapshotMode(ctx context.Context, observe bool) (wire.SourceView, error) {
	intentRevision := view.intentRevision
	if view.navigation.tree == nil {
		extent := wire.SourceViewExtent{Complete: view.state == wire.SourceViewStateReady}
		if view.comparisonData.projection != nil {
			rows, err := view.comparisonData.projection.Extent(ctx)
			if err != nil {
				return wire.SourceView{}, err
			}
			extent.Rows = rows
		}
		return wire.SourceView{Comparison: &wire.SourceComparisonView{Kind: "comparison", ID: view.id,
			IntentRevision: intentRevision, ProjectionRevision: viewProjectionRevision(intentRevision, view.projectionRevision),
			State: view.state, Extent: extent, ExpiresAt: view.expires, Failure: view.failure,
			Intent: view.comparisonData.comparisonIntent, Comparison: view.comparisonData.details}}, nil
	}
	revision := pagedview.Revision{Projection: view.projectionRevision}
	extent := pagedview.Extent{}
	var err error
	if !view.reviewing.reviewPreparing {
		if view.presentation != nil {
			revision, extent = view.presentation.Revision()
		} else if observe {
			revision, extent, err = view.navigation.tree.ObserveRevision(ctx)
		} else {
			revision, extent, err = view.navigation.tree.Revision(ctx)
		}
		var preparation *sourcetree.PreparationError
		if errors.As(err, &preparation) {
			view.state = wire.SourceViewStateFailed
			view.failure = sourcePreparationFailure(view.responses, preparation, "The file tree could not be prepared.")
			err = nil
		}
		if errors.Is(err, pagedview.ErrPreparing) {
			err = nil
			view.state = wire.SourceViewStatePreparing
			revision = pagedview.Revision{Projection: view.projectionRevision}
		}
	}
	if err != nil {
		return wire.SourceView{}, err
	}
	intent := view.navigation.treeIntent
	if view.navigation.treeInitialized {
		intent.Disclosures = make([]wire.SourceTreeDisclosure, 0)
		for _, entry := range view.navigation.tree.Intent() {
			disclosure := wire.SourceTreeDisclosure{Address: wireTreeAddress(entry.Address), Open: entry.Disclosure.Open, Recursive: entry.Disclosure.Recursive}

			intent.Disclosures = append(intent.Disclosures, disclosure)
		}
	}
	var workerWorkspaces []wire.WorkerWorkspaceDescriptor
	if intent.IncludeWorkers && len(view.navigation.workers) > 0 {
		workerWorkspaces = make([]wire.WorkerWorkspaceDescriptor, 0, len(view.navigation.workers))
		for _, ws := range view.navigation.workers {
			if marks := view.navigation.tree.WorkerWorkspaceChangeMarks(ws.WorkspaceKey); marks != nil && marks.Ready {
				if marks.Unavailable {
					ws.ChangesUnavailable = true
					ws.ChangeSummary = nil
				} else {
					ws.ChangesUnavailable = false
					ws.ChangeSummary = &wire.WorkerWorkspaceChangeSummary{
						Changed:         marks.Summary.Changed,
						Deleted:         marks.Summary.Deleted,
						UnmappedChanges: marks.Summary.UnmappedChanges,
					}
				}
			}
			workerWorkspaces = append(workerWorkspaces, ws)
		}
	}
	return wire.SourceView{Tree: &wire.SourceTreeView{Kind: "tree", ID: view.id,
		IntentRevision: intentRevision, ProjectionRevision: revision.Projection,
		State: view.state, Extent: wireViewExtent(extent), ExpiresAt: view.expires, Failure: view.failure,
		WorkspaceID: view.workspaceID, Intent: intent, Roots: view.navigation.roots, OutsideLocations: view.navigation.outsideLocations(), WorkerWorkspaces: workerWorkspaces, WorkersUnavailable: view.navigation.workersUnavailable(), LoadingDirectories: view.navigation.tree.LoadingDirectories()}}, nil
}

// Lease renewals and pending reads can change while the same tree still serves frames.
func sourceViewPublication(snapshot wire.SourceView) ([sha256.Size]byte, error) {
	if tree := snapshot.Tree; tree != nil {
		observed := *tree
		observed.LoadingDirectories = 0
		observed.ExpiresAt = time.Time{}
		snapshot = wire.SourceView{Tree: &observed}
	} else if comparison := snapshot.Comparison; comparison != nil {
		observed := *comparison
		observed.ExpiresAt = time.Time{}
		snapshot = wire.SourceView{Comparison: &observed}
	}
	body, err := json.Marshal(snapshot)
	if err != nil {
		return [sha256.Size]byte{}, err
	}
	return sha256.Sum256(body), nil
}

// Notifications carry observable changes only.
func (s *Views) publishSourceView(view *sourceView) {
	if s.Events == nil || view.ctx.Err() != nil {
		return
	}
	snapshot, err := view.observeSnapshot(view.ctx)
	if err != nil {
		return
	}
	publication, err := sourceViewPublication(snapshot)
	if err != nil {
		return
	}
	view.mu.Lock()
	unchanged := publication == view.published
	if !unchanged {
		view.published = publication
	}
	view.mu.Unlock()
	if unchanged {
		return
	}
	event := wire.SourceViewEvent{ViewID: view.id}
	if tree := snapshot.Tree; tree != nil {
		event.Kind, event.IntentRevision, event.ProjectionRevision = wire.SourceViewKindTree, tree.IntentRevision, tree.ProjectionRevision
		event.Terminal = tree.State == wire.SourceViewStateFailed
	} else {
		comparison := snapshot.Comparison
		event.Kind, event.IntentRevision, event.ProjectionRevision = wire.SourceViewKindComparison, comparison.IntentRevision, comparison.ProjectionRevision
		event.Terminal = comparison.State == wire.SourceViewStateReady || comparison.State == wire.SourceViewStateFailed
	}
	_ = s.Events.Publish(view.ctx, wire.EventTopicSourceView, events.PublishKey{Project: view.scope.Project, Facet: view.id}, event)
}

//nolint:contextcheck,nolintlint // Invalidation delivery survives the request and view cancellation.
func (s *Views) publishSourceViewInvalidated(view *sourceView) {
	if s.Events == nil {
		return
	}
	view.intentMu.RLock()
	view.mu.Lock()
	kind := wire.SourceViewKindComparison
	if view.navigation.tree != nil {
		kind = wire.SourceViewKindTree
	}
	event := wire.SourceViewEvent{ViewID: view.id, Kind: kind, IntentRevision: view.commands.Revision(), ProjectionRevision: view.projectionRevision, Terminal: true, Invalidated: true}
	view.mu.Unlock()
	view.intentMu.RUnlock()
	_ = s.Events.Publish(s.background.Context(), wire.EventTopicSourceView, events.PublishKey{Project: view.scope.Project, Facet: view.id}, event)
}

const sourceStorageFullMessage = "There is not enough disk space to prepare the source view. Free disk space or clear unused caches in Settings, then retry."
const sourceViewCapacityMessage = "Source presentation capacity is busy. Close an unused view and try again."
const sourceConfinementUnavailableMessage = "This presentation requires process confinement, which is not available on this host right now."

func sourcePreparationFailure(responses *httpio.Responder, err error, message string) *wire.SourceViewFailure {
	code := wire.SourceViewFailureCodePreparationFailed
	var failure *comparisonFailure
	var refused *refusedComparison
	switch {
	case errors.Is(err, confine.ErrNotConfined):
		code, message = wire.SourceViewFailureCodeConfinementUnavailable, sourceConfinementUnavailableMessage
	case pagedview.StorageFull(err):
		code, message = wire.SourceViewFailureCodeResourceLimit, sourceStorageFullMessage
	case errors.Is(err, pagedview.ErrBudget):
		code, message = wire.SourceViewFailureCodeResourceLimit, sourceViewCapacityMessage
	case errors.Is(err, pagedview.ErrExpired):
		code, message = wire.SourceViewFailureCodeExpired, "The retained source presentation expired. Reopen it to continue."
	case errors.Is(err, store.ErrSessionNotFound):
		code, message = wire.SourceViewFailureCodeUnavailable, "This chat no longer exists."
	case errors.Is(err, sourcetree.ErrUnknownRoot):
		code, message = wire.SourceViewFailureCodeUnavailable, "That folder is not attached to this project."
	case errors.As(err, &refused):
		code, message = wire.SourceViewFailureCodeUnavailable, responses.Explain(refused.refused)
	case errors.As(err, &failure):
		code, message = wire.SourceViewFailureCodeUnavailable, failure.message
	}
	return &wire.SourceViewFailure{Code: code, Message: message}
}
