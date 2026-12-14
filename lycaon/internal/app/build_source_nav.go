package app

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcecatalog/navcapture"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/internal/tooloutput"
	"github.com/lycaon/lycaon/pkg/api"
)

type outputReachPublisher struct {
	dataDir     string
	outputViews *outputviews.Manager
	screenText  func(ctx context.Context, sessionID, text string) (string, error)
}

func (p outputReachPublisher) PublishReach(ctx context.Context, req sourcenav.ReachPublishRequest) (string, bool) {
	if ctx.Err() != nil || p.outputViews == nil || p.screenText == nil || strings.TrimSpace(p.dataDir) == "" {
		return "", false
	}
	sessionID := strings.TrimSpace(req.SessionID)
	projectID := strings.TrimSpace(req.ProjectID)
	outputDir := strings.TrimSpace(req.SessionOutputDir)
	if sessionID == "" || projectID == "" || outputDir == "" || req.Body == "" {
		return "", false
	}
	screened, err := p.screenText(ctx, sessionID, req.Body)
	if err != nil || ctx.Err() != nil {
		return "", false
	}
	hostDataDir := project.HostDataDir(p.dataDir, projectID)
	if hostDataDir == "" {
		return "", false
	}
	_, _ = project.EnsureHostDataDir(p.dataDir, projectID)
	blobRel, sha, err := tooloutput.WriteAdvisoryDetailBlob(ctx, hostDataDir, tooloutput.Screened(screened))
	if err != nil || ctx.Err() != nil {
		return "", false
	}
	occKey := fmt.Sprintf("reach:%s:%s:%s:%d:%s", req.Policy, req.ScopeID, req.ViewID, req.Generation, sha[:12])
	view, err := p.outputViews.Publish(ctx, outputviews.PublishRequest{
		SessionID:      sessionID,
		ProjectID:      projectID,
		OccurrenceKey:  occKey,
		ToolName:       req.Policy,
		BlobRelPath:    blobRel,
		BlobSHA256:     sha,
		Representation: "text",
		Complete:       true,
		RetainedBytes:  int64(len(screened)),
		OriginalBytes:  int64(len(req.Body)),
		Origin:         "reach",
		OutputDir:      outputDir,
	})
	if err != nil {
		return "", false
	}
	return view.OutputPath, true
}

type workspaceManifestProvider struct {
	getSession func(ctx context.Context, id string) (*api.Session, error)
	getRoots   func(ctx context.Context, sess *api.Session) ([]projectroot.RootRef, error)
}

func (p workspaceManifestProvider) SnapshotManifest(ctx context.Context, _ string, viewID string) (navcapture.CaptureManifest, bool) {
	if ctx.Err() != nil || p.getSession == nil || p.getRoots == nil {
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
	roots, err := p.getRoots(ctx, sess)
	if err != nil || len(roots) == 0 || ctx.Err() != nil {
		return navcapture.CaptureManifest{}, false
	}
	catRoots := make([]sourcecatalog.Root, 0, len(roots))
	rootPathByID := make(map[string]string, len(roots))
	for _, r := range roots {
		catRoots = append(catRoots, sourcecatalog.Root{ID: r.ID, Path: r.Path})
		rootPathByID[r.ID] = r.Path
	}
	snap := sourcecatalog.Process().Current(ctx, meta.ProjectID, catRoots)
	if ctx.Err() != nil {
		return navcapture.CaptureManifest{}, false
	}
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
		if entry.IsDir || entry.IsSymlink || entry.Path == "" {
			continue
		}
		rootPath := rootPathByID[entry.RootID]
		if rootPath == "" {
			continue
		}
		absPath := filepath.Join(rootPath, filepath.FromSlash(entry.Path))
		obs, _ := fspath.ObserveFile(absPath)
		files = append(files, navcapture.PinnedFile{
			RootID:   entry.RootID,
			RootPath: rootPath,
			Path:     entry.Path,
			Size:     entry.Size,
			Version:  obs,
			ReadBytes: func(readCtx context.Context) ([]byte, error) {
				if err := readCtx.Err(); err != nil {
					return nil, err
				}
				f, openErr := fseffect.OpenRead(absPath)
				if openErr != nil {
					return nil, openErr
				}
				defer func() { _ = f.Close() }()
				return io.ReadAll(io.LimitReader(f, sourcenav.MaxRevisionBytes+1))
			},
		})
	}
	return navcapture.CaptureManifest{
		ScopeID:          meta.ProjectID,
		ViewID:           viewID,
		Revision:         snap.Revision,
		Enumerated:       enumerated,
		IncompleteReason: incompleteReason,
		Files:            files,
	}, true
}
