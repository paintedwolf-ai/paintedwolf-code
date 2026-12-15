package survey

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/howl/graph"
	"github.com/lycaon/lycaon/internal/textfile"
)

type historyView struct {
	*DatabaseView
	tree    *git.LocalTree
	live    *DatabaseView
	release func()
}

func (v *DatabaseView) Base(ctx context.Context) (graph.View, error) {
	if err := v.Validate(ctx); err != nil {
		return nil, err
	}
	if v.history != nil {
		return v.history, v.history.Validate(ctx)
	}
	if v.Memory == nil || v.Boundary.AssertReadScope(ctx, v.Root.Path, ".git", v.Tools.ProfileID()) != nil {
		return nil, errors.New("repository history unavailable")
	}
	release, err := v.Memory.Reserve(ctx, 5*graph.MaxFileBytes)
	if err != nil {
		return nil, err
	}
	tree, err := git.OpenLocalTree(v.Root.Path, graph.MaxFileBytes)
	if err != nil {
		release()
		return nil, err
	}
	v.ensureScope()
	base := *v
	base.IdentityValue.SnapshotID = tree.Revision()
	base.files = nil
	base.narrow = nil
	base.draftsAtPin = nil
	base.loaded = false
	base.index = nil
	base.indexErr = nil
	v.history = &historyView{DatabaseView: &base, tree: tree, live: v, release: release}
	return v.history, nil
}

func (b *historyView) Validate(ctx context.Context) error {
	if err := b.live.Validate(ctx); err != nil {
		return err
	}
	if !b.tree.Current() {
		return graph.ErrRevoked
	}
	return nil
}

func (b *historyView) Files(ctx context.Context) ([]graph.File, error) {
	if b.files != nil {
		return b.inventory(ctx)
	}
	b.files = map[string]databaseCapture{}
	var files []graph.File
	partial := false
	allow := func(name string, dir bool) bool {
		if dir {
			return !strings.HasPrefix(name, ".") && !strings.Contains(name, "/.") && (b.Scope.Filter == nil || b.Scope.Filter(name, true)) && admitsCatalogEntry(b.ignored, name, true)
		}
		if !b.acceptsSource(name) {
			return false
		}
		if b.Boundary.AssertReadScope(ctx, b.Root.Path, name, b.Tools.ProfileID()) != nil {
			partial = true
			return false
		}
		return true
	}
	err := b.tree.Walk(ctx, graph.MaxFiles*4, allow, func(name string, raw []byte) error {
		if _, dup := b.files[name]; dup || len(files) >= graph.MaxFiles {
			return graph.ErrLimit
		}
		text, _, err := textfile.Decode(raw, textfile.LimitsForRaw(graph.MaxFileBytes))
		if err != nil || len(text) > graph.MaxFileBytes {
			return graph.ErrLimit
		}
		release, err := b.Memory.ReserveProgramState(ctx, int64(len(text)))
		if err != nil {
			return err
		}
		file := databaseFile(name, text)
		b.files[name] = databaseCapture{file, text, release}
		files = append(files, file)
		return nil
	})
	return b.remember(ctx, files, partial || err != nil)
}

// Never inherit live path resolution through the embedded view.
func (b *historyView) FilesAt(ctx context.Context, path string) ([]graph.File, error) {
	files, err := b.Files(ctx)
	for _, f := range files {
		if f.Path == path {
			return []graph.File{f}, err
		}
	}
	return nil, err
}
