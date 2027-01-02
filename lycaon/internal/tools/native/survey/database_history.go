package survey

import (
	"context"
	"errors"
	"io/fs"
	"path"
	"strings"

	"github.com/lycaon/lycaon/internal/filekind"
	"github.com/lycaon/lycaon/internal/git"
	"github.com/lycaon/lycaon/internal/howl/workspace"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

type historyView struct {
	base DatabaseView
	live *DatabaseView
	// tree is held like text. It reopens only at the pinned revision.
	tree    *git.LocalTree
	release func()
	walking bool
}

func (v *DatabaseView) Base(ctx context.Context, reads graph.Reads) (graph.View, error) {
	v.reads = reads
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
	// Objects are listed here, once. Only what can be read again outlives this
	// call, so nothing is taken from the working account of later queries.
	scratch, err := v.Memory.Reserve(ctx, 5*graph.MaxFileBytes)
	if err != nil {
		var limit *toolcontract.ProgramMemoryLimitError
		if errors.As(err, &limit) {
			return nil, errors.Join(graph.ErrLimit, err)
		}
		return nil, err
	}
	defer scratch()
	h := v.heldText()
	h.mu.Lock()
	defer h.mu.Unlock()
	b := &historyView{live: v}
	if err := b.open(ctx); err != nil {
		if errors.Is(err, git.ErrNoLocalHistory) {
			return nil, errors.Join(graph.ErrNoHistory, err)
		}
		if errors.Is(err, git.ErrLocalHistoryOutsideFolder) {
			return nil, errors.Join(graph.ErrHistoryOutsideFolder, err)
		}
		var limit *toolcontract.ProgramMemoryLimitError
		if errors.As(err, &limit) {
			return nil, errors.Join(graph.ErrLimit, err)
		}
		return nil, err
	}
	v.ensureScope()
	// The historical inventory owns only commit captures. Admission always
	// uses the current lease, without copying live editor and catalog handles.
	// OpenTextFile is intentionally omitted so text-table reads against a
	// historical view refuse with graph.ErrTextUnavailable instead of
	// returning a silent empty answer.
	b.base = DatabaseView{IdentityValue: v.IdentityValue, held: h}
	b.base.IdentityValue.SnapshotID = b.tree.Revision()
	v.history = b
	h.others = append(h.others, b.forget)
	b.list(ctx)
	return b, nil
}

// open holds the pinned tree. Callers hold the text lock.
func (b *historyView) PythonPackageMarker(ctx context.Context, dir string) (graph.PackageMarker, error) {
	if err := b.Validate(ctx); err != nil {
		return graph.PackageMarkerUnknown, err
	}
	if !fs.ValidPath(dir) || dir == "." || strings.ContainsAny(dir, "\\\x00") {
		return graph.PackageMarkerUnknown, graph.ErrRevoked
	}
	marker := dir + "/__init__.py"
	if b.live.Scope.Filter != nil && !b.live.Scope.Filter(marker, false) {
		return graph.PackageMarkerUnknown, nil
	}
	if cap, ok := b.base.files[marker]; ok && cap != nil {
		return graph.PackageMarkerPresent, nil
	}
	if state, ok := b.base.markers[dir]; ok {
		return state, nil
	}
	return graph.PackageMarkerAbsent, nil
}

// open holds the pinned tree. Callers hold the text lock.
func (b *historyView) open(ctx context.Context) error {
	if b.tree != nil {
		return nil
	}
	var release func()
	err := b.live.heldText().room(func() (err error) {
		release, err = b.live.Memory.ReserveProgramState(ctx, git.LocalTreeCacheBytes)
		return err
	})
	if err != nil {
		return err
	}
	tree, err := git.OpenLocalTree(b.live.Root.Path, graph.MaxFileBytes)
	if err != nil {
		release()
		return err
	}
	b.tree, b.release = tree, release
	if pinned := b.base.IdentityValue.SnapshotID; pinned != "" && tree.Revision() != pinned {
		b.forget()
		return graph.ErrRevoked
	}
	return nil
}

func (b *historyView) forget() bool {
	if b.tree == nil || b.walking {
		return false
	}
	_ = b.tree.Close()
	b.release()
	b.tree, b.release = nil, nil
	return true
}

func (b *historyView) close() {
	h := b.live.heldText()
	b.live.history = nil
	h.drop(b.base.files)
	h.mu.Lock()
	defer h.mu.Unlock()
	b.forget()
	h.others = nil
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
	if b.live.history != b {
		return nil, graph.ErrRevoked
	}
	if err := b.base.ValidateCapture(ctx, f); err != nil {
		return nil, err
	}
	text, _, err := b.load(ctx, b.base.files[f.Path])
	return []byte(text), err
}

func (b *historyView) Header(ctx context.Context, f graph.File) ([]byte, error) {
	if b.live.history != b {
		return nil, graph.ErrRevoked
	}
	data, err := b.Read(ctx, f)
	return data[:min(len(data), graph.MaxHeaderBytes)], err
}

func (b *historyView) load(ctx context.Context, item *databaseCapture) (string, []byte, error) {
	return b.live.heldText().load(ctx, item, func() (*databaseCapture, error) {
		if err := b.open(ctx); err != nil {
			return nil, err
		}
		b.walking = true
		defer func() { b.walking = false }()
		raw, err := b.tree.Blob(item.blob)
		if err != nil {
			return nil, err
		}
		return b.capture(ctx, item.file.Path, item.blob, raw)
	})
}

// capture decodes one committed file. Callers hold the text lock and the
// working memory for it.
func (b *historyView) capture(ctx context.Context, name, blob string, raw []byte) (*databaseCapture, error) {
	text, _, err := textfile.Decode(raw, textfile.LimitsForRaw(graph.MaxFileBytes))
	if err != nil || len(text) > graph.MaxFileBytes {
		return nil, graph.ErrLimit
	}
	item := &databaseCapture{file: databaseFile(ctx, name, text), text: text, blob: blob, work: 5*int64(len(raw)) + 64<<10}
	return item, b.live.heldText().room(func() (err error) {
		item.close, err = b.live.Memory.ReserveProgramState(ctx, int64(len(text)))
		return err
	})
}

func (b *historyView) Validate(ctx context.Context) error {
	if b.live.history != b {
		return graph.ErrRevoked
	}
	if err := b.live.Validate(ctx); err != nil {
		return err
	}
	h := b.live.heldText()
	h.mu.Lock()
	defer h.mu.Unlock()
	if err := b.open(ctx); err != nil {
		return err
	}
	if !b.tree.Current() {
		return graph.ErrRevoked
	}
	return nil
}

// Files lists the commit as Base filtered it.
func (b *historyView) Files(ctx context.Context, _ graph.Reads) ([]graph.File, error) {
	if err := b.Validate(ctx); err != nil {
		return nil, err
	}
	return b.base.inventory(ctx)
}

// list pins the commit's sources. What it could not read leaves the inventory
// partial.
func (b *historyView) list(ctx context.Context) {
	v := b.live
	b.base.files = map[string]*databaseCapture{}
	b.base.markers = map[string]graph.PackageMarker{}
	b.walking = true
	defer func() { b.walking = false }()
	var files []graph.File
	partial := false
	allow := func(name string, dir bool) bool {
		if !v.admits(scanSelection{}, name, dir) {
			return false
		}
		if !dir && path.Base(name) == "__init__.py" {
			if d := path.Dir(name); d != "." && d != "/" {
				b.base.markers[d] = graph.PackageMarkerPresent
			}
		}
		states := v.reads(name)
		if dir || !states && filekind.GrammarForPath(name) != nil {
			return dir
		}
		if v.Boundary.AssertReadScope(ctx, v.Root.Path, name, v.Tools.ProfileID()) != nil {
			partial = partial || states
			return false
		}
		if v.admitText(name) != nil {
			partial = true
			return false
		}
		return true
	}
	err := b.tree.Walk(ctx, graph.MaxFiles*4, allow, func(name, blob string) error {
		stated := v.reads(name)
		if size, err := b.tree.BlobSize(blob); err != nil || size > graph.MaxFileBytes {
			if err != nil {
				return err
			}
			if stated {
				partial = true
			}
			return nil
		}
		raw, err := b.tree.Blob(blob)
		if err != nil {
			return err
		}
		if !stated && filekind.Language(ctx, filekind.DetectReq{Filename: name, HeadSample: raw}) == "" {
			return nil
		}
		if _, dup := b.base.files[name]; dup || len(files) >= graph.MaxFiles {
			return graph.ErrLimit
		}
		item, err := b.capture(ctx, name, blob, raw)
		if err != nil {
			return err
		}
		v.heldText().keep(item)
		b.base.files[name] = item
		files = append(files, item.file)
		return nil
	}, func(string) { partial = true })
	_, _ = b.base.remember(ctx, files, partial || err != nil)
}

// Lists is true for every path, since FilesAt answers from the listing.
func (b *historyView) Lists(string) bool { return true }

// Path lookup must use the historical inventory, including for new files.
func (b *historyView) FilesAt(ctx context.Context, reads graph.Reads, paths ...string) ([]graph.File, error) {
	files, err := b.Files(ctx, reads)
	return graph.SelectFiles(files, paths), err
}
