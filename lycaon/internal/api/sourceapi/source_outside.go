package sourceapi

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcefeed"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourcetree"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func chatLocationDTO(p *project.Project, location sourceledger.ChatLocation) wire.SourceChatLocation {
	host := projectroot.OutsideAbs(location.Anchor)
	label := filepath.Base(host)
	if location.Kind == sourceledger.ChatLocationFile {
		label = filepath.Base(filepath.Dir(host))
	}
	return wire.SourceChatLocation{
		ID: location.ID, SessionID: location.SessionID, RootID: p.Outside.ID, Anchor: location.Anchor,
		Path: host, Kind: string(location.Kind), Label: label, Hidden: location.Hidden, Available: location.Available(),
	}
}

// Exact-file locations show one entry from their directory.
func chatLocationRoot(dto wire.SourceChatLocation, identity string) sourcetree.Root {
	if identity == "" {
		identity = "-"
	}
	root := sourcecatalog.Root{ID: dto.ID, Path: dto.Path, OnDemand: true, DirectoryIdentity: identity}
	if dto.Kind == string(sourceledger.ChatLocationFile) {
		root.Path, root.Only = filepath.Dir(dto.Path), filepath.Base(dto.Path)
	}
	return sourcetree.Root{Root: root, Label: dto.Label, Unavailable: !dto.Available}
}

type chatLocationProjection struct {
	details []wire.SourceChatLocation
	roots   []sourcetree.Root
}

func (s *Trees) chatLocations(ctx context.Context, scope pagedview.Scope, p *project.Project, chatID string) (chatLocationProjection, error) {
	if chatID == "" {
		return chatLocationProjection{}, nil
	}
	if _, err := uuid.Parse(chatID); err != nil {
		return chatLocationProjection{}, rejectedSourceIntent("chat_id must be a UUID.")
	}
	chat, err := s.Views.SessionQueries.Get(ctx, chatID)
	if err != nil {
		return chatLocationProjection{}, err
	}
	if chat.ProjectID != scope.Project || chat.OwnerPersonID != scope.Person || chat.ParentSessionID != "" {
		return chatLocationProjection{}, store.ErrSessionNotFound
	}
	if s.SourceLedger == nil || p.Outside.ID == "" {
		return chatLocationProjection{}, nil
	}
	locations, err := s.SourceLedger.ChatLocations(ctx, chatID)
	if err != nil {
		return chatLocationProjection{}, err
	}
	var out chatLocationProjection
	scratchCount := 0
	for _, location := range locations {
		if location.Hidden || pathInsideAttached(p, projectroot.OutsideAbs(location.Anchor)) {
			continue
		}
		dto := chatLocationDTO(p, location)
		if s.Views.Workspace.isProgramTempPath(dto.Path) {
			continue
		}
		// A location whose owner cannot be read keeps its folder name and hides
		// its program temp; the other locations do not depend on it.
		scratch, unread := s.Views.Workspace.labelScratch(ctx, chatID, &dto)
		if unread != nil {
			slog.WarnContext(ctx, "Scratch location was not named", "path", dto.Path, "error", unread)
		}
		if !scratch && unread == nil && s.LocationAccess != nil && dto.Available {
			dto.Access = s.LocationAccess(chatID, p.ID, dto.Path, location.Kind == sourceledger.ChatLocationFile)
		}
		root := chatLocationRoot(dto, location.AnchorIdentity)
		if scratch || unread != nil {
			root.Hide = enginepaths.ProgramTempDirName
		}
		if scratch {
			out.details = slices.Insert(out.details, scratchCount, dto)
			out.roots = slices.Insert(out.roots, scratchCount, root)
			scratchCount++
			continue
		}
		out.details = append(out.details, dto)
		out.roots = append(out.roots, root)
	}
	return out, nil
}

// isProgramTempPath reports whether abs is a session's program temp dir or inside it.
func (s *Workspace) isProgramTempPath(abs string) bool {
	if s == nil {
		return false
	}
	folder, _, ok := s.ScratchFolders.FolderForPath(abs)
	return ok && confine.PathAtOrUnder(abs, enginepaths.ProgramTempUnder(folder))
}

// labelScratch names a chat's own scratch location "@scratch" and a worker's
// by the worker's title, and reports the session's own write access there.
func (s *Workspace) labelScratch(ctx context.Context, chatID string, dto *wire.SourceChatLocation) (bool, error) {
	if s == nil {
		return false, nil
	}
	folder, owner, ok, err := s.ScratchFolders.OwnerForPath(ctx, dto.Path)
	if err != nil || !ok || !confine.PathEqual(folder, dto.Path) {
		return false, err
	}
	label := "@scratch"
	if owner != chatID {
		session, err := s.SessionQueries.Get(ctx, owner)
		if errors.Is(err, store.ErrSessionNotFound) {
			return false, nil
		}
		if err != nil || session.ParentSessionID != chatID {
			return false, err
		}
		worker := "worker"
		if strings.TrimSpace(session.Title) != "" {
			worker = strings.TrimSpace(session.Title)
		}
		label = "@scratch (" + worker + ")"
	}
	dto.Label = label
	dto.Access = &wire.SourceLocationAccess{Path: dto.Path, Mode: "write", Tree: true, Scope: "chat"}
	return true, nil
}

// ownsScratch reports whether abs lies in the scratch of chat or one of its workers.
func (s *Workspace) ownsScratch(ctx context.Context, chatID, abs string) (bool, error) {
	_, owner, ok, err := s.ScratchFolders.OwnerForPath(ctx, abs)
	if err != nil || !ok {
		return false, err
	}
	return s.chatHasSession(ctx, chatID, owner)
}

// ownsSessionArea reports whether abs lies in the scratch or session-output of chat or one of its workers.
func (s *Workspace) ownsSessionArea(ctx context.Context, chatID, abs string) (bool, error) {
	if owned, err := s.ownsScratch(ctx, chatID, abs); err != nil || owned {
		return owned, err
	}
	_, owner, ok, err := s.ScratchFolders.OutputOwnerForPath(ctx, abs)
	if err != nil || !ok {
		return false, err
	}
	return s.chatHasSession(ctx, chatID, owner)
}

// chatHasSession reports whether sessionID is chat itself or one of its workers.
func (s *Workspace) chatHasSession(ctx context.Context, chatID, sessionID string) (bool, error) {
	if sessionID == chatID {
		return true, nil
	}
	if s.SessionQueries == nil {
		return false, nil
	}
	session, err := s.SessionQueries.Get(ctx, sessionID)
	if errors.Is(err, store.ErrSessionNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return session.ParentSessionID == chatID, nil
}

// isOutsideProgramTempPath reports whether abs lies inside a session's program temp dir.
func (s *Workspace) isOutsideProgramTempPath(abs string) bool {
	if s.isProgramTempPath(abs) {
		return true
	}
	scratch, _, ok := confine.SessionScratchOwner(abs)
	return ok && confine.PathAtOrUnder(fspath.CanonicalPath(abs), enginepaths.ProgramTempUnder(scratch))
}

// admitOutsideNavigationLocation enforces the shared visible-location admission
// rules for both file-ID-bound and location-only outside navigation references.
// When locationID is non-empty, resolution is bound strictly to that stable
// location identity so replacing a location at the same path refuses access.
func (s *Workspace) admitOutsideNavigationLocation(ctx context.Context, p *project.Project, sessionID, rel, locationID string) (sourceledger.ChatLocation, bool, error) {
	if s == nil || s.SourceLedger == nil || p == nil || p.Outside.ID == "" || strings.TrimSpace(sessionID) == "" {
		return sourceledger.ChatLocation{}, false, nil
	}
	if !filepath.IsLocal(rel) || rel == "." || filepath.Clean(rel) != rel {
		return sourceledger.ChatLocation{}, false, nil
	}
	abs := projectroot.OutsideAbs(rel)
	if pathInsideAttached(p, abs) || s.isOutsideProgramTempPath(abs) {
		return sourceledger.ChatLocation{}, false, nil
	}
	var (
		location sourceledger.ChatLocation
		found    bool
		err      error
	)
	if strings.TrimSpace(locationID) != "" {
		location, err = s.SourceLedger.ChatLocationForSession(ctx, p.ID, sessionID, locationID)
		found = err == nil
	} else {
		location, found, err = s.SourceLedger.ChatLocationCovering(ctx, sessionID, rel)
	}
	if err != nil {
		if errors.Is(err, sourceledger.ErrHistoryNotFound) {
			err = nil
		}
		return sourceledger.ChatLocation{}, false, err
	}
	if !found || location.Hidden || location.AnchorIdentity == "" || !location.Available() || !location.Covers(rel) {
		return sourceledger.ChatLocation{}, false, nil
	}
	if pathInsideAttached(p, location.Directory()) {
		return sourceledger.ChatLocation{}, false, nil
	}
	canonicalAbs := fspath.CanonicalPath(abs)
	if confine.CurrentControlPlane().Contains(canonicalAbs) {
		if owned, err := s.ownsSessionArea(ctx, location.SessionID, abs); err != nil || !owned {
			return sourceledger.ChatLocation{}, false, err
		}
	}
	if location.Kind != sourceledger.ChatLocationFile && confine.ClassifyBlockedWrite(abs).Kind != confine.WriteSubjectOrdinary {
		return sourceledger.ChatLocation{}, false, nil
	}
	return location, true, nil
}

func (n sourceReadNavigation) outsideLocations() []wire.SourceChatLocation {
	if n.outside == nil {
		return []wire.SourceChatLocation{}
	}
	return n.outside
}

// An outside write refreshes a directory only if the person opened it.
func (s *Trees) refreshChatLocations(view *sourceView, outsideRootID string, changed []sourcefeed.Address) {
	for _, location := range view.outsideLocations() {
		var dirs []string
		for _, address := range changed {
			if address.RootID != outsideRootID {
				continue
			}
			ledger := sourceledger.ChatLocation{Anchor: location.Anchor, Kind: sourceledger.ChatLocationKind(location.Kind)}
			if !ledger.Covers(address.Path) {
				continue
			}
			dir := path.Dir(ledger.Relative(address.Path))
			if location.Kind == string(sourceledger.ChatLocationFile) {
				dir = "."
			}
			dirs = append(dirs, dir)
		}
		view.navigation.tree.RefreshOnDemandDirectories(location.ID, dirs)
	}
}

func addAbsentLocationPath(locations []wire.SourceChatLocation, builder *sourcetree.ReviewBuilder, rel string) error {
	if _, err := os.Lstat(projectroot.OutsideAbs(rel)); !errors.Is(err, os.ErrNotExist) {
		return nil
	}
	for _, location := range locations {
		covering := sourceledger.ChatLocation{Anchor: location.Anchor, Kind: sourceledger.ChatLocationKind(location.Kind)}
		if !covering.Covers(rel) {
			continue
		}
		inside := covering.Relative(rel)
		if covering.Kind == sourceledger.ChatLocationFile {
			inside = path.Base(rel)
		}
		if err := builder.Add(sourcetree.Address{Root: location.ID, Path: inside}); err != nil {
			return err
		}
	}
	return nil
}
