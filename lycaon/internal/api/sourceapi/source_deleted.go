package sourceapi

import (
	"context"
	"errors"

	"github.com/lycaon/lycaon/internal/api/secretview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func (s *Workspace) ResolveNavigationPaths(ctx context.Context, p *project.Project, branch sourcebranch.ID, sessionID string, refs []wire.NavigationReference) []wire.NavigationReference {
	return s.resolveNavigationPaths(ctx, p, branch, sessionID, refs, true)
}

// ResolveNavigationPathsForVisibility re-verifies live admission and entry kind
// without reading or importing file contents into the ledger.
func (s *Workspace) ResolveNavigationPathsForVisibility(ctx context.Context, p *project.Project, branch sourcebranch.ID, sessionID string, refs []wire.NavigationReference) []wire.NavigationReference {
	return s.resolveNavigationPaths(ctx, p, branch, sessionID, refs, false)
}

func (s *Workspace) resolveNavigationPaths(ctx context.Context, p *project.Project, branch sourcebranch.ID, sessionID string, refs []wire.NavigationReference, trackOnOpen bool) []wire.NavigationReference {
	out := make([]wire.NavigationReference, 0, len(refs))
	for _, ref := range refs {
		out = append(out, s.resolveNavigationPath(ctx, p, branch, sessionID, ref, trackOnOpen))
	}
	return out
}

func (s *Workspace) resolveNavigationPath(ctx context.Context, p *project.Project, branch sourcebranch.ID, sessionID string, ref wire.NavigationReference, trackOnOpen bool) wire.NavigationReference {
	ref.Deleted = false
	var file sourceledger.BranchHead
	if ref.FileID != "" {
		ref.Status = wire.NavigationUnavailable
		if s.SourceLedger == nil || p == nil || ref.ProjectID != p.ID || branch.IsWorker() {
			return ref
		}
		head, err := s.SourceLedger.History.ResolveHeadByFile(ctx, p.ID, sourcebranch.Trunk, ref.FileID)
		if err != nil {
			return ref
		}
		file = head
		ref.RootID, ref.Path = file.RootID, file.Path
	}
	scoped := p
	if p != nil && p.Outside.ID != "" && ref.RootID == p.Outside.ID {
		if ref.FileID == "" {
			return s.resolveOutsideLocationNavigation(ctx, p, sessionID, ref, trackOnOpen)
		}
		heldRoot, heldPath, err := s.SourceLedger.HeldFileAddress(ctx, p.ID, ref.FileID)
		if err != nil || heldRoot != p.Outside.ID || heldPath != ref.Path {
			ref.Status = wire.NavigationUnavailable
			return ref
		}
		location, admitted := s.admitOutsideNavigationLocation(ctx, p, sessionID, ref.Path, ref.LocationID)
		if !admitted {
			ref.Status = wire.NavigationUnavailable
			return ref
		}
		ref.LocationID = location.ID
		binding := projectroot.OutsideBinding{Directory: location.Directory(), Identity: location.AnchorIdentity}
		scoped = project.WithOutsideRead(p, binding)
		opened, err := projectsource.OpenOutsideSourceFile(ref.Path, binding)
		switch {
		case err == nil:
			_ = opened.Close()
			ref.Status, ref.EntryKind = wire.NavigationResolved, wire.NavigationEntryKindFile
		case errors.Is(err, projectsource.ErrSourceNotFound):
			ref.Status = wire.NavigationMissing
		default:
			ref.Status = wire.NavigationUnavailable
		}
	} else {
		ref = project.ResolveNavigation(ctx, p, []wire.NavigationReference{ref})[0]
	}
	if ref.Status == wire.NavigationResolved && file.FileID != "" && (file.State == wire.SourceVersionStateAbsent || ref.RootID != file.RootID || ref.Path != file.Path) {
		ref.Status = wire.NavigationUnavailable
	}
	if ref.Status != wire.NavigationMissing || s.SourceLedger == nil {
		return ref
	}
	rel, err := projectsource.ResolveAbsentSourcePath(scoped, ref.RootID, ref.Path)
	if err != nil {
		ref.Status = wire.NavigationUnavailable
		return ref
	}
	deleted, err := s.SourceLedger.History.ResolveDeletedPath(ctx, p.ID, branch, ref.RootID, rel)
	switch {
	case err == nil && (ref.FileID == "" || ref.FileID == deleted.FileID):
		ref.Status, ref.EntryKind, ref.Deleted = wire.NavigationResolved, wire.NavigationEntryKindFile, true
	case !errors.Is(err, sourceledger.ErrHistoryNotFound):
		ref.Status = wire.NavigationUnavailable
	}
	return ref
}

func (s *Workspace) resolveOutsideLocationNavigation(ctx context.Context, p *project.Project, sessionID string, ref wire.NavigationReference, trackOnOpen bool) wire.NavigationReference {
	// An explicit authored link that had no covering location at parse time stays
	// unavailable and must never acquire an unrelated later location.
	if ref.Status == wire.NavigationUnavailable && ref.LocationID == "" {
		return ref
	}
	location, admitted := s.admitOutsideNavigationLocation(ctx, p, sessionID, ref.Path, ref.LocationID)
	if !admitted {
		ref.Status = wire.NavigationUnavailable
		return ref
	}
	ref.LocationID = location.ID
	binding := projectroot.OutsideBinding{Directory: location.Directory(), Identity: location.AnchorIdentity}
	allowDir := location.Kind != sourceledger.ChatLocationFile
	entry, err := projectsource.OpenCanonicalOutsideEntry(ref.Path, binding, allowDir)
	switch {
	case err == nil && entry.IsDir:
		ref.Status = wire.NavigationResolved
		ref.EntryKind = wire.NavigationEntryKindFolder
		return ref
	case err == nil && entry.File != nil:
		defer func() { _ = entry.File.Close() }()
		if s.isOutsideProgramTempPath(ctx, entry.File.Name()) {
			ref.Status = wire.NavigationUnavailable
			return ref
		}
		if !trackOnOpen {
			info, statErr := entry.File.Stat()
			if statErr != nil || !info.Mode().IsRegular() {
				ref.Status = wire.NavigationUnavailable
				return ref
			}
			ref.Status = wire.NavigationResolved
			ref.EntryKind = wire.NavigationEntryKindFile
			return ref
		}
		observed, obsErr := observeOutsideFile(entry.File)
		if obsErr != nil {
			ref.Status = wire.NavigationUnavailable
			return ref
		}
		observed.ProjectID, observed.RootID, observed.Path = p.ID, p.Outside.ID, ref.Path
		tracked, trackErr := s.SourceLedger.TrackChatLocationFile(ctx, observed, location)
		if trackErr != nil {
			ref.Status = wire.NavigationUnavailable
			return ref
		}
		ref.FileID = tracked.FileID
		ref.Status = wire.NavigationResolved
		ref.EntryKind = wire.NavigationEntryKindFile
		return ref
	case errors.Is(err, projectsource.ErrSourceNotFound):
		ref.Status = wire.NavigationMissing
		return ref
	default:
		ref.Status = wire.NavigationUnavailable
		return ref
	}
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
