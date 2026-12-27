package sourceapi

import (
	"context"
	"maps"
	"path/filepath"
	"sync"

	"github.com/lycaon/lycaon/internal/api/taskgroup"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/pathnotice"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/viewstate"
)

// shownFiles hears from the kernel when a file on someone's screen changes and
// reports it as the file watcher would, so the screen stays right when macOS
// loses the watcher's event.
type shownFiles struct {
	documents  *editordoc.Service
	projects   project.Registry
	views      *viewstate.Service
	background *taskgroup.Group
	set        *pathnotice.Set

	// following is held while files are followed, never while mu is.
	following sync.Mutex
	files     map[string]shownFile

	mu       sync.Mutex
	changed  map[string]struct{}
	settling bool
}

type shownFile struct{ root, rel string }

func newShownFiles(documents *editordoc.Service, projects project.Registry, views *viewstate.Service, background *taskgroup.Group) *shownFiles {
	s := &shownFiles{documents: documents, projects: projects, views: views, background: background, changed: make(map[string]struct{})}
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
		prev := s.files
		s.files = s.onScreen(ctx)
		s.follow(ctx, prev)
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
		s.follow(ctx, s.files)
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

// follow requires s.following. Each file is followed before it is reported, so
// whoever reads it then has not missed a later change. The folder announces
// another file that takes the name. A path entering s.files is reported once
// even when Arm fails (for example, when already deleted), while renewals of a
// path already in prev are not re-reported.
func (s *shownFiles) follow(ctx context.Context, prev map[string]shownFile) {
	if ctx.Err() != nil {
		return
	}
	s.mu.Lock()
	changed := maps.Clone(s.changed)
	clear(s.changed)
	s.mu.Unlock()
	for path, file := range s.files {
		_, _ = s.set.Arm(filepath.Dir(path))
		added, _ := s.set.Arm(path)
		_, wasShown := prev[path]
		if _, heard := changed[path]; added || heard || !wasShown {
			repochange.NotifyWorktreeDebounced(ctx, file.root, []string{file.rel}, repochange.SourceWatcher)
		}
	}
	s.set.Keep()
}

func (s *shownFiles) onScreen(ctx context.Context) map[string]shownFile {
	files := make(map[string]shownFile)
	for projectID, reports := range s.views.Live() {
		p, err := s.projects.Get(ctx, projectID)
		if err != nil || p == nil {
			continue
		}
		add := func(rootID, rel string) {
			for _, root := range p.Roots {
				if root.ID == rootID {
					files[filepath.Join(root.Path, filepath.FromSlash(rel))] = shownFile{root.Path, rel}
				}
			}
		}
		for _, report := range reports {
			if editor := report.View.Editor; editor != nil && s.documents != nil {
				d, err := s.documents.CurrentSnapshot(ctx, projectID, editor.DocumentID)
				if err == nil && d.BranchID == p.BranchForRoot(d.RootID) {
					add(d.RootID, d.Path)
				}
			}
			// A worker's own changes to its files announce themselves.
			if diff := report.View.Diff; diff != nil && diff.WorkspaceKey == "" {
				add(diff.RootID, diff.Path)
			}
		}
	}
	return files
}
