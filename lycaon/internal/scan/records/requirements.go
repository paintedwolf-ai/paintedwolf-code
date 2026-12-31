package records

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/recordrelations"
	scanfindings "github.com/lycaon/lycaon/internal/scan/findings"
	"github.com/lycaon/lycaon/internal/scan/lockfile"
)

// Both relations must see the same file, even if the editor changes it during a join.
type artifactViews struct {
	read  func(context.Context, string) (string, string, error)
	views sync.Map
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
		if err == nil {
			file.graph = sync.OnceValues(func() (*lockfile.Graph, error) {
				return lockfile.Parse(path, []byte(text))
			})
		}
		return file
	}))
	return load.(func() artifact)()
}

// current says whether a finding's file still has the scanned bytes, or nil
// when that is not known. read is false when the file is there but could not be
// read now.
func (v *artifactView) current(ctx context.Context, f recordrelations.ScanFindingsRow) (current *int64, read bool) {
	if f.Path == nil || f.ArtifactDigest == nil || v.read == nil {
		return nil, true
	}
	file := v.file(ctx, *f.Path)
	switch {
	case errors.Is(file.err, fs.ErrNotExist):
		return new(int64), true
	case file.err != nil:
		return nil, false
	default:
		return new(boolInt64(file.digest == *f.ArtifactDigest)), true
	}
}

// fileGaps holds one gap per file and reason, with the findings it affects.
type fileGaps []recordrelations.Incomplete

func (g *fileGaps) add(reason recordrelations.IncompleteReason, path string) {
	at := slices.IndexFunc(*g, func(gap recordrelations.Incomplete) bool { return gap.Reason == reason && gap.Subject == path })
	if at < 0 {
		at = len(*g)
		*g = append(*g, recordrelations.Incomplete{Reason: reason, Subject: path})
	}
	(*g)[at].Count++
}

// markCurrent fills in artifact_current. A statement that filters by it loses
// the findings of a file that could not be read, so each such file is a gap.
func (v *artifactView) markCurrent(ctx context.Context, findings []recordrelations.ScanFindingsRow) []recordrelations.Incomplete {
	var gaps fileGaps
	for i, f := range findings {
		current, read := v.current(ctx, f)
		findings[i].ArtifactCurrent = current
		if !read {
			gaps.add(recordrelations.ReasonUnreadable, *f.Path)
		}
	}
	return gaps
}

func (v *artifactView) requirements(ctx context.Context, findings []recordrelations.ScanFindingsRow, gaps []recordrelations.Incomplete) ([]recordrelations.FindingRequirementsRow, []recordrelations.Incomplete) {
	var rows []recordrelations.FindingRequirementsRow
	var missing fileGaps
	for _, f := range findings {
		if f.PackageName == nil || f.Path == nil || !resolvesRequirements(*f.Path) {
			continue
		}
		requirements, reason := v.lookup(ctx, f)
		if reason != "" {
			missing.add(reason, *f.Path)
			continue
		}
		for _, r := range requirements {
			rows = append(rows, recordrelations.FindingRequirementsRow{
				ScanId: f.ScanId, Fingerprint: f.Fingerprint, Requirement: r.Name, Version: r.Version, RowUntrusted: true,
			})
		}
	}
	return rows, append(gaps, missing...)
}

// resolvesRequirements reports whether file records what the requirements were
// resolved to. A go.mod and a plain manifest state the requirements themselves.
func resolvesRequirements(file string) bool {
	return path.Base(file) != "go.mod" && scanfindings.IsLockfileURI(file)
}

// lookup returns what brings a finding's package in, or why that is not known.
// A file that changed since the scan answers for none of its findings;
// artifact_current says so.
func (v *artifactView) lookup(ctx context.Context, f recordrelations.ScanFindingsRow) ([]lockfile.Package, recordrelations.IncompleteReason) {
	if f.ArtifactDigest == nil {
		return nil, recordrelations.ReasonNotRetained
	}
	current, _ := v.current(ctx, f)
	if current == nil {
		return nil, recordrelations.ReasonUnreadable
	}
	if *current == 0 {
		return nil, ""
	}
	if f.PackageVersion == nil {
		return nil, recordrelations.ReasonUnrecordedHistory
	}
	graph, err := v.file(ctx, *f.Path).graph()
	if err != nil {
		return nil, recordrelations.ReasonUnreadable
	}
	return graph.BroughtInBy(lockfile.Package{Name: *f.PackageName, Version: *f.PackageVersion}), ""
}
