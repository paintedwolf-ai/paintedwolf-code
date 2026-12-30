package survey

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"strings"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

type historyView struct {
	base           DatabaseView
	tree           *git.LocalTree
	live           *DatabaseView
	release        func()
	markers        map[string]graph.PackageMarker
	walkIncomplete bool
}

func (v *DatabaseView) Base(ctx context.Context) (graph.View, error) {
	if err := v.Validate(ctx); err != nil {
		return nil, err
	}
	if v.history != nil {
		return v.history, v.history.Validate(ctx)
	}
	if v.Boundary == nil {
		return nil, graph.ErrHistoryWithheld
	}
	if err := v.Boundary.AssertReadScope(ctx, v.Root.Path, ".git", v.Tools.ProfileID()); err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, err
		}
		return nil, errors.Join(graph.ErrHistoryWithheld, err)
	}
	if v.Memory == nil {
		return nil, workspace.ErrUnavailable
	}
	release, err := v.Memory.Reserve(ctx, 5*graph.MaxFileBytes)
	if err != nil {
		var limit *toolcontract.ProgramMemoryLimitError
		if errors.As(err, &limit) {
			return nil, errors.Join(graph.ErrLimit, err)
		}
		return nil, err
	}
	tree, err := git.OpenLocalTree(v.Root.Path, graph.MaxFileBytes)
	if err != nil {
		release()
		if errors.Is(err, git.ErrNoLocalHistory) {
			return nil, errors.Join(graph.ErrNoHistory, err)
		}
		if errors.Is(err, git.ErrLocalHistoryOutsideFolder) {
			return nil, errors.Join(graph.ErrHistoryOutsideFolder, err)
		}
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
	if err := b.Validate(ctx); err != nil {
		return nil, err
	}
	if err := b.live.Boundary.AssertReadScope(ctx, b.live.Root.Path, f.Path, b.live.Tools.ProfileID()); err != nil {
		return nil, classifyViewError(ctx, err)
	}
	pinned := b.base.files[f.Path]
	raw, err := b.tree.Blob(pinned.blobOID)
	if err != nil {
		return nil, classifyViewError(ctx, err)
	}
	text, _, decodeErr := textfile.Decode(raw, textfile.LimitsForRaw(graph.MaxFileBytes))
	if decodeErr != nil || len(text) > graph.MaxFileBytes {
		return nil, graph.ErrRevoked
	}
	if b.live.Memory != nil {
		release, err := b.live.Memory.ReserveProgramState(ctx, int64(len(text)))
		if err != nil {
			return nil, classifyViewError(ctx, err)
		}
		defer release()
	}
	if databaseFile(f.Path, text) != f {
		return nil, graph.ErrRevoked
	}
	return []byte(text), nil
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
	b.markers = map[string]graph.PackageMarker{}
	var files []graph.File
	partial := false
	allow := func(name string, dir bool) bool {
		if !v.admitsEntry(name, dir) {
			return false
		}
		if dir {
			return true
		}
		if !databaseLanguage(name) {
			return false
		}
		if path.Base(name) == "__init__.py" {
			if dir := path.Dir(name); dir != "." {
				b.markers[dir] = graph.PackageMarkerPresent
			}
		}
		if v.Boundary.AssertReadScope(ctx, v.Root.Path, name, v.Tools.ProfileID()) != nil {
			partial = true
			return false
		}
		return true
	}
	err := b.tree.Walk(ctx, graph.MaxFiles*4, allow, func(name string, oid plumbing.Hash, raw []byte) error {
		if _, dup := b.base.files[name]; dup || len(files) >= graph.MaxFiles {
			return graph.ErrLimit
		}
		text, _, decodeErr := textfile.Decode(raw, textfile.LimitsForRaw(graph.MaxFileBytes))
		if decodeErr != nil || len(text) > graph.MaxFileBytes {
			partial = true
			return nil //nolint:nilerr // skip oversized or undecodable blob and keep walking
		}
		file := databaseFile(name, text)
		release, err := v.Memory.ReserveProgramState(ctx, databaseIdentityBytes(file))
		if err != nil {
			return classifyViewError(ctx, err)
		}
		b.base.files[name] = databaseCapture{file: file, blobOID: oid, close: release}
		files = append(files, file)
		return nil
	})
	if errors.Is(err, git.ErrBlobTooLarge) {
		partial = true
		err = nil
	}
	b.walkIncomplete = err != nil
	return b.base.remember(ctx, files, partial || err != nil)
}

// PythonPackageMarker reports __init__.py presence from the pinned commit tree
// using the same visibility and observation rules as DatabaseView.
func (b *historyView) PythonPackageMarker(ctx context.Context, dir string) (graph.PackageMarker, error) {
	if err := b.Validate(ctx); err != nil {
		return graph.PackageMarkerUnknown, err
	}
	if !fs.ValidPath(dir) || dir == "." || strings.ContainsAny(dir, "\\\x00") {
		return graph.PackageMarkerUnknown, graph.ErrRevoked
	}
	if b.base.files == nil {
		if _, err := b.Files(ctx); err != nil && !errors.Is(err, graph.ErrInventoryPartial) {
			return graph.PackageMarkerUnknown, err
		}
	}
	marker := dir + "/__init__.py"
	if b.live.Scope.Filter != nil && !b.live.Scope.Filter(marker, false) {
		return graph.PackageMarkerUnknown, nil
	}
	if state, ok := b.markers[dir]; ok {
		return state, nil
	}
	if b.walkIncomplete {
		return graph.PackageMarkerUnknown, nil
	}
	return graph.PackageMarkerAbsent, nil
}

// Path lookup must use the historical inventory, including for new files.
func (b *historyView) FilesAt(ctx context.Context, path string) ([]graph.File, error) {
	files, err := b.Files(ctx)
	for _, f := range files {
		if f.Path == path {
			return []graph.File{f}, err
		}
	}
	return nil, err
}
