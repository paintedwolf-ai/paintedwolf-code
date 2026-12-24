package survey

import (
	"context"
	"errors"
	"strings"

	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/textfile"
)

type historyView struct {
	base    DatabaseView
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
	id := v.IdentityValue
	id.SnapshotID = tree.Revision()
	// The historical inventory owns only commit captures. Admission always
	// uses the current lease, without copying live editor and catalog handles.
	base := DatabaseView{IdentityValue: id}
	v.history = &historyView{base: base, tree: tree, live: v, release: release}
	return v.history, nil
}

func (b *historyView) Identity() graph.Identity { return b.base.IdentityValue }

// Captures belong only to the pinned commit. Do not inherit live module,
// nested history or overlay behavior from the backing inventory.
func (b *historyView) ValidateCapture(ctx context.Context, f graph.File) error {
	if b.live.history != b {
		return graph.ErrRevoked
	}
	return b.base.ValidateCapture(ctx, f)
}

func (b *historyView) Read(ctx context.Context, f graph.File) ([]byte, error) {
	if err := b.ValidateCapture(ctx, f); err != nil {
		return nil, err
	}
	return []byte(b.base.files[f.Path].text), nil
}

func (b *historyView) Validate(ctx context.Context) error {
	if b.live.history != b {
		return graph.ErrRevoked
	}
	if err := b.live.Validate(ctx); err != nil {
		return err
	}
	if !b.tree.Current() {
		return graph.ErrRevoked
	}
	return nil
}

func (b *historyView) Files(ctx context.Context) ([]graph.File, error) {
	if err := b.Validate(ctx); err != nil {
		return nil, err
	}
	v := b.live
	if b.base.files != nil {
		return b.base.inventory(ctx)
	}
	b.base.files = map[string]databaseCapture{}
	var files []graph.File
	partial := false
	allow := func(name string, dir bool) bool {
		if dir {
			return !strings.HasPrefix(name, ".") && !strings.Contains(name, "/.") && (v.Scope.Filter == nil || v.Scope.Filter(name, true)) && v.ignored.AdmitPath(name, true)
		}
		if !v.acceptsSource(name) {
			return false
		}
		if v.Boundary.AssertReadScope(ctx, v.Root.Path, name, v.Tools.ProfileID()) != nil {
			partial = true
			return false
		}
		return true
	}
	err := b.tree.Walk(ctx, graph.MaxFiles*4, allow, func(name string, raw []byte) error {
		if len(files) >= graph.MaxFiles {
			return graph.ErrLimit
		}
		if _, dup := b.base.files[name]; dup {
			partial = true
			return nil
		}
		text, readable := historyText(raw)
		if !readable {
			partial = true
			return nil
		}
		release, err := v.Memory.ReserveProgramState(ctx, int64(len(text)))
		if err != nil {
			return err
		}
		file := databaseFile(name, text)
		b.base.files[name] = databaseCapture{file, text, release}
		files = append(files, file)
		return nil
	}, func(string) { partial = true })
	return b.base.remember(ctx, files, partial || err != nil)
}

// Path lookup must use the historical inventory, including for new files.
// historyText is the text of a saved file, or false when it cannot be compared.
func historyText(raw []byte) (string, bool) {
	text, _, err := textfile.Decode(raw, textfile.LimitsForRaw(graph.MaxFileBytes))
	return text, err == nil && len(text) <= graph.MaxFileBytes
}

func (b *historyView) FilesAt(ctx context.Context, path string) ([]graph.File, error) {
	files, err := b.Files(ctx)
	for _, f := range files {
		if f.Path == path {
			return []graph.File{f}, err
		}
	}
	return nil, err
}
