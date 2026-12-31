package app

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	scanrecords "github.com/lycaon/lycaon/internal/scan/records"
	scantoolapi "github.com/lycaon/lycaon/internal/scan/toolapi"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/toolhost"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/sourceview"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/internal/workflow"
)

type workflowAccountingAdapter struct {
	inv *workflow.InventoryAccounting
}

func (a workflowAccountingAdapter) RunInventory(ctx context.Context, sessionID string, scope scanfindings.InventoryScope) (scanrecords.RunInventory, error) {
	inventory, settled, err := a.inv.RunInventory(ctx, sessionID, scope)
	if err != nil || !settled {
		return scanrecords.RunInventory{}, err
	}
	out := scanrecords.RunInventory{Revision: inventory.Revision}
	for _, scan := range inventory.Scans {
		out.ScanIDs = append(out.ScanIDs, scan.ID)
	}
	return out, nil
}

func (a workflowAccountingAdapter) PreviewAccounting(ctx context.Context, sessionID string, scope scanfindings.InventoryScope, selector scanfindings.SetAside, expectedRevision string) (scanrecords.AccountingPreview, error) {
	res, err := a.inv.PreviewAccounting(ctx, sessionID, scope, selector, expectedRevision)
	if err != nil {
		return scanrecords.AccountingPreview{}, err
	}
	rows := make([]scanrecords.AccountingRow, 0, len(res.Groups))
	for _, g := range res.Groups {
		rows = append(rows, scanrecords.AccountingRow{
			GroupID:        g.ID,
			Status:         g.Status,
			Selected:       g.Selected,
			Candidate:      g.Candidate,
			Locationless:   g.Locationless,
			MixedLocations: g.MixedLocations,
		})
	}
	return scanrecords.AccountingPreview{
		InventoryRevision: res.Revision,
		RevisionMoved:     res.RevisionMoved,
		WorkflowRevision:  strconv.FormatInt(res.WorkflowRevision, 10),
		ScopeComplete:     res.ScopeComplete,
		Withheld:          res.Withheld,
		IsSubtotal:        res.IsSubtotal,
		Rows:              rows,
		Scans:             res.Scans,
	}, nil
}

// scanRoots answers which project folder a scanned path is, and what a session
// or one of its calls may see of that folder's scans.
type scanRoots struct {
	projects *project.SQLRegistry
	sessions store.SessionRepository
	manager  *session.Host
	host     *toolhost.Runtime
}

// identity resolves the one project root at canonicalPath. Without a
// project it finds none when several projects share the path.
func (r scanRoots) identity(ctx context.Context, projectID, canonicalPath string) (scanbase.RequiredRoot, bool, error) {
	projects, err := r.projects.List(ctx)
	if err != nil {
		return scanbase.RequiredRoot{}, false, err
	}
	var matched []scanbase.RequiredRoot
	for _, p := range projects {
		if projectID != "" && p.ID != projectID {
			continue
		}
		for _, root := range p.Roots {
			if root.ID == "" || root.Kind == project.RootKindOutside || scanRootPath(root.Path) != canonicalPath {
				continue
			}
			matched = append(matched, scanbase.RequiredRoot{
				RootID:        root.ID,
				Incarnation:   root.Incarnation(),
				ProjectID:     p.ID,
				CanonicalPath: canonicalPath,
			})
		}
	}
	if len(matched) != 1 {
		return scanbase.RequiredRoot{}, false, nil
	}
	return matched[0], true, nil
}

func scanRootPath(path string) string {
	if canonical, err := scanbase.CanonicalPath(path); err == nil {
		return canonical
	}
	return path
}

// scope is what one invocation may read of a root's scans. epoch is the
// project root set the invocation's databases were opened with; after a later
// attach or detach it no longer names live roots, and the read gets nothing.
func (r scanRoots) scope(ctx context.Context, tctx tools.ToolContext, rootID, epoch string) (scanrecords.RootScope, bool) {
	projectID := strings.TrimSpace(tctx.Identity.ProjectID)
	if projectID == "" || strings.TrimSpace(rootID) == "" || r.projects == nil {
		return scanrecords.RootScope{}, false
	}
	p, err := r.projects.Get(ctx, projectID)
	if err != nil || p == nil || epoch != "" && epoch != strconv.Itoa(p.RootsGeneration) {
		return scanrecords.RootScope{}, false
	}
	attached := slices.IndexFunc(p.Roots, func(root project.Root) bool { return root.ID == rootID && root.Kind != project.RootKindOutside })
	bound := slices.IndexFunc(tctx.Source.Roots, func(ref projectroot.RootRef) bool { return ref.ID == rootID && !ref.Outside })
	if attached < 0 || bound < 0 {
		return scanrecords.RootScope{}, false
	}
	root := tctx.Source.Roots[bound]
	return scanrecords.RootScope{
		ProjectID:       projectID,
		RootID:          rootID,
		RootIncarnation: p.Roots[attached].Incarnation(),
		CanonicalPath:   scanRootPath(root.Path),
		Audience:        scanbase.SessionProofAudience(tctx.Identity.SessionID),
		Readable:        scanRootReadable(r.host, tctx, root),
		CurrentFile: func(ctx context.Context, path string) (string, string, error) {
			if !fs.ValidPath(path) {
				return "", "", fs.ErrInvalid
			}
			resolved, err := projectpaths.ResolveRead(ctx, r.host.Boundary, tctx, filepath.Join(root.Path, filepath.FromSlash(path)))
			if err != nil {
				return "", "", err
			}
			if resolved.External || resolved.Root.ID != root.ID || resolved.ScopeRel != path {
				return "", "", fs.ErrPermission
			}
			return readCurrentFile(ctx, tctx, resolved)
		},
	}, true
}

// scanRootReadable returns the profile's compiled path predicate together with
// its explicit profile restriction flag. The path predicate is always applied
// so unconditional rules (such as recovery paths and root bounds) still hold
// even when the profile declares no read globs.
func scanRootReadable(host *toolhost.Runtime, tctx tools.ToolContext, root projectroot.RootRef) scanrecords.Readable {
	return func(ctx context.Context) (scanfindings.PathScope, error) {
		scope, err := host.Boundary.CompileReadScope(ctx, root.Path, tctx.ProfileID())
		if err != nil {
			return scanfindings.PathScope{}, err
		}
		var readable func(string) bool
		if scope.Filter != nil {
			readable = func(rel string) bool { return scope.Filter(rel, false) }
		} else if scope.Restricted {
			readable = func(string) bool { return false }
		}
		return scanfindings.PathScope{Readable: readable, Restricted: scope.Restricted}, nil
	}
}

// folderScope says which folders of its project a session sees.
type folderScope struct{ parentSessionID, folderID string }

// sees reports whether the session may read the folder at all. A worker tied to
// a folder sees only that one, and nobody sees a protected folder.
func (s folderScope) sees(folder projectroot.RootRef) bool {
	tied := strings.TrimSpace(s.folderID)
	if s.parentSessionID != "" && tied != "" && folder.ID != tied {
		return false
	}
	return !folder.Outside && strings.TrimSpace(folder.ID) != "" && strings.TrimSpace(folder.Path) != "" && !confine.PathObservationRestricted(folder.Path)
}

// visible reports whether a session may read the folder rootID at all.
func (r scanRoots) visible(ctx context.Context, sessionID, rootID string) (bool, error) {
	sessionID = strings.TrimSpace(sessionID)
	rootID = strings.TrimSpace(rootID)
	if sessionID == "" || rootID == "" || r.sessions == nil || r.manager == nil || r.manager.Workspace == nil {
		return false, nil
	}
	sess, err := r.sessions.Get(ctx, sessionID)
	if errors.Is(err, store.ErrSessionNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	refs, err := r.manager.Workspace.Roots(ctx, sess)
	if err != nil {
		return false, err
	}
	folders := folderScope{parentSessionID: sess.ParentSessionID, folderID: sess.WorkspaceRootID}
	i := slices.IndexFunc(refs, func(ref projectroot.RootRef) bool { return ref.ID == rootID && folders.sees(ref) })
	if i < 0 {
		return false, nil
	}
	if r.host == nil || r.host.Boundary == nil {
		return true, nil
	}
	profile := "coordinator"
	if r.manager.Profiles != nil {
		resolved, err := r.manager.Profiles.PromptToolProfile(ctx, sess)
		if err != nil {
			return false, err
		}
		if strings.TrimSpace(resolved) != "" {
			profile = strings.TrimSpace(resolved)
		}
	}
	if _, err := r.host.Boundary.CompileReadScope(ctx, refs[i].Path, profile); err != nil {
		return false, err
	}
	return true, nil
}

// projectPaths lists the folders a project scans.
func (r scanRoots) projectPaths(ctx context.Context, projectID string) ([]string, error) {
	p, err := r.projects.Get(ctx, projectID)
	if err != nil || p == nil {
		return nil, err
	}
	out := make([]string, 0, len(p.Roots))
	for _, root := range p.Roots {
		if root.Kind != project.RootKindOutside && strings.TrimSpace(root.Path) != "" {
			out = append(out, root.Path)
		}
	}
	return out, nil
}

// sessionScope admits a session's own summary only while the session is still
// in the project its call names.
func (r scanRoots) sessionScope(ctx context.Context, tctx tools.ToolContext) (scanrecords.SessionSummaryScope, error) {
	identity := tctx.Identity
	scope := scanrecords.SessionSummaryScope{
		ProjectID: strings.TrimSpace(identity.ProjectID), SessionID: strings.TrimSpace(identity.SessionID),
	}
	if scope.ProjectID == "" || scope.SessionID == "" {
		return scope, nil
	}
	if r.sessions != nil {
		sess, err := r.sessions.Get(ctx, scope.SessionID)
		if errors.Is(err, store.ErrSessionNotFound) {
			return scope, nil
		}
		if err != nil {
			return scope, err
		}
		if sess.ProjectID != scope.ProjectID {
			return scope, nil
		}
	}
	if r.projects != nil {
		p, err := r.projects.Get(ctx, scope.ProjectID)
		if errors.Is(err, project.ErrNotFound) {
			return scope, nil
		}
		if err != nil {
			return scope, err
		}
		folders := callFolders(tctx)
		for _, root := range p.SourceRoots() {
			if !folders.sees(root) {
				continue
			}
			pathScope, err := scanRootReadable(r.host, tctx, root)(ctx)
			if err != nil {
				return scope, err
			}
			scope.Folders = append(scope.Folders, scanfindings.InventoryScope{
				RootPath:   scanRootPath(root.Path),
				Readable:   pathScope.Readable,
				Restricted: pathScope.Restricted,
			})
		}
	}
	scope.Authorized = true
	return scope, nil
}

func callFolders(tctx tools.ToolContext) folderScope {
	return folderScope{parentSessionID: tctx.Identity.ParentSessionID, folderID: tctx.Source.ActiveRootID}
}

// toolScope resolves the invocation's authorized folders and compiled path
// policies for scan tools from the same root and path authority as SQL record
// relations.
func (r scanRoots) toolScope(ctx context.Context, tctx tools.ToolContext) (scantoolapi.CallerScope, error) {
	scope := scantoolapi.CallerScope{
		Enforced:  true,
		ProjectID: strings.TrimSpace(tctx.Identity.ProjectID),
	}
	folders := callFolders(tctx)
	for _, ref := range tctx.Source.Roots {
		if !folders.sees(ref) {
			continue
		}
		rootScope, ok := r.scope(ctx, tctx, ref.ID, "")
		if !ok {
			continue
		}
		pathScope, err := rootScope.Readable(ctx)
		if err != nil {
			return scantoolapi.CallerScope{}, err
		}
		scope.Folders = append(scope.Folders, scantoolapi.AuthorizedFolder{
			RootID:        rootScope.RootID,
			Incarnation:   rootScope.RootIncarnation,
			CanonicalPath: rootScope.CanonicalPath,
			Inventory: scanfindings.InventoryScope{
				RootPath:   rootScope.CanonicalPath,
				Readable:   pathScope.Readable,
				Restricted: pathScope.Restricted,
			},
		})
	}
	return scope, nil
}

// unsavedDocumentReader reads one document's unsaved text without creating or
// reconciling the document.
type unsavedDocumentReader interface {
	UnsavedDocument(ctx context.Context, projectID string, branch sourcebranch.ID, rootID, path string) (tools.EditorDocumentText, bool, error)
}

var _ unsavedDocumentReader = editorDocumentsAdapter{}

// readCurrentFile answers a question about a file, so unlike sourceview.LoadText
// it writes nothing and stays in the snapshot of ctx's statement. Unsaved text
// comes before the file.
func readCurrentFile(ctx context.Context, tctx tools.ToolContext, resolved projectpaths.Resolved) (string, string, error) {
	if documents, address, ok := sourceview.DocumentsFor(tctx, resolved); ok {
		reader, ok := documents.(unsavedDocumentReader)
		if !ok {
			return "", "", fmt.Errorf("%T cannot read unsaved text", documents)
		}
		branch, err := tctx.SourceBranch(address.RootID)
		if err != nil {
			return "", "", err
		}
		defer tools.ReadingDrafts(ctx)()
		doc, unsaved, err := reader.UnsavedDocument(ctx, tctx.Identity.ProjectID, branch, address.RootID, address.Path)
		if err != nil {
			return "", "", err
		}
		if unsaved {
			if size := int64(len(doc.Text)); size > sourceview.AccessCommand.MaxBytes() {
				return "", "", sourceview.AccessCommand.SizeReject("command", resolved.DisplayPath, size, sourceview.AccessCommand.MaxBytes())
			}
			return doc.Text, doc.SHA256, nil
		}
	}
	disk, err := sourceview.ReadTextDocument("command", sourceview.AccessCommand, resolved, tctx.Host.MaxToolSpillBytes)
	if err != nil {
		return "", "", err
	}
	return disk.Text(), disk.RawSHA256(), nil
}
