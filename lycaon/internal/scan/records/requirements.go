package records

import (
	"context"
	"errors"
	"io/fs"
	"sync"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/scan/lockfile"
)

// Both relations must see the same file, even if the editor changes it during a join.
type artifactViews struct {
	read  func(context.Context, string) (string, string, error)
	views sync.Map
}

func newArtifactViews(read func(context.Context, string) (string, string, error)) *artifactViews {
	return &artifactViews{read: read}
}

func (v *artifactViews) view(ctx context.Context) *artifactView {
	view := &artifactView{read: v.read}
	stmt := recordrelations.StatementScopeFrom(ctx)
	if stmt == nil {
		return view
	}
	item, loaded := v.views.LoadOrStore(stmt, view)
	if !loaded {
		stmt.OnClose(func() { v.views.Delete(stmt) })
	}
	return item.(*artifactView)
}

type artifactView struct {
	read  func(context.Context, string) (string, string, error)
	files sync.Map
}

type artifact struct {
	digest string
	err    error
	graph  func() (*lockfile.Graph, error)
}

func (v *artifactView) file(ctx context.Context, path string) artifact {
	load, _ := v.files.LoadOrStore(path, sync.OnceValue(func() artifact {
		text, digest, err := v.read(ctx, path)
		file := artifact{digest: digest, err: err}
		if err == nil && lockfile.Reads(path) {
			file.graph = sync.OnceValues(func() (*lockfile.Graph, error) {
				return lockfile.Parse(path, []byte(text))
			})
		}
		return file
	}))
	return load.(func() artifact)()
}

func (v *artifactView) current(ctx context.Context, path, scanned string) *int64 {
	if scanned == "" || v.read == nil {
		return nil
	}
	file := v.file(ctx, path)
	switch {
	case errors.Is(file.err, fs.ErrNotExist):
		return new(int64)
	case file.err != nil || file.digest == "":
		return nil
	default:
		return new(boolInt64(file.digest == scanned))
	}
}

func (v *artifactView) requirements(ctx context.Context, findings []recordrelations.ScanFindingsRow, gaps []recordrelations.Incomplete) ([]recordrelations.FindingRequirementsRow, []recordrelations.Incomplete) {
	var rows []recordrelations.FindingRequirementsRow
	for _, f := range findings {
		if f.PackageName == nil || f.Path == nil || !lockfile.Reads(*f.Path) {
			continue
		}
		if f.ArtifactCurrent != nil && *f.ArtifactCurrent == 0 {
			continue
		}
		requirements, known := v.lookup(ctx, f)
		if !known {
			gaps = append(gaps, recordrelations.Incomplete{Reason: recordrelations.ReasonUnreadable, Subject: *f.Path, Count: 1})
			continue
		}
		for _, r := range requirements {
			rows = append(rows, recordrelations.FindingRequirementsRow{
				ScanId: f.ScanId, Fingerprint: f.Fingerprint, Requirement: r.Name, Version: r.Version, RowUntrusted: true,
			})
		}
	}
	return rows, gaps
}

func (v *artifactView) lookup(ctx context.Context, f recordrelations.ScanFindingsRow) ([]lockfile.Package, bool) {
	if f.ArtifactCurrent == nil || f.PackageVersion == nil {
		return nil, false
	}
	graph, err := v.file(ctx, *f.Path).graph()
	if err != nil {
		return nil, false
	}
	return graph.BroughtInBy(lockfile.Package{Name: *f.PackageName, Version: *f.PackageVersion})
}
