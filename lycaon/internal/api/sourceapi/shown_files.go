package sourceapi

import (
	"context"
	"errors"
	"maps"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/api/taskgroup"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/pathnotice"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/viewstate"
)

type shownDocumentReader interface {
	CurrentSnapshot(ctx context.Context, projectID, documentID string) (*editordoc.Document, error)
}

type shownDocKey struct {
	projectID, docID string
}

type shownDiffKey struct {
	projectID, rootID, rel string
}

type shownEntry struct {
	path string
	file shownFile
}

// shownFiles hears from the kernel when a file on someone's screen changes and
// reports it as the file watcher would, so the screen stays right when macOS
// loses the watcher's event.
type shownFiles struct {
	documents  shownDocumentReader
	projects   project.Registry
	views      *viewstate.Service
	background *taskgroup.Group
	set        *pathnotice.Set
	notify     func(ctx context.Context, root, rel string)

	// When both locks are needed, acquire following before mu.
	following sync.Mutex
	files     map[string]map[shownFile]struct{}
	byDoc     map[shownDocKey]shownEntry
	byDiff    map[shownDiffKey]shownEntry

	mu       sync.Mutex
	changed  map[string]struct{}
	settling bool
}

type shownFile struct{ root, rel string }

func newShownFiles(documents *editordoc.Service, projects project.Registry, views *viewstate.Service, background *taskgroup.Group) *shownFiles {
	var docs shownDocumentReader
	if documents != nil {
		docs = documents
	}
	s := &shownFiles{
		documents:  docs,
		projects:   projects,
		views:      views,
		background: background,
		changed:    make(map[string]struct{}),
		notify: func(ctx context.Context, root, rel string) {
			repochange.NotifyWorktreeDebounced(ctx, root, []string{rel}, repochange.SourceWatcher)
		},
	}
	s.set = pathnotice.New(s.heard)
	context.AfterFunc(background.Context(), func() {
		s.following.Lock()
		defer s.following.Unlock()
		s.set.Close()
	})
	return s
}

// refresh follows the files that windows show now.
func (s *shownFiles) refresh(ctx context.Context) {
	s.background.Go(ctx, func(ctx context.Context) {
		if ctx.Err() != nil {
			return
		}
		s.following.Lock()
		defer s.following.Unlock()
		s.syncFollowing(ctx)
	})
}

func (s *shownFiles) heard(path string) {
	s.mu.Lock()
	s.changed[path] = struct{}{}
	start := !s.settling
	s.settling = true
	s.mu.Unlock()
	if start {
		s.background.Go(s.background.Context(), s.settle)
	}
}

func (s *shownFiles) settle(ctx context.Context) {
	for {
		s.following.Lock()
		s.syncFollowing(ctx)
		s.following.Unlock()
		s.mu.Lock()
		if len(s.changed) == 0 || ctx.Err() != nil {
			s.settling = false
			s.mu.Unlock()
			return
		}
		s.mu.Unlock()
	}
}

// syncFollowing requires s.following. It re-reads what windows show now so
// expired reports drop their watches while transient read failures retain
// previously followed entries, then arms and reports any newly shown or
// changed addresses.
func (s *shownFiles) syncFollowing(ctx context.Context) {
	if ctx.Err() != nil {
		return
	}
	prev := s.files
	s.files = s.onScreen(ctx)
	s.follow(ctx, prev)
}

// follow requires s.following. Watches are armed from the outside in — root
// first, then each folder below it, then the file last — so anything that
// appears after a failed step is announced by the folder above it, which is
// already followed. Set.Follow releases paths no longer shown before arming new
// ones, keeping still-shown paths registered without a gap. Each file is
// followed before it is reported, so whoever reads it then has not missed a
// later change. One kernel watch serves every project root showing the same
// path; a newly shown root/path address is reported once even when following
// fails (for example, when already deleted or at the path limit), while
// renewals of an address already in prev are not re-reported.
func (s *shownFiles) follow(ctx context.Context, prev map[string]map[shownFile]struct{}) {
	if ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	changed := maps.Clone(s.changed)
	clear(s.changed)
	s.mu.Unlock()
	ordered := make([]string, 0, len(s.files)*2)
	for path, targets := range s.files {
		for file := range targets {
			ordered = append(ordered, ancestorDirs(file.root, path)...)
		}
		ordered = append(ordered, path)
	}
	res := s.set.Follow(ordered)
	added := make(map[string]struct{}, len(res.Added))
	for _, p := range res.Added {
		added[p] = struct{}{}
	}
	for path, targets := range s.files {
		_, wasAdded := added[path]
		_, pathHeard := changed[path]
		prevTargets := prev[path]
		for file := range targets {
			dirHeard := false
			for _, dir := range ancestorDirs(file.root, path) {
				if _, ok := changed[dir]; ok {
					dirHeard = true
					break
				}
			}
			if _, wasShown := prevTargets[file]; wasAdded || pathHeard || dirHeard || !wasShown {
				s.notify(ctx, file.root, file.rel)
			}
		}
	}
}

// ancestorDirs returns every folder from root down to filePath's parent,
// inclusive, in outside-in order.
func ancestorDirs(root, filePath string) []string {
	cleanRoot := filepath.Clean(root)
	dir := filepath.Dir(filepath.Clean(filePath))
	rel, err := filepath.Rel(cleanRoot, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return []string{dir}
	}
	if rel == "." {
		return []string{cleanRoot}
	}
	parts := strings.Split(rel, string(filepath.Separator))
	dirs := make([]string, 0, len(parts)+1)
	cur := cleanRoot
	dirs = append(dirs, cur)
	for _, part := range parts {
		cur = filepath.Join(cur, part)
		dirs = append(dirs, cur)
	}
	return dirs
}

func (s *shownFiles) onScreen(ctx context.Context) map[string]map[shownFile]struct{} {
	files := make(map[string]map[shownFile]struct{})
	byDoc := make(map[shownDocKey]shownEntry)
	byDiff := make(map[shownDiffKey]shownEntry)
	addEntry := func(entry shownEntry) {
		targets := files[entry.path]
		if targets == nil {
			targets = make(map[shownFile]struct{})
			files[entry.path] = targets
		}
		targets[entry.file] = struct{}{}
	}
	keepDoc := func(key shownDocKey) {
		if prev, ok := s.byDoc[key]; ok {
			addEntry(prev)
			byDoc[key] = prev
		}
	}
	keepDiff := func(key shownDiffKey) {
		if prev, ok := s.byDiff[key]; ok {
			addEntry(prev)
			byDiff[key] = prev
		}
	}
	for projectID, reports := range s.views.Live() {
		// A document can move between reads. Every window in this pass
		// must use the same observation, including a failed one.
		docs := make(map[shownDocKey]struct{})
		diffs := make(map[shownDiffKey]struct{})
		for _, report := range reports {
			if editor := report.View.Editor; editor != nil && s.documents != nil {
				docs[shownDocKey{projectID: projectID, docID: editor.DocumentID}] = struct{}{}
			}
			// A worker's own changes to its files announce themselves.
			if diff := report.View.Diff; diff != nil && diff.WorkspaceKey == "" {
				diffs[shownDiffKey{projectID: projectID, rootID: diff.RootID, rel: diff.Path}] = struct{}{}
			}
		}
		p, err := s.projects.Get(ctx, projectID)
		if err != nil {
			if !errors.Is(err, project.ErrNotFound) {
				for key := range docs {
					keepDoc(key)
				}
				for key := range diffs {
					keepDiff(key)
				}
			}
			continue
		}
		if p == nil {
			continue
		}
		resolve := func(rootID, rel string) (shownEntry, bool) {
			for _, root := range p.Roots {
				if root.ID == rootID {
					return shownEntry{
						path: filepath.Join(root.Path, filepath.FromSlash(rel)),
						file: shownFile{root: root.Path, rel: rel},
					}, true
				}
			}
			return shownEntry{}, false
		}
		for key := range docs {
			d, err := s.documents.CurrentSnapshot(ctx, projectID, key.docID)
			if err != nil {
				if !errors.Is(err, editordoc.ErrNotFound) {
					keepDoc(key)
				}
				continue
			}
			if d.BranchID == p.BranchForRoot(d.RootID) {
				if entry, ok := resolve(d.RootID, d.Path); ok {
					addEntry(entry)
					byDoc[key] = entry
				}
			}
		}
		for key := range diffs {
			if entry, ok := resolve(key.rootID, key.rel); ok {
				addEntry(entry)
				byDiff[key] = entry
			}
		}
	}
	s.byDoc = byDoc
	s.byDiff = byDiff
	return files
}
