package sourceapi

import (
	"context"
	"errors"
	"fmt"

	"github.com/lycaon/lycaon/internal/api/secretview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// ResolveNavigationPaths opens the destinations of refs. A reference that could
// not be checked keeps its state, and the error names it.
func (s *Workspace) ResolveNavigationPaths(ctx context.Context, p *project.Project, branch sourcebranch.ID, sessionID string, refs []wire.NavigationReference) ([]wire.NavigationReference, error) {
	return s.resolveNavigationPaths(ctx, p, branch, sessionID, refs, true)
}

// ResolveNavigationPathsForVisibility re-verifies live admission and entry kind
// without reading or importing file contents into the ledger.
func (s *Workspace) ResolveNavigationPathsForVisibility(ctx context.Context, p *project.Project, branch sourcebranch.ID, sessionID string, refs []wire.NavigationReference) ([]wire.NavigationReference, error) {
	return s.resolveNavigationPaths(ctx, p, branch, sessionID, refs, false)
}

func (s *Workspace) resolveNavigationPaths(ctx context.Context, p *project.Project, branch sourcebranch.ID, sessionID string, refs []wire.NavigationReference, trackOnOpen bool) ([]wire.NavigationReference, error) {
	out := append(make([]wire.NavigationReference, 0, len(refs)), refs...)
	var unread []error
	for i, ref := range refs {
		resolved, err := s.resolveNavigationPath(ctx, p, branch, sessionID, ref, trackOnOpen)
		if ended := ctx.Err(); ended != nil {
			return out, errors.Join(append(unread, ended)...)
		}
		if err != nil {
			unread = append(unread, fmt.Errorf("check navigation reference %s: %w", ref.ID, err))
			continue
		}
		out[i] = resolved
	}
	return out, errors.Join(unread...)
}

func (s *Workspace) resolveNavigationPath(ctx context.Context, p *project.Project, branch sourcebranch.ID, sessionID string, ref wire.NavigationReference, trackOnOpen bool) (wire.NavigationReference, error) {
	ref.Deleted = false
	var file sourceledger.BranchHead
	if ref.FileID != "" {
		ref.Status = wire.NavigationUnavailable
		if s.SourceLedger == nil || p == nil || ref.ProjectID != p.ID || branch.IsWorker() {
			return ref, nil
		}
		head, err := s.SourceLedger.History.ResolveHeadByFile(ctx, p.ID, sourcebranch.Trunk, ref.FileID)
		if errors.Is(err, sourceledger.ErrHistoryNotFound) {
			return ref, nil
		}
		if err != nil {
			return ref, err
		}
		file = head
		ref.RootID, ref.Path = file.RootID, file.Path
	}
	scoped := p
	if p != nil && p.Outside.ID != "" && ref.RootID == p.Outside.ID {
		if ref.FileID == "" {
			return s.resolveOutsideLocationNavigation(ctx, p, sessionID, ref, trackOnOpen)
		}
		binding, admitted, err := s.admitHeldOutsideFile(ctx, p, sessionID, &ref)
		if err != nil {
			return ref, err
		}
		if !admitted {
			ref.Status = wire.NavigationUnavailable
			return ref, nil
		}
		scoped = project.WithOutsideRead(p, binding)
		opened, err := projectsource.OpenOutsideSourceFile(ref.Path, binding)
		if err == nil {
			_ = opened.Close()
			ref.Status, ref.EntryKind = wire.NavigationResolved, wire.NavigationEntryKindFile
		} else if ref.Status, err = project.NavigationRefusal(err); err != nil {
			return ref, err
		}
	} else {
		exact, err := project.ResolveNavigation(ctx, p, ref)
		if err != nil {
			return ref, err
		}
		ref = exact
	}
	if ref.Status == wire.NavigationResolved && file.FileID != "" && (file.State == wire.SourceVersionStateAbsent || ref.RootID != file.RootID || ref.Path != file.Path) {
		ref.Status = wire.NavigationUnavailable
	}
	if ref.Status != wire.NavigationMissing || s.SourceLedger == nil {
		return ref, nil
	}
	return s.resolveDeletedNavigation(ctx, scoped, branch, ref)
}

// admitHeldOutsideFile binds a recorded outside file to the location that shows it.
func (s *Workspace) admitHeldOutsideFile(ctx context.Context, p *project.Project, sessionID string, ref *wire.NavigationReference) (projectroot.OutsideBinding, bool, error) {
	heldRoot, heldPath, err := s.SourceLedger.HeldFileAddress(ctx, p.ID, ref.FileID)
	if errors.Is(err, sourceledger.ErrHistoryNotFound) {
		return projectroot.OutsideBinding{}, false, nil
	}
	if err != nil {
		return projectroot.OutsideBinding{}, false, err
	}
	if heldRoot != p.Outside.ID || heldPath != ref.Path {
		return projectroot.OutsideBinding{}, false, nil
	}
	location, admitted, err := s.admitOutsideNavigationLocation(ctx, p, sessionID, ref.Path, ref.LocationID)
	if err != nil || !admitted {
		return projectroot.OutsideBinding{}, false, err
	}
	ref.LocationID = location.ID
	return projectroot.OutsideBinding{Directory: location.Directory(), Identity: location.AnchorIdentity}, true, nil
}

// resolveDeletedNavigation finds the recorded deletion of a missing destination.
func (s *Workspace) resolveDeletedNavigation(ctx context.Context, p *project.Project, branch sourcebranch.ID, ref wire.NavigationReference) (wire.NavigationReference, error) {
	rel, err := projectsource.ResolveAbsentSourcePath(p, ref.RootID, ref.Path)
	if err != nil {
		if _, err := project.NavigationRefusal(err); err != nil {
			return ref, err
		}
		ref.Status = wire.NavigationUnavailable
		return ref, nil
	}
	deleted, err := s.SourceLedger.History.ResolveDeletedPath(ctx, p.ID, branch, ref.RootID, rel)
	if errors.Is(err, sourceledger.ErrHistoryNotFound) {
		return ref, nil
	}
	if err != nil {
		return ref, err
	}
	if ref.FileID != "" && ref.FileID != deleted.FileID {
		ref.Status = wire.NavigationUnavailable
		return ref, nil
	}
	ref.Status, ref.EntryKind, ref.Deleted = wire.NavigationResolved, wire.NavigationEntryKindFile, true
	return ref, nil
}

func (s *Workspace) resolveOutsideLocationNavigation(ctx context.Context, p *project.Project, sessionID string, ref wire.NavigationReference, trackOnOpen bool) (wire.NavigationReference, error) {
	// An explicit authored link that had no covering location at parse time stays
	// unavailable and must never acquire an unrelated later location.
	if ref.Status == wire.NavigationUnavailable && ref.LocationID == "" {
		return ref, nil
	}
	location, admitted, err := s.admitOutsideNavigationLocation(ctx, p, sessionID, ref.Path, ref.LocationID)
	if err != nil {
		return ref, err
	}
	if !admitted {
		ref.Status = wire.NavigationUnavailable
		return ref, nil
	}
	ref.LocationID = location.ID
	binding := projectroot.OutsideBinding{Directory: location.Directory(), Identity: location.AnchorIdentity}
	entry, err := projectsource.OpenCanonicalOutsideEntry(ref.Path, binding, location.Kind != sourceledger.ChatLocationFile)
	if err != nil {
		ref.Status, err = project.NavigationRefusal(err)
		return ref, err
	}
	if entry.IsDir {
		ref.Status, ref.EntryKind = wire.NavigationResolved, wire.NavigationEntryKindFolder
		return ref, nil
	}
	defer func() { _ = entry.File.Close() }()
	info, err := entry.File.Stat()
	if err != nil {
		return ref, err
	}
	if !info.Mode().IsRegular() || s.isOutsideProgramTempPath(ctx, entry.File.Name()) {
		ref.Status = wire.NavigationUnavailable
		return ref, nil
	}
	if trackOnOpen {
		observed, err := observeOutsideFile(ctx, entry.File)
		if err != nil {
			return ref, err
		}
		observed.ProjectID, observed.RootID, observed.Path = p.ID, p.Outside.ID, ref.Path
		tracked, err := s.SourceLedger.TrackChatLocationFile(ctx, observed, location)
		if errors.Is(err, sourceledger.ErrHistoryNotFound) {
			ref.Status = wire.NavigationUnavailable
			return ref, nil
		}
		if err != nil {
			return ref, err
		}
		ref.FileID = tracked.FileID
	}
	ref.Status, ref.EntryKind = wire.NavigationResolved, wire.NavigationEntryKindFile
	return ref, nil
}

// readDeletedSource serves retained content only while the exact address is absent.
func (s *Workspace) readDeletedSource(ctx context.Context, p *project.Project, req projectsource.SourceReadRequest, scope sourceViewerWorkspace, fileID string) (*wire.ProjectSourceReadResponse, error) {
	path, err := projectsource.ResolveAbsentSourcePath(p, req.RootID, req.Path)
	if err != nil {
		return nil, err
	}
	deleted, err := s.SourceLedger.History.ResolveDeletedPath(ctx, p.ID, scope.branch, req.RootID, path)
	if errors.Is(err, sourceledger.ErrHistoryNotFound) {
		return nil, projectsource.ErrSourceNotFound
	}
	if err != nil {
		return nil, err
	}
	if fileID != "" && deleted.FileID != fileID {
		return nil, projectsource.ErrSourceNotFound
	}
	previous, err := s.SourceLedger.History.DeletedPathContent(ctx, p.ID, deleted)
	if err != nil {
		return nil, err
	}
	currentPath, err := projectsource.ResolveAbsentSourcePath(p, req.RootID, req.Path)
	if err != nil {
		return nil, err
	}
	if currentPath != path {
		return nil, projectsource.ErrSourceNotFound
	}
	side := mapSourceComparisonSide(previous)
	if side.Availability == wire.SourceContentAvailabilityAvailable {
		if screenCtx, _, err := secretview.ProjectContext(s.ManagedSecrets, ctx, p.ID); err == nil {
			side.SecretScreen = secretview.ScreenText(s.SecretSpans, screenCtx, side.Content)
		}
	}
	var source *wire.VersionComparisonSource
	if previous.VersionID != "" {
		source = &wire.VersionComparisonSource{Kind: "version", VersionID: deleted.VersionID}
	}
	return &wire.ProjectSourceReadResponse{
		FileID: deleted.FileID, VersionID: deleted.VersionID, RootID: req.RootID, Path: path,
		WorkspaceID: scope.id, WorkspaceKind: scope.kind,
		Deleted: &wire.SourceDeletedFile{DeletedAt: deleted.DeletedTS, Previous: *readerEndpoint(side), Source: source},
	}, nil
}
