package definition

import (
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/textfile"
)

const (
	// catalogWait lets a folder that was just opened finish its first listing.
	catalogWait = 2 * time.Second
	readers     = 8
)

// projectView is one project folder as the person sees it: the files on disk,
// with the unsaved text of open documents in their place.
type projectView struct {
	catalog    *sourcecatalog.Catalog
	project    projectsource.ProjectSource
	root       projectroot.RootRef
	asked      string
	unsaved    Unsaved
	entries    map[string]sourcecatalog.Entry
	incomplete bool
}

var _ graph.NearView = (*projectView)(nil)

func (v *projectView) Identity() graph.Identity {
	return graph.Identity{RootID: v.root.ID, Label: v.root.ID, SnapshotID: "live", Visibility: "person"}
}

func (v *projectView) Validate(ctx context.Context) error { return ctx.Err() }

func (v *projectView) Lists(path string) bool {
	if _, ok := v.entries[path]; ok {
		return true
	}
	_, ok := v.unsaved.Text[path]
	return ok
}

func (v *projectView) PythonPackageMarker(_ context.Context, dir string) (graph.PackageMarker, error) {
	marker := dir + "/__init__.py"
	if _, ok := v.entries[marker]; ok {
		return graph.PackageMarkerPresent, nil
	}
	if _, ok := v.unsaved.Text[marker]; ok {
		return graph.PackageMarkerPresent, nil
	}
	return graph.PackageMarkerAbsent, nil
}

func (v *projectView) Files(ctx context.Context, reads graph.Reads) ([]graph.File, error) {
	listed, err := v.Paths(ctx)
	if err != nil && !errors.Is(err, graph.ErrInventoryPartial) {
		return nil, err
	}
	paths := make([]string, len(listed))
	for i, f := range listed {
		paths[i] = f.Path
	}
	files, readErr := v.FilesAt(ctx, reads, paths...)
	return files, errors.Join(err, readErr)
}

func (v *projectView) Paths(ctx context.Context) ([]graph.File, error) {
	v.entries = map[string]sourcecatalog.Entry{}
	reader, _, err := v.catalog.Trees.OpenIndex(ctx, v.project.SourceID(), sourcecatalog.Root{ID: v.root.ID, Path: v.root.Path}, catalogWait)
	if reader != nil {
		defer func() { _ = reader.Close() }()
	}
	v.incomplete = err != nil || reader == nil || !v.list(ctx, reader)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	files := make([]graph.File, 0, len(v.entries)+len(v.unsaved.Text)+1)
	add := func(path string) {
		files = append(files, graph.File{Path: path, Lang: filekind.LanguageForPath(path)})
	}
	for path := range v.entries {
		add(path)
	}
	for path := range v.unsaved.Text {
		if _, listed := v.entries[path]; !listed {
			add(path)
		}
	}
	_, listed := v.entries[v.asked]
	if _, open := v.unsaved.Text[v.asked]; !listed && !open {
		add(v.asked)
	}
	slices.SortFunc(files, func(a, b graph.File) int { return strings.Compare(a.Path, b.Path) })
	if v.incomplete {
		return files, graph.ErrInventoryPartial
	}
	return files, nil
}

type listing interface {
	FilePage(context.Context, sourcecatalog.FileScope, string, int) ([]sourcecatalog.Entry, error)
	Coverage(context.Context) (sourcecatalog.IndexCoverage, error)
}

// A missing page or proof leaves the entries already seen useful but incomplete.
func (v *projectView) list(ctx context.Context, reader listing) bool {
	scope := sourcecatalog.FileScope{Audience: sourcecatalog.HumanAudience, IncludeHidden: true}
	for after := ""; ; {
		page, err := reader.FilePage(ctx, scope, after, sourcecatalog.TreeFilePageLimit)
		if err != nil {
			return false
		}
		for _, entry := range page {
			v.entries[entry.Path] = entry
		}
		if len(page) < sourcecatalog.TreeFilePageLimit {
			break
		}
		after = page[len(page)-1].Path
	}
	coverage, err := reader.Coverage(ctx)
	coverage.Refreshing = false
	return err == nil && coverage.Exhaustive()
}

func (v *projectView) FilesAt(ctx context.Context, _ graph.Reads, paths ...string) ([]graph.File, error) {
	files := make([]graph.File, len(paths))
	errs := make([]error, len(paths))
	each(ctx, len(paths), func(i int) {
		text, err := v.text(paths[i])
		if err == nil {
			lang := filekind.Language(ctx, filekind.DetectReq{Filename: paths[i], HeadSample: []byte(text[:min(len(text), filekind.HeadBytes)]), Mode: filekind.DepthDeep})
			files[i] = graph.File{Path: paths[i], Lang: lang, Digest: textfile.StringSHA256(text), Size: int64(len(text))}
		}
		errs[i] = err
	})
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var partial error
	for _, err := range errs {
		if err != nil && !missing(err) {
			partial = graph.ErrInventoryPartial
		}
	}
	return slices.DeleteFunc(files, func(f graph.File) bool { return f.Digest == "" }), partial
}

func (v *projectView) Mentioning(ctx context.Context, files []graph.File, word string) ([]graph.File, error) {
	paths := make([]string, len(files))
	for i, f := range files {
		paths[i] = f.Path
	}
	found, err := v.catalog.Literals.Mentions(ctx, sourcecatalog.MentionQuery{
		Root: v.root.Path, Word: word, Read: v.text,
		Entry: func(path string) (sourcecatalog.Entry, bool) {
			_, open := v.unsaved.Text[path]
			entry, listed := v.entries[path]
			return entry, listed && !open && !slices.Contains(v.unsaved.Unread, path)
		},
	}, paths)
	var out []graph.File
	for i, f := range files {
		if found[i] != sourcecatalog.MentionAbsent {
			out = append(out, f)
		}
	}
	return out, err
}

func (v *projectView) Read(_ context.Context, f graph.File) ([]byte, error) {
	text, err := v.text(f.Path)
	if err == nil && textfile.StringSHA256(text) != f.Digest {
		err = graph.ErrSourceChanged
	}
	return []byte(text), err
}

// text is what the person's editor holds or would show for a file.
func (v *projectView) text(path string) (string, error) {
	if text, open := v.unsaved.Text[path]; open {
		return text, nil
	}
	if slices.Contains(v.unsaved.Unread, path) {
		return "", graph.ErrLimit
	}
	seen, err := projectsource.ObserveProjectSourceBounded(v.project, projectsource.SourceReadRequest{Path: path, RootID: v.root.ID}, graph.MaxFileBytes)
	if err != nil {
		return "", err
	}
	read, err := seen.Project()
	switch {
	case err != nil:
		return "", err
	case read.Path != path:
		return "", projectsource.ErrSourceNotFound
	case read.OverLimit || read.Binary:
		return "", graph.ErrLimit
	}
	return read.Content, nil
}

func missing(err error) bool {
	return errors.Is(err, projectsource.ErrSourceNotFound) || errors.Is(err, projectsource.ErrSourceIsDirectory) || errors.Is(err, projectsource.ErrSourcePathInvalid)
}

func each(ctx context.Context, n int, do func(int)) {
	var wg sync.WaitGroup
	next := make(chan int)
	for range min(n, readers) {
		wg.Go(func() {
			for i := range next {
				if ctx.Err() == nil {
					do(i)
				}
			}
		})
	}
	for i := range n {
		next <- i
	}
	close(next)
	wg.Wait()
}
