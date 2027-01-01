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
	sessiontree "github.com/lycaon/lycaon/internal/session/tree"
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
	label := dto.Label
	if dto.WorkspaceKey != "" {
		label = scratchLabel // Its row stands below the worker's name.
	}
	return sourcetree.Root{Root: root, Label: label, Unavailable: !dto.Available, Worker: dto.WorkspaceKey}
}

type chatLocationProjection struct {
	details []wire.SourceChatLocation
	roots   []sourcetree.Root
}

// chatLocations lists the chat's places outside the project. A worker's scratch
// belongs to that worker's row, which workerRows names by worker session.
func (s *Trees) chatLocations(ctx context.Context, scope pagedview.Scope, p *project.Project, chatID string, workerRows map[string]string) (chatLocationProjection, error) {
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
	s.Views.Workspace.placeScratch(ctx, chatID, chatID)
	for worker := range workerRows {
		s.Views.Workspace.placeScratch(ctx, chatID, worker)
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
		if s.Views.Workspace.isProgramTempPath(ctx, dto.Path) {
			continue
		}
		owner, scratch := s.Views.Workspace.labelScratch(ctx, chatID, &dto)
		if scratch && owner != chatID {
			row, shown := workerRows[owner]
			if !shown {
				continue
			}
			dto.WorkspaceKey = row
		}
		if !scratch && s.LocationAccess != nil && dto.Available {
			dto.Access = s.LocationAccess(chatID, p.ID, dto.Path, location.Kind == sourceledger.ChatLocationFile)
		}
		root := chatLocationRoot(dto, location.AnchorIdentity)
		if scratch {
			root.Hide = enginepaths.ProgramTempDirName
		}
		if scratch && owner == chatID {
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

// placeScratch lists the scratch of the chat or one of its workers once it
// holds a file of its own. The folder is a host fact, so listing it does not
// wait for a recorded change.
func (s *Workspace) placeScratch(ctx context.Context, chatID, sessionID string) {
	if s == nil || s.ScratchFolders == nil || s.SourceLedger == nil {
		return
	}
	dirs, err := s.ScratchFolders.DirectoriesFor(ctx, sessionID)
	if err != nil || !holdsMoreThanProgramTemp(dirs.Scratch) {
		return
	}
	if err := s.SourceLedger.PlaceChatFolder(ctx, chatID, dirs.Scratch); err != nil {
		slog.WarnContext(ctx, "Scratch folder could not be listed", "session_id", sessionID, "error", err)
	}
}

func holdsMoreThanProgramTemp(dir string) bool {
	folder, err := os.Open(dir) // #nosec G304 -- The host names its own session folder.
	if err != nil {
		return false
	}
	defer func() { _ = folder.Close() }()
	names, _ := folder.Readdirnames(2)
	return slices.ContainsFunc(names, func(name string) bool { return name != enginepaths.ProgramTempDirName })
}

// isProgramTempPath reports whether abs is a session's program temp dir or inside it.
func (s *Workspace) isProgramTempPath(ctx context.Context, abs string) bool {
	if s == nil {
		return false
	}
	folder, _, ok := s.ScratchFolders.OwnerForPath(ctx, abs)
	return ok && confine.PathAtOrUnder(abs, enginepaths.ProgramTempUnder(folder))
}

const scratchLabel = "@scratch"

// labelScratch names a chat's own scratch location "@scratch" and a worker's
// by the worker's title, and reports the session's own write access there. It
// returns the session whose scratch the location is.
func (s *Workspace) labelScratch(ctx context.Context, chatID string, dto *wire.SourceChatLocation) (string, bool) {
	if s == nil {
		return "", false
	}
	folder, owner, ok := s.ScratchFolders.OwnerForPath(ctx, dto.Path)
	if !ok || !confine.PathEqual(folder, dto.Path) {
		return "", false
	}
	label := scratchLabel
	if owner != chatID {
		session, err := s.SessionQueries.Get(ctx, owner)
		if err != nil || sessiontree.Root(session) != chatID {
			return "", false
		}
		worker := "worker"
		if strings.TrimSpace(session.Title) != "" {
			worker = strings.TrimSpace(session.Title)
		}
		label = scratchLabel + " (" + worker + ")"
	}
	dto.Label = label
	dto.Access = &wire.SourceLocationAccess{Path: dto.Path, Mode: "write", Tree: true, Scope: "chat"}
	return owner, true
}

// ownsScratch reports whether abs lies in the scratch of chat or one of its workers.
func (s *Workspace) ownsScratch(ctx context.Context, chatID, abs string) bool {
	_, owner, ok := s.ScratchFolders.OwnerForPath(ctx, abs)
	if !ok {
		return false
	}
	if owner == chatID {
		return true
	}
	if s.SessionQueries == nil {
		return false
	}
	session, err := s.SessionQueries.Get(ctx, owner)
	return err == nil && sessiontree.Root(session) == chatID
}

// ownsSessionArea reports whether abs lies in the scratch or session-output of chat or one of its workers.
func (s *Workspace) ownsSessionArea(ctx context.Context, chatID, abs string) bool {
	if s.ownsScratch(ctx, chatID, abs) {
		return true
	}
	_, owner, ok := s.ScratchFolders.OutputOwnerForPath(ctx, abs)
	if !ok {
		return false
	}
	if owner == chatID {
		return true
	}
	if s.SessionQueries == nil {
		return false
	}
	session, err := s.SessionQueries.Get(ctx, owner)
	return err == nil && sessiontree.Root(session) == chatID
}

// isOutsideProgramTempPath reports whether abs lies inside a session's program temp dir.
func (s *Workspace) isOutsideProgramTempPath(ctx context.Context, abs string) bool {
	if s.isProgramTempPath(ctx, abs) {
		return true
	}
	scratch, _, ok := confine.SessionScratchOwner(abs)
	return ok && confine.PathAtOrUnder(fspath.CanonicalPath(abs), enginepaths.ProgramTempUnder(scratch))
}

// admitOutsideNavigationLocation enforces the shared visible-location admission
// rules for both file-ID-bound and location-only outside navigation references.
// When locationID is non-empty, resolution is bound strictly to that stable
// location identity so replacing a location at the same path refuses access.
func (s *Workspace) admitOutsideNavigationLocation(ctx context.Context, p *project.Project, sessionID, rel, locationID string) (sourceledger.ChatLocation, bool) {
	if s == nil || s.SourceLedger == nil || p == nil || p.Outside.ID == "" || strings.TrimSpace(sessionID) == "" {
		return sourceledger.ChatLocation{}, false
	}
	if !filepath.IsLocal(rel) || rel == "." || filepath.Clean(rel) != rel {
		return sourceledger.ChatLocation{}, false
	}
	abs := projectroot.OutsideAbs(rel)
	if pathInsideAttached(p, abs) || s.isOutsideProgramTempPath(ctx, abs) {
		return sourceledger.ChatLocation{}, false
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
	if err != nil || !found || location.Hidden || location.AnchorIdentity == "" || !location.Available() || !location.Covers(rel) {
		return sourceledger.ChatLocation{}, false
	}
	if pathInsideAttached(p, location.Directory()) {
		return sourceledger.ChatLocation{}, false
	}
	canonicalAbs := fspath.CanonicalPath(abs)
	if confine.CurrentControlPlane().Contains(canonicalAbs) && !s.ownsSessionArea(ctx, location.SessionID, abs) {
		return sourceledger.ChatLocation{}, false
	}
	if location.Kind != sourceledger.ChatLocationFile && confine.ClassifyBlockedWrite(abs).Kind != confine.WriteSubjectOrdinary {
		return sourceledger.ChatLocation{}, false
	}
	return location, true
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
