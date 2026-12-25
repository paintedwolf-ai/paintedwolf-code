package survey

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/settingsoverlay"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/projectpaths"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

const (
	repoViewDigest             = "digest"
	surveyRepoMaxResponseBytes = 32_000
)

// RepoTool runs catalog survey bundles.
type RepoTool struct {
	Boundary      *sandbox.Boundary
	BaseCatalog   *Catalog
	Caps          Caps
	SourceCatalog *sourcecatalog.Catalog
	// ProjectBundles reports whether a project's own survey bundles apply; nil
	// means none do.
	ProjectBundles func(ctx context.Context, projectID string) bool
}

type snapshotEntry struct {
	Handle string `json:"handle"`
	Kind   string `json:"kind"`
	Path   string `json:"path,omitempty"`
	Line   int    `json:"line,omitempty"`
	Body   string `json:"body,omitempty"`
}

// RepoResponse is one bundle digest.
type RepoResponse struct {
	Bundle           string          `json:"bundle"`
	Path             string          `json:"path"`
	View             string          `json:"view,omitempty"`
	Digest           string          `json:"digest"`
	Selected         int             `json:"selected"`
	Total            int             `json:"total"`
	ProbesRun        int             `json:"probes_run"`
	Snapshot         []snapshotEntry `json:"snapshot,omitempty"`
	Truncated        bool            `json:"truncated,omitempty"`
	Altitude         string          `json:"altitude,omitempty"`
	Resolution       string          `json:"resolution,omitempty"`
	InventoryState   string          `json:"inventory_state,omitempty"`
	EntriesExamined  int             `json:"entries_examined,omitempty"`
	InventoryEntries int             `json:"inventory_entries,omitempty"`
	Groups           int             `json:"groups,omitempty"`
	GroupsFolded     int             `json:"groups_folded,omitempty"`
}

// RepoRequest selects one bundle and optionally bounds layout metadata depth.
// A nil depth keeps the bundle's complete subtree rollups.
type RepoRequest struct {
	Bundle, Path string
	LayoutDepth  *int64
}

// Run executes survey_repo with bundle and optional path args.
func (t *RepoTool) Run(ctx context.Context, args map[string]any, tctx tools.ToolContext) (string, error) {
	resp, err := t.Survey(ctx, RepoRequest{Bundle: strings.TrimSpace(argString(args, "bundle")), Path: strings.TrimSpace(argString(args, "path"))}, tctx)
	if err != nil {
		return "", err
	}
	out, err := capRepoResponse(&resp)
	if err == nil {
		recordRepoSources(tctx, resp)
	}
	return out, err
}

// Survey runs one catalog bundle under path ("." when empty): the typed
// operation behind survey_repo and the repo-map command built-in.
func (t *RepoTool) Survey(ctx context.Context, request RepoRequest, tctx tools.ToolContext) (RepoResponse, error) {
	bundleID, relPath := request.Bundle, request.Path
	if request.LayoutDepth != nil && *request.LayoutDepth < 0 {
		return RepoResponse{}, toolrejection.RejectInvalidArguments(policycode.CommandOperandInvalid, map[string]any{"operation": "survey_repo", "argument": "depth", "word": *request.LayoutDepth, "minimum": int64(0)})
	}
	if t == nil || t.Boundary == nil || t.BaseCatalog == nil {
		return RepoResponse{}, fmt.Errorf("survey_repo: not configured")
	}
	if bundleID == "" {
		return RepoResponse{}, &toolrejection.ToolReject{Code: policycode.SurveyBundleRequired, Data: map[string]any{}}
	}
	if relPath == "" {
		relPath = "."
	}
	resolved, err := projectpaths.ResolveRead(ctx, t.Boundary, tctx, relPath)
	if err != nil {
		return RepoResponse{}, err
	}
	cat := t.BaseCatalog.Clone()
	projectRoot := strings.TrimSpace(tctx.ActiveRootPath())
	if projectRoot != "" && t.ProjectBundles != nil && t.ProjectBundles(ctx, tctx.Identity.ProjectID) {
		overlayDir := filepath.Join(projectRoot, settingsoverlay.DirName(), settingsoverlay.SurveyDirName)
		if err := MergeOverlay(cat, extpacks.OnDisk(overlayDir)); err != nil {
			return RepoResponse{}, err
		}
	}
	if _, ok := cat.Bundles[bundleID]; !ok {
		return RepoResponse{}, &toolrejection.ToolReject{
			Code: policycode.SurveyBundleUnknown,
			Data: map[string]any{"bundle": bundleID, "available": cat.BundleIDs()},
		}
	}
	runner := NewRunner(cat, t.Caps)
	started := time.Now()
	profileID := strings.TrimSpace(tctx.Identity.Agent)
	if profileID == "" {
		return RepoResponse{}, fmt.Errorf("repo survey: agent profile required")
	}
	readFilter, err := t.Boundary.CompileReadFilter(ctx, resolved.Root.Path, profileID)
	if err != nil {
		return RepoResponse{}, err
	}
	result, err := runner.Run(ctx, bundleID, relPath, Scope{
		Boundary: t.Boundary, ToolCtx: tctx, SourceCatalog: t.SourceCatalog, ReadFilter: readFilter, LayoutDepth: request.LayoutDepth,
	})
	if err != nil {
		if errors.Is(err, ErrSurveyPathEscape) {
			return RepoResponse{}, &toolrejection.ToolReject{Code: policycode.SurveyPathEscape, Data: map[string]any{"path": relPath}}
		}
		return RepoResponse{}, err
	}
	resp := buildRepoResponse(result)
	LogSurveyRepoCall(ctx, bundleID, resp.ProbesRun, resp.Total, result.Coverage, time.Since(started))
	return resp, nil
}

func buildRepoResponse(result *RunResult) RepoResponse {
	total := len(result.Ledger.Handles)
	return RepoResponse{
		Bundle:           result.BundleID,
		Path:             result.Path,
		View:             repoViewDigest,
		Digest:           result.Digest,
		Selected:         0,
		Total:            total,
		ProbesRun:        result.ProbesRun,
		Snapshot:         snapshotEntries(result.Ledger),
		Altitude:         result.Coverage.Altitude,
		Resolution:       result.Coverage.Resolution,
		InventoryState:   result.Coverage.InventoryState,
		EntriesExamined:  result.Coverage.EntriesExamined,
		InventoryEntries: result.Coverage.InventoryEntries,
		Groups:           result.Coverage.Groups,
		GroupsFolded:     result.Coverage.GroupsFolded,
	}
}

func snapshotEntries(ledger evidence.Ledger) []snapshotEntry {
	handles := evidence.HandlesSorted(ledger)
	out := make([]snapshotEntry, 0, len(handles))
	for _, handle := range handles {
		rec := ledger.Handles[handle]
		entry := snapshotEntry{
			Handle: handle,
			Kind:   rec.Kind,
			Path:   rec.Path,
		}
		if len(rec.LineRanges) > 0 {
			entry.Line = rec.LineRanges[0].Start
		}
		if len(rec.Body) > 0 {
			entry.Body = rec.Body[0]
		}
		out = append(out, entry)
	}
	return out
}

func capRepoResponse(resp *RepoResponse) (string, error) {
	raw, err := literaljson.Marshal(resp)
	if err != nil {
		return "", err
	}
	if len(raw) <= surveyRepoMaxResponseBytes {
		return string(raw), nil
	}
	resp.Truncated = true
	all := resp.Snapshot
	low, high := 0, len(all)
	for low < high {
		mid := low + (high-low+1)/2
		resp.Snapshot = all[:mid]
		candidate, marshalErr := literaljson.Marshal(resp)
		if marshalErr != nil {
			return "", marshalErr
		}
		if len(candidate) <= surveyRepoMaxResponseBytes {
			low = mid
		} else {
			high = mid - 1
		}
	}
	resp.Snapshot = all[:low]
	out, err := literaljson.Marshal(resp)
	if err != nil {
		return "", err
	}
	if len(out) > surveyRepoMaxResponseBytes {
		return "", fmt.Errorf("survey_repo: digest exceeds %d-byte response limit", surveyRepoMaxResponseBytes)
	}
	return string(out), nil
}

func argString(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	v, _ := args[key].(string)
	return v
}

func recordRepoSources(tctx tools.ToolContext, resp RepoResponse) {
	for _, entry := range resp.Snapshot {
		switch entry.Kind {
		case "file", "grep", "read":
			tctx.RecordSourcePath(entry.Path, api.NavigationEntryKindFile)
		case "dir":
			tctx.RecordSourcePath(entry.Path, api.NavigationEntryKindFolder)
		}
	}
}
