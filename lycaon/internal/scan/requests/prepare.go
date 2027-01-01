package requests

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	scanbase "github.com/lycaon/lycaon/internal/scan"
	"github.com/lycaon/lycaon/internal/scan/access"
	scancatalog "github.com/lycaon/lycaon/internal/scan/catalog"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// Preparer completes the scans that one tool call asks for. Everything that can
// refuse a scan is decided here, before anybody approves it.
type Preparer struct {
	Rows *Rows
	Tool tools.ToolContext
	// Scope is what the call may read.
	Scope func(ctx context.Context, tctx tools.ToolContext) (access.CallerScope, error)
}

var _ recordcommits.Preparer = Preparer{}

// prepared is the complete form of a request.
type prepared struct {
	Categories     []string `json:"categories"`
	Paths          []string `json:"paths,omitempty"`
	Files          []string `json:"files,omitempty"`
	SelectionFault string   `json:"selection_fault,omitempty"`
	Start          start    `json:"start"`
}

// start is what the host runs once the request is stored.
type start struct {
	SessionID  string             `json:"session_id"`
	ProjectID  string             `json:"project_id,omitempty"`
	Folder     string             `json:"folder,omitempty"`
	Categories []api.ScanCategory `json:"categories,omitempty"`
	// Targets are the folders of a request that is not for a whole folder.
	Targets []target `json:"targets,omitempty"`
}

// target is one folder whose named paths are scanned from a frozen manifest.
type target struct {
	Folder     string                 `json:"folder"`
	Paths      []string               `json:"paths"`
	SnapshotID string                 `json:"snapshot_id"`
	HeadSHA    string                 `json:"head_sha,omitempty"`
	Scanners   []string               `json:"scanners"`
	Categories []api.ScanCategory     `json:"categories,omitempty"`
	Worker     *scanbase.WorkerSource `json:"worker,omitempty"`
}

// Prepare returns the complete form of each request.
func (p Preparer) Prepare(ctx context.Context, _ recordcommits.Commit, requests []recordrelations.WriteRequest) ([]json.RawMessage, error) {
	out := make([]json.RawMessage, len(requests))
	for i, r := range requests {
		row, err := p.prepare(ctx, r)
		if err != nil {
			if reject := toolrejection.AsToolReject(err); reject != nil {
				return nil, r.Refuse(reject.Code, reject.Data)
			}
			return nil, err
		}
		if out[i], err = literaljson.Marshal(row); err != nil {
			return nil, fmt.Errorf("encode scan request: %w", err)
		}
	}
	return out, nil
}

func (p Preparer) prepare(ctx context.Context, r recordrelations.WriteRequest) (prepared, error) {
	if p.Rows.off() {
		return prepared{}, r.Refuse(policycode.SecurityDisabled, map[string]any{"detail": settings.SecurityScannersOffDetail()})
	}
	names, err := r.Texts("categories")
	if err != nil {
		return prepared{}, err
	}
	paths, err := r.Texts("paths")
	if err != nil {
		return prepared{}, err
	}
	scope, err := p.Scope(ctx, p.Tool)
	if err != nil {
		return prepared{}, err
	}
	folders, err := resolveFolders(ctx, r, paths, p.Tool, scope)
	if err != nil {
		return prepared{}, err
	}
	row := prepared{
		Categories: names, Paths: paths,
		Start: start{SessionID: strings.TrimSpace(p.Tool.Identity.SessionID), ProjectID: strings.TrimSpace(p.Tool.Identity.ProjectID)},
	}
	var categories []api.ScanCategory
	var faults []string
	for i := range folders {
		var fault string
		if categories, fault, err = p.Rows.selectScanners(ctx, r, &folders[i], names); err != nil {
			return prepared{}, err
		}
		if fault != "" {
			faults = append(faults, fault)
		}
	}
	row.SelectionFault = strings.Join(faults, "\n")
	if len(folders[0].paths) == 0 {
		row.Start.Folder, row.Start.Categories = folders[0].root.Path, categories
		return row, nil
	}
	for _, f := range folders {
		frozen, err := f.freeze(ctx, p.Rows.Coordinator, categories)
		if err != nil {
			return prepared{}, err
		}
		row.Start.Targets = append(row.Start.Targets, frozen)
		if paths != nil {
			row.Files = append(row.Files, f.files()...)
		}
	}
	return row, nil
}

func (s *Rows) selectScanners(ctx context.Context, r recordrelations.WriteRequest, f *folder, names []string) ([]api.ScanCategory, string, error) {
	policyRoot := scanbase.PolicyRoot(f.root.Path, f.worker)
	selection := scanbase.SelectedScanners(ctx, s.Registry, policyRoot)
	fault := ""
	selected := selection.Scanners(func(cause *scancatalog.UnreadSelectionError) { fault = cause.Error() })
	wanted := make([]api.ScanCategory, len(names))
	for i, name := range names {
		wanted[i] = api.ScanCategory(strings.TrimSpace(name))
	}
	categories, err := scanbase.ResolveScanCategories(wanted)
	if err != nil {
		return nil, "", r.Refuse(policycode.ScanPackCategoryInvalid, map[string]any{
			"detail": err.Error(), "valid_categories": validCategories(selected),
		})
	}
	f.scanners = selection.ForCategories(categories).Scanners(scanbase.LogUnreadSelection(ctx, policyRoot))
	if len(f.scanners) == 0 {
		ids := scannerIDs(selected)
		return nil, "", r.Refuse(policycode.ScanPackNoHostEngine, map[string]any{
			"categories":           joined(categories),
			"project_dir":          displayRoot(f.root),
			"engines":              strings.Join(ids, ", "),
			"scan_no_engines":      len(ids) == 0 && fault == "",
			"scan_selection_fault": fault,
			"valid_categories":     validCategories(selected),
		})
	}
	return categories, fault, nil
}

func displayRoot(root projectroot.RootRef) string {
	if root.Label == "" {
		return "."
	}
	return "@" + root.Label
}

func joined(categories []api.ScanCategory) string {
	parts := make([]string, len(categories))
	for i, c := range categories {
		parts[i] = string(c)
	}
	return strings.Join(parts, ", ")
}

func scannerIDs(scanners []scanbase.ScannerMeta) []string {
	ids := make([]string, 0, len(scanners))
	for _, scanner := range scanners {
		if id := strings.TrimSpace(scanner.ID); id != "" {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// validCategories lists what a request may name: the categories that the
// scanners cover, and all of them.
func validCategories(scanners []scanbase.ScannerMeta) string {
	out := []string{scanbase.CategoryAll}
	for _, scanner := range scanners {
		for _, c := range scanner.Categories {
			out = append(out, string(c))
		}
	}
	slices.Sort(out)
	return strings.Join(slices.Compact(out), ", ")
}
