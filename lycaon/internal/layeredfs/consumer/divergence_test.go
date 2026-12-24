package consumer_test

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/layeredfs/checkpoint"
	"github.com/lycaon/lycaon/internal/layeredfs/consumer"
	"github.com/lycaon/lycaon/internal/testutil"
)

func code(rel string) layeredfs.QualifiedPath {
	return layeredfs.QualifiedPath{RootID: "code", Rel: rel}
}

func newCore(t *testing.T, files map[string]string) (*layeredfs.Core, []layeredfs.RootSpec) {
	t.Helper()
	source := t.TempDir()
	for rel, content := range files {
		abs := filepath.Join(source, filepath.FromSlash(rel))
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(abs), 0o755))
		testutil.FailErr(t, "write", os.WriteFile(abs, []byte(content), 0o644))
	}
	roots := []layeredfs.RootSpec{{ID: "code", Label: "code", TrunkPath: source, IsPrimary: true}}
	core, err := layeredfs.New(layeredfs.Config{ViewID: "view", BackingDir: t.TempDir(), Roots: roots})
	testutil.FailErr(t, "new core", err)
	t.Cleanup(func() { _ = core.ReleaseView() })
	return core, roots
}

func write(t *testing.T, core *layeredfs.Core, rel, content string) {
	t.Helper()
	_, err := core.WriteFile(code(rel), []byte(content), 0o644)
	testutil.FailErr(t, "write "+rel, err)
}

func kinds(t *testing.T, eng *consumer.Engine, checkpointID string) map[string]consumer.DivergenceKind {
	t.Helper()
	entries, err := eng.Divergence(checkpointID)
	testutil.FailErr(t, "divergence", err)
	out := make(map[string]consumer.DivergenceKind, len(entries))
	for _, entry := range entries {
		out[entry.Path.Rel] = entry.Kind
	}
	return out
}

func TestDivergenceClassifiesEveryPrivateChange(t *testing.T) {
	core, _ := newCore(t, map[string]string{
		"pkg/api/keep.go":     "keep\n",
		"pkg/api/edited.go":   "before\n",
		"pkg/api/legacy.go":   "legacy\n",
		"pkg/api/old_name.go": "renamed\n",
		"pkg/sub/child.go":    "child\n",
	})
	write(t, core, "pkg/api/new.go", "created\n")
	write(t, core, "pkg/api/edited.go", "after\n")
	_, err := core.Mkdir(code(".lycaon-work"), 0o755)
	testutil.FailErr(t, "create the engine's folder", err)
	write(t, core, ".lycaon-work/upper", "internal\n")
	testutil.FailErr(t, "unlink", core.Unlink(code("pkg/api/legacy.go"), false))
	testutil.FailErr(t, "rename", core.Rename(code("pkg/api/old_name.go"), code("pkg/api/renamed.go")))
	testutil.FailErr(t, "unlink child", core.Unlink(code("pkg/sub/child.go"), false))
	testutil.FailErr(t, "unlink dir", core.Unlink(code("pkg/sub"), true))
	write(t, core, "pkg/sub", "a file replaces the directory\n")

	eng := consumer.NewEngine(consumer.EngineConfig{Core: core, MultiRoot: true})
	got := kinds(t, eng, "")
	for rel, want := range map[string]consumer.DivergenceKind{
		"pkg/api/new.go":     consumer.DivergenceAdded,
		"pkg/api/edited.go":  consumer.DivergenceModified,
		"pkg/api/legacy.go":  consumer.DivergenceDeleted,
		"pkg/api/renamed.go": consumer.DivergenceRenamed,
		"pkg/sub":            consumer.DivergenceReplacedDir,
	} {
		if got[rel] != want {
			t.Errorf("%s = %q, want %q", rel, got[rel], want)
		}
	}
	for _, rel := range []string{"pkg/api/keep.go", ".lycaon-work/upper"} {
		if kind, listed := got[rel]; listed {
			t.Errorf("%s is listed as %q", rel, kind)
		}
	}

	paths, err := eng.DivergenceRelativePaths()
	testutil.FailErr(t, "paths", err)
	if !slices.IsSorted(paths) || !slices.Contains(paths, "code/pkg/api/old_name.go") || !slices.Contains(paths, "code/pkg/api/renamed.go") {
		t.Fatalf("multi-root paths = %v", paths)
	}
}

func TestCheckpointDivergenceIgnoresLaterEdits(t *testing.T) {
	core, roots := newCore(t, map[string]string{"handler.go": "v0\n", "routes.go": "stable\n"})
	write(t, core, "handler.go", "v1\n")
	store, err := checkpoint.NewStore(t.TempDir())
	testutil.FailErr(t, "new store", err)
	publisher, err := checkpoint.NewPublisher(checkpoint.PublisherConfig{
		Core: core, Store: store, WorkerID: "w1", TaskID: "t1", ProjectID: "p1", SourceGeneration: "gen-1", SelectedRoots: roots,
	})
	testutil.FailErr(t, "new publisher", err)
	_, err = publisher.Publish(t.Context(), checkpoint.PublishRequest{CheckpointID: "ckpt-1", Trigger: checkpoint.TriggerExplicitCapture})
	testutil.FailErr(t, "publish", err)
	testutil.FailErr(t, "unlink", core.Unlink(code("routes.go"), false))

	eng := consumer.NewEngine(consumer.EngineConfig{Core: core, CheckpointStore: store})
	if got := kinds(t, eng, "ckpt-1"); len(got) != 1 || got["handler.go"] != consumer.DivergenceModified {
		t.Fatalf("checkpoint divergence = %v", got)
	}
	if got := kinds(t, eng, ""); len(got) != 2 || got["routes.go"] != consumer.DivergenceDeleted {
		t.Fatalf("live divergence = %v", got)
	}
	if _, err := consumer.NewEngine(consumer.EngineConfig{Core: core}).Divergence("ckpt-1"); !errors.Is(err, consumer.ErrCheckpointNotConfigured) {
		t.Fatalf("divergence without a store = %v", err)
	}
}

// countingLower is a base of one file whose directories must not be listed.
type countingLower struct{ listings atomic.Int64 }

func (l *countingLower) Lstat(rel string) (layeredfs.LowerEntry, error) {
	switch rel {
	case ".", "pkg":
		return layeredfs.LowerEntry{Kind: layeredfs.EntryDirectory, Mode: fs.ModeDir | 0o755, ModTime: time.Unix(1, 0), Dev: 1, Ino: 1}, nil
	}
	return layeredfs.LowerEntry{}, fs.ErrNotExist
}

func (l *countingLower) ReadDir(string) ([]layeredfs.LowerDirEntry, error) {
	l.listings.Add(1)
	return nil, nil
}

func (l *countingLower) OpenRead(string) (layeredfs.ReadSeekCloser, layeredfs.LowerEntry, error) {
	return nil, layeredfs.LowerEntry{}, fs.ErrNotExist
}
func (l *countingLower) Readlink(string) (string, error)             { return "", fs.ErrInvalid }
func (l *countingLower) ListXattr(string) (map[string][]byte, error) { return nil, nil }

func TestDivergenceNeverListsTheBase(t *testing.T) {
	core, _ := newCore(t, nil)
	lower := &countingLower{}
	testutil.FailErr(t, "register base", core.RegisterLowerProvider("code", lower))
	write(t, core, "pkg/added.go", "added\n")
	eng := consumer.NewEngine(consumer.EngineConfig{Core: core})
	if got := kinds(t, eng, ""); got["pkg/added.go"] != consumer.DivergenceAdded {
		t.Fatalf("divergence = %v", got)
	}
	if listings := lower.listings.Load(); listings != 0 {
		t.Fatalf("divergence listed %d base directories", listings)
	}
}
