package app

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repomap"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/pkg/api"
)

type outputReachPublisher struct {
	dataDir     string
	outputViews *outputviews.Manager
	screenText  func(ctx context.Context, sessionID, text string) (string, error)
}

// reachAuthority names what a list was made under: an attached root, and the
// path rules that decided which of its files the list may name.
func reachAuthority(rootID, rootPath, pathRules string) string {
	return fmt.Sprintf("reach:%x:", sha256.Sum256([]byte(rootID+"\x00"+rootPath+"\x00"+pathRules)))
}

// authorizeReach rechecks current grants, never catalog freshness. Ordinary
// edits must not substitute newer source bytes into a pinned occurrence.
func (p workspaceManifestProvider) authorizeReach(ctx context.Context, v outputviews.View) (bool, error) {
	if p.getSession == nil || p.getRoots == nil {
		return false, nil
	}
	sess, err := p.getSession(ctx, v.SessionID)
	if err != nil {
		return false, err
	}
	if sess == nil || sess.ID != v.SessionID || sess.ProjectID != v.ProjectID || sess.IsWorkerChild() {
		return false, nil
	}
	roots, err := p.getRoots(ctx, sess)
	if err != nil {
		return false, err
	}

	rules := p.pathRules(ctx, sess, roots).Identity()
	for _, root := range roots {
		if root.ID != "" && root.Path != "" && strings.HasPrefix(v.OccurrenceKey, reachAuthority(root.ID, root.Path, rules)) {
			return true, nil
		}
	}
	return false, nil
}

func (p outputReachPublisher) stageBlob(ctx context.Context, req *outputviews.PublishRequest, body string) bool {
	screened, err := p.screenText(ctx, req.SessionID, body)
	if err != nil || ctx.Err() != nil || screened == "" {
		return false
	}
	hostDir := project.HostDataDir(p.dataDir, req.ProjectID)
	if hostDir == "" {
		return false
	}
	req.BlobRelPath, req.BlobSHA256, err = tooloutput.WriteAdvisoryDetailBlob(ctx, hostDir, tooloutput.Screened(screened))
	req.RetainedBytes = int64(len(screened))
	req.OriginalBytes = int64(len(body))
	return err == nil && ctx.Err() == nil
}

// CanProgressReach preflights deferral only. Publication and each reader
// still verify their own authority against current grants and storage.
func (p outputReachPublisher) CanProgressReach(ctx context.Context, in sourcenav.EvaluateInput) bool {
	if ctx.Err() != nil || p.outputViews == nil || p.screenText == nil || strings.TrimSpace(p.dataDir) == "" ||
		strings.TrimSpace(in.SessionID) == "" || strings.TrimSpace(in.ProjectID) == "" || strings.TrimSpace(in.SessionOutputDir) == "" {
		return false
	}
	return toolreach.FromContext(ctx).CanReadOutputFile()
}

func (p outputReachPublisher) PublishReach(ctx context.Context, req sourcenav.ReachPublishRequest) sourcenav.PublishedReach {
	if ctx.Err() != nil || p.outputViews == nil || p.screenText == nil || strings.TrimSpace(p.dataDir) == "" ||
		req.SessionID == "" || req.ProjectID == "" || req.ScopeID != req.ProjectID || req.ViewID != "primary" || req.RootID == "" || req.RootPath == "" || req.SessionOutputDir == "" || req.Body == "" {
		return sourcenav.PublishedReach{}
	}
	if !toolreach.FromContext(ctx).CanReadOutputFile() {
		return sourcenav.PublishedReach{}
	}
	if _, err := project.EnsureHostDataDir(p.dataDir, req.ProjectID); err != nil {
		return sourcenav.PublishedReach{}
	}
	binding := outputviews.PublishRequest{
		SessionID: req.SessionID, ProjectID: req.ProjectID, OccurrenceKey: reachAuthority(req.RootID, req.RootPath, req.PathRules) + uuid.NewString(),
		ToolName: req.Policy, Representation: outputviews.RepresentationText, Complete: true, Origin: "reach", OutputDir: req.SessionOutputDir,
	}
	if !p.stageBlob(ctx, &binding, req.Body) {
		return sourcenav.PublishedReach{}
	}
	view, err := p.outputViews.Publish(ctx, binding)
	if err != nil || strings.TrimSpace(view.OutputPath) == "" {
		return sourcenav.PublishedReach{}
	}
	// The subscriber owns the mutable generation. Withdrawal uses only the
	// immutable identity and may run concurrently with a final write.
	session, host, dir := view.SessionID, view.HostID, binding.OutputDir
	return sourcenav.PublishedReach{Path: view.OutputPath,
		Advance: func(ctx context.Context, body string) bool {
			if !p.stageBlob(ctx, &binding, body) {
				return false
			}
			next, err := p.outputViews.AdvanceReach(ctx, view, binding)
			if err != nil {
				return false
			}
			view = next
			return true
		},
		Withdraw: func() {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			if err := p.outputViews.EvictView(cleanup, session, host, dir); err != nil {
				slog.WarnContext(cleanup, "withdraw reach view", "session_id", session, "host_id", host, "error", err)
			}
		},
	}
}

// workspaceManifestProvider builds a snapshot-bound navcapture.CaptureManifest
// for the exact requested project, session, attached root, and pinned view
// using only existing in-memory catalog state (no foreground stat sweep).
type workspaceManifestProvider struct {
	getSession      func(ctx context.Context, id string) (*api.Session, error)
	getRoots        func(ctx context.Context, sess *api.Session) ([]projectroot.RootRef, error)
	currentSnapshot func(ctx context.Context, projectID string, roots []sourcecatalog.Root) sourcecatalog.Snapshot
	readPathRules   func(ctx context.Context, projectID, projectDir string) settings.ReadPathRules
}

// pathRules returns the rules a session's readers are under. They come from the
// folder the session works in, as they do for its tool calls.
func (p workspaceManifestProvider) pathRules(ctx context.Context, sess *api.Session, roots []projectroot.RootRef) settings.ReadPathRules {
	if p.readPathRules == nil {
		return settings.ReadPathRules{}
	}
	active, err := projectroot.ActiveRoot(roots, sess.WorkspaceRootID)
	if err != nil {
		active = projectroot.RootRef{}
	}
	return p.readPathRules(ctx, sess.ProjectID, active.Path)
}

// AllowReachSummary rechecks a pointerless count against the original grant.
// A publication timeout has no usable binding to perform this check for us.
func (p workspaceManifestProvider) AllowReachSummary(ctx context.Context, manifest navcapture.CaptureManifest) bool {
	meta := guidance.AdvisoryDeliveryMetaFromContext(ctx)
	if ctx.Err() != nil || meta.SessionID == "" || manifest.BindingSession != meta.SessionID || meta.ProjectID == "" || manifest.ScopeID != meta.ProjectID || manifest.ViewID != "primary" || manifest.RootID == "" || manifest.RootPath == "" {
		return false
	}
	ok, err := p.authorizeReach(ctx, outputviews.View{SessionID: meta.SessionID, ProjectID: meta.ProjectID, OccurrenceKey: reachAuthority(manifest.RootID, manifest.RootPath, manifest.PathRules)})
	return err == nil && ok && ctx.Err() == nil
}

func (p workspaceManifestProvider) SnapshotManifest(ctx context.Context, rootID, viewID string) (navcapture.CaptureManifest, bool) {
	if ctx.Err() != nil || p.getSession == nil || p.getRoots == nil {
		return navcapture.CaptureManifest{}, false
	}
	reqRootID := strings.TrimSpace(rootID)
	reqViewID := strings.TrimSpace(viewID)
	if reqRootID == "" || reqViewID == "" {
		return navcapture.CaptureManifest{}, false
	}
	meta := guidance.AdvisoryDeliveryMetaFromContext(ctx)
	if meta.SessionID == "" || meta.ProjectID == "" {
		return navcapture.CaptureManifest{}, false
	}
	sess, err := p.getSession(ctx, meta.SessionID)
	if err != nil || sess == nil || ctx.Err() != nil {
		return navcapture.CaptureManifest{}, false
	}
	// Enforce strict session/project binding and reject worker child sessions.
	if sess.ID != meta.SessionID || sess.IsWorkerChild() || strings.TrimSpace(sess.ProjectID) != meta.ProjectID {
		return navcapture.CaptureManifest{}, false
	}
	// Never represent an overlay/branch view with unrelated live workspace bytes.
	// Live catalog snapshots are valid only for the unbranched primary view.
	if reqViewID != "primary" {
		return navcapture.CaptureManifest{}, false
	}

	roots, err := p.getRoots(ctx, sess)
	if err != nil || len(roots) == 0 || ctx.Err() != nil {
		return navcapture.CaptureManifest{}, false
	}
	var targetRoot projectroot.RootRef
	foundRoot := false
	for _, r := range roots {
		if r.ID == reqRootID && strings.TrimSpace(r.Path) != "" {
			targetRoot = r
			foundRoot = true
			break
		}
	}
	if !foundRoot {
		return navcapture.CaptureManifest{}, false
	}

	rules := p.pathRules(ctx, sess, roots)
	currentFn := p.currentSnapshot
	if currentFn == nil {
		currentFn = sourcecatalog.Process().Current
	}
	started := time.Now().UnixNano()
	epoch := repochange.CurrentEpoch(targetRoot.Path)
	snap := currentFn(ctx, meta.ProjectID, []sourcecatalog.Root{{ID: targetRoot.ID, Path: targetRoot.Path}})
	if ctx.Err() != nil {
		return navcapture.CaptureManifest{}, false
	}

	// Pin the requesting session on both the initial snapshot and its
	// awaited generation. A waiter can have a different delivery context.
	sessionID, projectID := meta.SessionID, meta.ProjectID
	bind := func(ctx context.Context, snapshot sourcecatalog.Snapshot) navcapture.CaptureManifest {
		m := reachManifest(ctx, projectID, targetRoot, rules, snapshot)
		m.BindingSession = sessionID
		return m
	}
	manifest := bind(ctx, snap)
	if snap.State == sourcecatalog.StateWarming {
		manifest.AwaitFirst = func(wait context.Context) (navcapture.CaptureManifest, bool) {
			ready, ok := snap.AwaitFirst(wait)
			if !ok || ready.Epochs[targetRoot.ID] != epoch || !repochange.EpochCurrent(targetRoot.Path, epoch) {
				return navcapture.CaptureManifest{}, false
			}
			// An external editor may beat the watcher. Never bind a source whose
			// change time postdates this operation, even on the first enumeration.
			for _, entry := range ready.Entries {
				if !entry.IsDir && !entry.IsSymlink && entry.Version.Changed > started {
					return navcapture.CaptureManifest{}, false
				}
			}
			return bind(wait, ready), wait.Err() == nil
		}
	}
	return manifest, ctx.Err() == nil
}
func reachManifest(ctx context.Context, projectID string, targetRoot projectroot.RootRef, rules settings.ReadPathRules, snap sourcecatalog.Snapshot) navcapture.CaptureManifest {
	enumerated := snap.State == sourcecatalog.StateReady && !snap.RootBoundary && !snap.Moving
	incompleteReason := ""
	if !enumerated {
		if snap.State == sourcecatalog.StateWarming {
			incompleteReason = "indexing"
		} else {
			incompleteReason = "manifest_incomplete"
		}
	}

	files := make([]navcapture.PinnedFile, 0, len(snap.Entries))
	for _, entry := range snap.Entries {
		if ctx.Err() != nil {
			enumerated = false
			incompleteReason = "canceled"
			break
		}
		if entry.RootID != targetRoot.ID {
			continue
		}
		if entry.Boundary {
			enumerated = false
			if incompleteReason == "" {
				incompleteReason = "boundary_truncated"
			}
			continue
		}
		if entry.IsDir || entry.IsSymlink || entry.Path == "" {
			continue
		}
		rel := entry.Path
		if rules.Withholds(targetRoot, rel, false) {
			files = append(files, navcapture.PinnedFile{RootID: entry.RootID, RootPath: targetRoot.Path, Path: rel, Withheld: true})
			continue
		}
		// Reuse authoritative file observation captured during the background
		// catalog walk (zero foreground stat sweep). Entries without a pin
		// remain unpinned and are accounted as partial coverage.
		loc := fseffect.Location{Root: targetRoot.Path, Rel: filepath.FromSlash(rel)}
		files = append(files, navcapture.PinnedFile{
			RootID:   entry.RootID,
			RootPath: targetRoot.Path,
			Path:     rel,
			Size:     entry.Size,
			Version:  entry.Version,
			ReadBytes: func(readCtx context.Context) ([]byte, error) {
				if err := readCtx.Err(); err != nil {
					return nil, err
				}
				f, openErr := fseffect.OpenRead(loc)
				if openErr != nil {
					return nil, openErr
				}
				defer func() { _ = f.Close() }()
				return io.ReadAll(io.LimitReader(f, min(entry.Size, repomap.DefaultWalkMaxFileBytes)+1))
			},
		})
	}
	return navcapture.CaptureManifest{
		RootPath:         targetRoot.Path,
		ScopeID:          projectID,
		RootID:           targetRoot.ID,
		ViewID:           "primary",
		Revision:         snap.Revision,
		Enumerated:       enumerated,
		IncompleteReason: incompleteReason,
		Files:            files,
		PathRules:        rules.Identity(),
	}
}
