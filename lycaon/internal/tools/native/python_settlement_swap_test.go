package native

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"math/rand"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func newTestPythonOverlay(t *testing.T, dir string, tctx tools.ToolContext) *pythondocuments.OverlayAdapter {
	t.Helper()
	return newTestPythonOverlayWithDeps(t, dir, tctx, nil, nil)
}

func newTestPythonOverlayWithDeps(
	t *testing.T,
	dir string,
	tctx tools.ToolContext,
	editor pythondocuments.EditorBridge,
	wrapDoor func(pythondocuments.MutationDoor) pythondocuments.MutationDoor,
) *pythondocuments.OverlayAdapter {
	t.Helper()
	roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
	var door pythondocuments.MutationDoor = NewPythonMutationDoor(tctx, roots)
	if wrapDoor != nil {
		door = wrapDoor(door)
	}
	store := pythondocuments.NewHostDocumentStore(roots, editor, door)
	return pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "exec-swap",
		Store:       store,
		Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "workspace", Default: true}},
	})
}

func overlayWriteFile(t *testing.T, ctx context.Context, overlay *pythondocuments.OverlayAdapter, rel string, data []byte, flags pythonruntime.OpenFlags) {
	t.Helper()
	f, errno := overlay.Open(ctx, pythonruntime.OpenRequest{Path: rel, Flags: flags})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("open %s: %v", rel, errno)
	}
	if _, werr := f.Write(data); werr != pythonruntime.ErrnoSuccess {
		t.Fatalf("write %s: %v", rel, werr)
	}
	_ = f.Close()
}

func assertDiskFile(t *testing.T, dir, rel, want string) {
	t.Helper()
	got, err := os.ReadFile(filepath.Join(dir, filepath.FromSlash(rel)))
	testutil.FailErr(t, "read "+rel, err)
	if string(got) != want {
		t.Fatalf("%s = %q, want %q", rel, got, want)
	}
}

func assertDiskAbsent(t *testing.T, dir, rel string) {
	t.Helper()
	if _, err := os.Stat(filepath.Join(dir, filepath.FromSlash(rel))); !os.IsNotExist(err) {
		t.Fatalf("expected %s absent, stat err = %v", rel, err)
	}
}

func collectAllDiskFileContents(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = string(data)
		return nil
	})
	testutil.FailErr(t, "walk workspace", err)
	return out
}

func assertAllContentsPresent(t *testing.T, files map[string]string, required []string) {
	t.Helper()
	have := make(map[string]bool, len(files))
	for _, body := range files {
		have[body] = true
	}
	for _, want := range required {
		if !have[want] {
			t.Fatalf("lost content %q; disk files = %+v", want, files)
		}
	}
}

func TestPythonMutationDoorSwapFiles(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha\n"), 0o644))
	testutil.FailErr(t, "seed b.txt", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("beta\n"), 0o644))

	recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
	tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
	tctx.Source.SourceLedger = recLedger

	overlay := newTestPythonOverlay(t, dir, tctx)
	ctx := context.Background()

	if errno := overlay.Rename(ctx, "a.txt", "tmp.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename a.txt -> tmp.txt: %v", errno)
	}
	if errno := overlay.Rename(ctx, "b.txt", "a.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename b.txt -> a.txt: %v", errno)
	}
	if errno := overlay.Rename(ctx, "tmp.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename tmp.txt -> b.txt: %v", errno)
	}

	report, err := overlay.Settle(ctx, true)
	testutil.FailErr(t, "settle swap", err)
	if !report.CleanCompletion {
		t.Fatalf("expected clean completion, got %+v", report)
	}

	assertDiskFile(t, dir, "a.txt", "beta\n")
	assertDiskFile(t, dir, "b.txt", "alpha\n")
	assertDiskAbsent(t, dir, "tmp.txt")
}

func TestPythonMutationDoorRenameRefillAndAppend(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("original-a\n"), 0o644))

	recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
	tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
	tctx.Source.SourceLedger = recLedger

	overlay := newTestPythonOverlay(t, dir, tctx)
	ctx := context.Background()

	if errno := overlay.Rename(ctx, "a.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename a.txt -> b.txt: %v", errno)
	}
	overlayWriteFile(t, ctx, overlay, "a.txt", []byte("new-a\n"), pythonruntime.OpenWrite|pythonruntime.OpenCreate|pythonruntime.OpenTruncate)
	overlayWriteFile(t, ctx, overlay, "b.txt", []byte("appended-line\n"), pythonruntime.OpenWrite|pythonruntime.OpenAppend)

	report, err := overlay.Settle(ctx, true)
	testutil.FailErr(t, "settle rename-refill-append", err)
	if !report.CleanCompletion {
		t.Fatalf("expected clean completion, got %+v", report)
	}

	assertDiskFile(t, dir, "a.txt", "new-a\n")
	assertDiskFile(t, dir, "b.txt", "original-a\nappended-line\n")
}

func TestPythonMutationDoorRingOfThreeFiles(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("A\n"), 0o644))
	testutil.FailErr(t, "seed b.txt", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("B\n"), 0o644))
	testutil.FailErr(t, "seed c.txt", os.WriteFile(filepath.Join(dir, "c.txt"), []byte("C\n"), 0o644))

	recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
	tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
	tctx.Source.SourceLedger = recLedger

	overlay := newTestPythonOverlay(t, dir, tctx)
	ctx := context.Background()

	if errno := overlay.Rename(ctx, "a.txt", "tmp.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename a -> tmp: %v", errno)
	}
	if errno := overlay.Rename(ctx, "b.txt", "a.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename b -> a: %v", errno)
	}
	if errno := overlay.Rename(ctx, "c.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename c -> b: %v", errno)
	}
	if errno := overlay.Rename(ctx, "tmp.txt", "c.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename tmp -> c: %v", errno)
	}

	report, err := overlay.Settle(ctx, true)
	testutil.FailErr(t, "settle ring of three", err)
	if !report.CleanCompletion {
		t.Fatalf("expected clean completion, got %+v", report)
	}

	assertDiskFile(t, dir, "a.txt", "B\n")
	assertDiskFile(t, dir, "b.txt", "C\n")
	assertDiskFile(t, dir, "c.txt", "A\n")
	assertDiskAbsent(t, dir, "tmp.txt")
}

func TestPythonMutationDoorSwapFolders(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "mkdir dirA", os.MkdirAll(filepath.Join(dir, "dirA"), 0o755))
	testutil.FailErr(t, "mkdir dirB", os.MkdirAll(filepath.Join(dir, "dirB"), 0o755))
	testutil.FailErr(t, "seed dirA/one.txt", os.WriteFile(filepath.Join(dir, "dirA", "one.txt"), []byte("from-A\n"), 0o644))
	testutil.FailErr(t, "seed dirB/two.txt", os.WriteFile(filepath.Join(dir, "dirB", "two.txt"), []byte("from-B\n"), 0o644))

	recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
	tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
	tctx.Source.SourceLedger = recLedger

	overlay := newTestPythonOverlay(t, dir, tctx)
	ctx := context.Background()

	if errno := overlay.Rename(ctx, "dirA", "tmpDir"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename dirA -> tmpDir: %v", errno)
	}
	if errno := overlay.Rename(ctx, "dirB", "dirA"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename dirB -> dirA: %v", errno)
	}
	if errno := overlay.Rename(ctx, "tmpDir", "dirB"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename tmpDir -> dirB: %v", errno)
	}

	report, err := overlay.Settle(ctx, true)
	testutil.FailErr(t, "settle folder swap", err)
	if !report.CleanCompletion {
		t.Fatalf("expected clean completion, got %+v", report)
	}

	assertDiskFile(t, dir, "dirA/two.txt", "from-B\n")
	assertDiskFile(t, dir, "dirB/one.txt", "from-A\n")
	assertDiskAbsent(t, dir, "tmpDir")
	assertDiskAbsent(t, dir, "dirA/one.txt")
	assertDiskAbsent(t, dir, "dirB/two.txt")
}

func TestPythonMutationDoorSwapWithOneFileChanged(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha\n"), 0o644))
	testutil.FailErr(t, "seed b.txt", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("beta\n"), 0o644))

	recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
	tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
	tctx.Source.SourceLedger = recLedger

	overlay := newTestPythonOverlay(t, dir, tctx)
	ctx := context.Background()

	if errno := overlay.Rename(ctx, "a.txt", "tmp.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename a -> tmp: %v", errno)
	}
	if errno := overlay.Rename(ctx, "b.txt", "a.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename b -> a: %v", errno)
	}
	if errno := overlay.Rename(ctx, "tmp.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename tmp -> b: %v", errno)
	}
	overlayWriteFile(t, ctx, overlay, "b.txt", []byte("edited\n"), pythonruntime.OpenWrite|pythonruntime.OpenAppend)

	report, err := overlay.Settle(ctx, true)
	testutil.FailErr(t, "settle swap with change", err)
	if !report.CleanCompletion {
		t.Fatalf("expected clean completion, got %+v", report)
	}

	assertDiskFile(t, dir, "a.txt", "beta\n")
	assertDiskFile(t, dir, "b.txt", "alpha\nedited\n")
}

func TestPythonMutationDoorPlainRenameStaysRename(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "seed old.txt", os.WriteFile(filepath.Join(dir, "old.txt"), []byte("hello\n"), 0o644))

	recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
	tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
	tctx.Source.SourceLedger = recLedger

	overlay := newTestPythonOverlay(t, dir, tctx)
	ctx := context.Background()

	if errno := overlay.Rename(ctx, "old.txt", "new.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename old -> new: %v", errno)
	}

	report, err := overlay.Settle(ctx, true)
	testutil.FailErr(t, "settle plain rename", err)
	if !report.CleanCompletion {
		t.Fatalf("expected clean completion, got %+v", report)
	}

	assertDiskFile(t, dir, "new.txt", "hello\n")
	assertDiskAbsent(t, dir, "old.txt")

	records := recLedger.Records()
	if len(records) != 1 || records[0].Op != api.SourceChangeOpRename {
		t.Fatalf("expected single rename ledger record, got %+v", records)
	}
}

type swapTestEditorBridge struct {
	mu     sync.Mutex
	drafts map[string]pythondocuments.EditorDraft
	dir    string
}

func (b *swapTestEditorBridge) CaptureDraft(_ context.Context, rootID, branch, relPath string) (pythondocuments.EditorDraft, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	d, ok := b.drafts[rootID+"/"+branch+"/"+relPath]
	if !ok {
		return pythondocuments.EditorDraft{}, false, nil
	}
	d.Bytes = append([]byte(nil), d.Bytes...)
	return d, true, nil
}

func (b *swapTestEditorBridge) PublishDraft(
	_ context.Context,
	rootID, branch, relPath string,
	baseRev pythondocuments.DocumentRevision,
	data []byte,
) (pythondocuments.DocumentRevision, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	key := rootID + "/" + branch + "/" + relPath
	d, ok := b.drafts[key]
	if !ok {
		return pythondocuments.DocumentRevision{}, false, nil
	}
	if baseRev.DocumentRevision != "" && baseRev.DocumentRevision != d.Revision {
		return pythondocuments.DocumentRevision{}, true, &pythondocuments.RevisionConflictError{
			Conflict: pythonruntime.RevisionConflict{
				Target:           pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: rootID, Branch: branch, RelPath: relPath},
				ExpectedRevision: baseRev.Identity(),
				ActualRevision:   d.Revision,
			},
		}
	}
	d.Bytes = append([]byte(nil), data...)
	d.Revision += "+1"
	d.Dirty = true
	b.drafts[key] = d
	if b.dir != "" {
		_ = os.WriteFile(filepath.Join(b.dir, filepath.FromSlash(relPath)), data, 0o644)
	}
	return pythondocuments.DocumentRevision{
		RootID:           rootID,
		Branch:           branch,
		DocumentID:       d.DocumentID,
		DocumentRevision: d.Revision,
		DiskSHA256:       pythondocuments.SHA256Hex(data),
		UnsavedDraft:     true,
	}, true, nil
}

func TestPythonMutationDoorSwapWithFileOpenInEditor(t *testing.T) {
	dir := t.TempDir()
	savedA := []byte("saved-a\n")
	unsavedA := []byte("unsaved-editor-a\n")
	testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(dir, "a.txt"), savedA, 0o644))
	testutil.FailErr(t, "seed b.txt", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("beta\n"), 0o644))

	editor := &swapTestEditorBridge{
		dir: dir,
		drafts: map[string]pythondocuments.EditorDraft{
			"r1//a.txt": {
				DocumentID: "doc-a",
				Revision:   "5",
				Bytes:      unsavedA,
				BaseSHA256: pythondocuments.SHA256Hex(savedA),
				Dirty:      true,
			},
		},
	}

	recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
	tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
	tctx.Source.SourceLedger = recLedger

	overlay := newTestPythonOverlayWithDeps(t, dir, tctx, editor, nil)
	ctx := context.Background()

	if errno := overlay.Rename(ctx, "a.txt", "tmp.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename a -> tmp: %v", errno)
	}
	if errno := overlay.Rename(ctx, "b.txt", "a.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename b -> a: %v", errno)
	}
	if errno := overlay.Rename(ctx, "tmp.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename tmp -> b: %v", errno)
	}

	report, err := overlay.Settle(ctx, true)
	testutil.FailErr(t, "settle swap with open editor doc", err)
	if !report.CleanCompletion {
		t.Fatalf("expected clean completion, got %+v", report)
	}

	if got := string(editor.drafts["r1//a.txt"].Bytes); got != "beta\n" {
		t.Fatalf("editor draft a.txt = %q, want %q", got, "beta\n")
	}
	assertDiskFile(t, dir, "a.txt", "beta\n")
	assertDiskFile(t, dir, "b.txt", string(unsavedA))
}

type failOnStepDoor struct {
	inner      pythondocuments.MutationDoor
	failAtCall int // 1-indexed
	calls      int
}

var errInjectedStepFailure = errors.New("injected step failure")

func (d *failOnStepDoor) next() error {
	d.calls++
	if d.calls == d.failAtCall {
		return errInjectedStepFailure
	}
	return nil
}

func (d *failOnStepDoor) ApplyFile(ctx context.Context, req pythondocuments.PublishWriteRequest) (pythondocuments.PublishResult, error) {
	if err := d.next(); err != nil {
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged}, err
	}
	return d.inner.ApplyFile(ctx, req)
}

func (d *failOnStepDoor) RemovePath(ctx context.Context, req pythondocuments.PublishDeleteRequest) (pythondocuments.PublishResult, error) {
	if err := d.next(); err != nil {
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged}, err
	}
	return d.inner.RemovePath(ctx, req)
}

func (d *failOnStepDoor) RenamePath(ctx context.Context, req pythondocuments.PublishMoveRequest) (pythondocuments.PublishResult, error) {
	if err := d.next(); err != nil {
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged}, err
	}
	return d.inner.RenamePath(ctx, req)
}

func (d *failOnStepDoor) MkdirPath(ctx context.Context, req pythondocuments.PublishMkdirRequest) (pythondocuments.PublishResult, error) {
	if err := d.next(); err != nil {
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged}, err
	}
	return d.inner.MkdirPath(ctx, req)
}

func (d *failOnStepDoor) SetTimesPath(ctx context.Context, req pythondocuments.PublishSetTimesRequest) (pythondocuments.PublishResult, error) {
	if err := d.next(); err != nil {
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged}, err
	}
	return d.inner.SetTimesPath(ctx, req)
}

func TestPythonMutationDoorMidStepFailurePreservesAllContent(t *testing.T) {
	cases := []struct {
		name     string
		steps    int
		seed     func(t *testing.T, dir string)
		run      func(t *testing.T, ctx context.Context, overlay *pythondocuments.OverlayAdapter)
		required []string
	}{
		{
			name:  "swap two files",
			steps: 4,
			seed: func(t *testing.T, dir string) {
				testutil.FailErr(t, "seed a", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha\n"), 0o644))
				testutil.FailErr(t, "seed b", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("beta\n"), 0o644))
			},
			run: func(t *testing.T, ctx context.Context, overlay *pythondocuments.OverlayAdapter) {
				if errno := overlay.Rename(ctx, "a.txt", "tmp.txt"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("rename a->tmp: %v", errno)
				}
				if errno := overlay.Rename(ctx, "b.txt", "a.txt"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("rename b->a: %v", errno)
				}
				if errno := overlay.Rename(ctx, "tmp.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("rename tmp->b: %v", errno)
				}
			},
			required: []string{"alpha\n", "beta\n"},
		},
		{
			name:  "ring of three files",
			steps: 5,
			seed: func(t *testing.T, dir string) {
				testutil.FailErr(t, "seed a", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("A\n"), 0o644))
				testutil.FailErr(t, "seed b", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("B\n"), 0o644))
				testutil.FailErr(t, "seed c", os.WriteFile(filepath.Join(dir, "c.txt"), []byte("C\n"), 0o644))
			},
			run: func(t *testing.T, ctx context.Context, overlay *pythondocuments.OverlayAdapter) {
				for _, pair := range [][2]string{{"a.txt", "tmp.txt"}, {"b.txt", "a.txt"}, {"c.txt", "b.txt"}, {"tmp.txt", "c.txt"}} {
					if errno := overlay.Rename(ctx, pair[0], pair[1]); errno != pythonruntime.ErrnoSuccess {
						t.Fatalf("rename %s->%s: %v", pair[0], pair[1], errno)
					}
				}
			},
			required: []string{"A\n", "B\n", "C\n"},
		},
		{
			name:  "swap two folders",
			steps: 3,
			seed: func(t *testing.T, dir string) {
				testutil.FailErr(t, "mkdir dirA", os.MkdirAll(filepath.Join(dir, "dirA"), 0o755))
				testutil.FailErr(t, "mkdir dirB", os.MkdirAll(filepath.Join(dir, "dirB"), 0o755))
				testutil.FailErr(t, "seed dirA/one.txt", os.WriteFile(filepath.Join(dir, "dirA", "one.txt"), []byte("from-A\n"), 0o644))
				testutil.FailErr(t, "seed dirB/two.txt", os.WriteFile(filepath.Join(dir, "dirB", "two.txt"), []byte("from-B\n"), 0o644))
			},
			run: func(t *testing.T, ctx context.Context, overlay *pythondocuments.OverlayAdapter) {
				for _, pair := range [][2]string{{"dirA", "tmpDir"}, {"dirB", "dirA"}, {"tmpDir", "dirB"}} {
					if errno := overlay.Rename(ctx, pair[0], pair[1]); errno != pythonruntime.ErrnoSuccess {
						t.Fatalf("rename %s->%s: %v", pair[0], pair[1], errno)
					}
				}
			},
			required: []string{"from-A\n", "from-B\n"},
		},
		{
			name:  "rename refill and append",
			steps: 2,
			seed: func(t *testing.T, dir string) {
				testutil.FailErr(t, "seed a", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("original-a\n"), 0o644))
			},
			run: func(t *testing.T, ctx context.Context, overlay *pythondocuments.OverlayAdapter) {
				if errno := overlay.Rename(ctx, "a.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("rename a->b: %v", errno)
				}
				overlayWriteFile(t, ctx, overlay, "a.txt", []byte("new-a\n"), pythonruntime.OpenWrite|pythonruntime.OpenCreate|pythonruntime.OpenTruncate)
				overlayWriteFile(t, ctx, overlay, "b.txt", []byte("more\n"), pythonruntime.OpenWrite|pythonruntime.OpenAppend)
			},
			required: []string{"original-a\n"},
		},
	}

	for _, tc := range cases {
		for failStep := 1; failStep <= tc.steps; failStep++ {
			t.Run(fmt.Sprintf("%s/fail_step_%d", tc.name, failStep), func(t *testing.T) {
				dir := t.TempDir()
				tc.seed(t, dir)

				recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
				tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
				tctx.Source.SourceLedger = recLedger

				overlay := newTestPythonOverlayWithDeps(t, dir, tctx, nil, func(inner pythondocuments.MutationDoor) pythondocuments.MutationDoor {
					return &failOnStepDoor{inner: inner, failAtCall: failStep}
				})
				ctx := context.Background()
				tc.run(t, ctx, overlay)

				_, err := overlay.Settle(ctx, true)
				if !errors.Is(err, errInjectedStepFailure) {
					t.Fatalf("expected injected failure at step %d, got %v", failStep, err)
				}

				files := collectAllDiskFileContents(t, dir)
				assertAllContentsPresent(t, files, tc.required)
			})
		}
	}
}

func TestPythonMutationDoorEndStateContentInvariant(t *testing.T) {
	type op struct {
		kind string // "rename", "write", "append", "unlink"
		a, b string
		body string
	}
	programs := []struct {
		name string
		seed map[string]string
		ops  []op
	}{
		{
			name: "swap and overwrite third",
			seed: map[string]string{"a.txt": "A", "b.txt": "B", "c.txt": "C"},
			ops: []op{
				{kind: "rename", a: "a.txt", b: "tmp.txt"},
				{kind: "rename", a: "b.txt", b: "a.txt"},
				{kind: "rename", a: "tmp.txt", b: "b.txt"},
				{kind: "write", a: "c.txt", body: "C2"},
			},
		},
		{
			name: "chain move and refill source",
			seed: map[string]string{"a.txt": "A", "b.txt": "B"},
			ops: []op{
				{kind: "rename", a: "b.txt", b: "c.txt"},
				{kind: "rename", a: "a.txt", b: "b.txt"},
				{kind: "write", a: "a.txt", body: "newA"},
				{kind: "append", a: "c.txt", body: "+"},
			},
		},
		{
			name: "rename back to self with edit",
			seed: map[string]string{"a.txt": "A"},
			ops: []op{
				{kind: "rename", a: "a.txt", b: "tmp.txt"},
				{kind: "append", a: "tmp.txt", body: "!"},
				{kind: "rename", a: "tmp.txt", b: "a.txt"},
			},
		},
		{
			name: "swap then delete unrelated",
			seed: map[string]string{"a.txt": "A", "b.txt": "B", "gone.txt": "X"},
			ops: []op{
				{kind: "unlink", a: "gone.txt"},
				{kind: "rename", a: "a.txt", b: "tmp.txt"},
				{kind: "rename", a: "b.txt", b: "a.txt"},
				{kind: "rename", a: "tmp.txt", b: "b.txt"},
			},
		},
	}

	for _, prog := range programs {
		t.Run(prog.name, func(t *testing.T) {
			dir := t.TempDir()
			expected := make(map[string]string, len(prog.seed))
			for rel, body := range prog.seed {
				testutil.FailErr(t, "seed "+rel, os.WriteFile(filepath.Join(dir, rel), []byte(body), 0o644))
				expected[rel] = body
			}

			recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
			tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
			tctx.Source.SourceLedger = recLedger
			overlay := newTestPythonOverlay(t, dir, tctx)
			ctx := context.Background()

			for _, step := range prog.ops {
				switch step.kind {
				case "rename":
					if errno := overlay.Rename(ctx, step.a, step.b); errno != pythonruntime.ErrnoSuccess {
						t.Fatalf("rename %s->%s: %v", step.a, step.b, errno)
					}
					expected[step.b] = expected[step.a]
					delete(expected, step.a)
				case "write":
					overlayWriteFile(t, ctx, overlay, step.a, []byte(step.body), pythonruntime.OpenWrite|pythonruntime.OpenCreate|pythonruntime.OpenTruncate)
					expected[step.a] = step.body
				case "append":
					overlayWriteFile(t, ctx, overlay, step.a, []byte(step.body), pythonruntime.OpenWrite|pythonruntime.OpenAppend)
					expected[step.a] += step.body
				case "unlink":
					if errno := overlay.Unlink(ctx, step.a); errno != pythonruntime.ErrnoSuccess {
						t.Fatalf("unlink %s: %v", step.a, errno)
					}
					delete(expected, step.a)
				}
			}

			report, err := overlay.Settle(ctx, true)
			testutil.FailErr(t, "settle "+prog.name, err)
			if !report.CleanCompletion {
				t.Fatalf("expected clean completion, got %+v", report)
			}

			got := collectAllDiskFileContents(t, dir)
			for rel := range got {
				if strings.HasPrefix(filepath.Base(rel), ".pw-settle-") {
					t.Fatalf("leftover staging file %s on disk", rel)
				}
			}
			if len(got) != len(expected) {
				t.Fatalf("disk files = %+v, want %+v", got, expected)
			}
			for rel, want := range expected {
				if got[rel] != want {
					t.Fatalf("disk[%s] = %q, want %q", rel, got[rel], want)
				}
			}
		})
	}
}

func TestPythonMutationDoorStagingStatErrorDoesNotHangOrMutate(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha\n"), 0o644))
	testutil.FailErr(t, "seed b.txt", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("beta\n"), 0o644))

	recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
	tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
	tctx.Source.SourceLedger = recLedger

	roots := []pythondocuments.HostRootConfig{{
		ID:  "r1",
		Dir: dir,
		AdmitPath: func(_ context.Context, rel string, _, _ bool) error {
			if strings.HasPrefix(filepath.Base(rel), ".pw-settle-") {
				return errors.New("denied staging path")
			}
			return nil
		},
	}}
	door := NewPythonMutationDoor(tctx, roots)
	store := pythondocuments.NewHostDocumentStore(roots, nil, door)
	overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "exec-staging-err",
		Store:       store,
		Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "workspace", Default: true}},
	})
	ctx := context.Background()

	for _, pair := range [][2]string{{"a.txt", "tmp.txt"}, {"b.txt", "a.txt"}, {"tmp.txt", "b.txt"}} {
		if errno := overlay.Rename(ctx, pair[0], pair[1]); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename %s->%s: %v", pair[0], pair[1], errno)
		}
	}

	report, err := overlay.Settle(ctx, true)
	if err == nil {
		t.Fatalf("expected staging stat error, got clean report %+v", report)
	}
	if len(report.Published) != 0 {
		t.Fatalf("expected 0 published steps on planning error, got %+v", report.Published)
	}
	assertDiskFile(t, dir, "a.txt", "alpha\n")
	assertDiskFile(t, dir, "b.txt", "beta\n")
}

func TestPythonMutationDoorFolderSwapAndCreateChild(t *testing.T) {
	dir := t.TempDir()
	testutil.FailErr(t, "mkdir dirA", os.MkdirAll(filepath.Join(dir, "dirA"), 0o755))
	testutil.FailErr(t, "mkdir dirB", os.MkdirAll(filepath.Join(dir, "dirB"), 0o755))
	testutil.FailErr(t, "seed dirA/one.txt", os.WriteFile(filepath.Join(dir, "dirA", "one.txt"), []byte("from-A\n"), 0o644))
	testutil.FailErr(t, "seed dirB/two.txt", os.WriteFile(filepath.Join(dir, "dirB", "two.txt"), []byte("from-B\n"), 0o644))

	recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
	tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
	tctx.Source.SourceLedger = recLedger

	overlay := newTestPythonOverlay(t, dir, tctx)
	ctx := context.Background()

	for _, pair := range [][2]string{{"dirA", "tmpDir"}, {"dirB", "dirA"}, {"tmpDir", "dirB"}} {
		if errno := overlay.Rename(ctx, pair[0], pair[1]); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename %s->%s: %v", pair[0], pair[1], errno)
		}
	}
	overlayWriteFile(t, ctx, overlay, "dirA/new.txt", []byte("created-after-swap\n"), pythonruntime.OpenWrite|pythonruntime.OpenCreate|pythonruntime.OpenTruncate)

	report, err := overlay.Settle(ctx, true)
	testutil.FailErr(t, "settle folder swap + create child", err)
	if !report.CleanCompletion {
		t.Fatalf("expected clean completion, got %+v", report)
	}

	assertDiskFile(t, dir, "dirA/new.txt", "created-after-swap\n")
	assertDiskFile(t, dir, "dirA/two.txt", "from-B\n")
	assertDiskFile(t, dir, "dirB/one.txt", "from-A\n")
	assertDiskAbsent(t, dir, "dirB/new.txt")
}

func TestPythonMutationDoorUnlinkAndMoveOutBeforeFolderRename(t *testing.T) {
	t.Run("unlink child then rename folder", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir dirA", os.MkdirAll(filepath.Join(dir, "dirA"), 0o755))
		testutil.FailErr(t, "seed one", os.WriteFile(filepath.Join(dir, "dirA", "one.txt"), []byte("gone\n"), 0o644))
		testutil.FailErr(t, "seed keep", os.WriteFile(filepath.Join(dir, "dirA", "keep.txt"), []byte("stay\n"), 0o644))

		recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
		tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
		tctx.Source.SourceLedger = recLedger
		overlay := newTestPythonOverlay(t, dir, tctx)
		ctx := context.Background()

		if errno := overlay.Unlink(ctx, "dirA/one.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("unlink dirA/one.txt: %v", errno)
		}
		if errno := overlay.Rename(ctx, "dirA", "dirB"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename dirA->dirB: %v", errno)
		}

		report, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle unlink + dir rename", err)
		if !report.CleanCompletion {
			t.Fatalf("expected clean completion, got %+v", report)
		}

		assertDiskAbsent(t, dir, "dirA")
		assertDiskAbsent(t, dir, "dirB/one.txt")
		assertDiskFile(t, dir, "dirB/keep.txt", "stay\n")
	})

	t.Run("move child out, rename folder, append child", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir dirA", os.MkdirAll(filepath.Join(dir, "dirA"), 0o755))
		testutil.FailErr(t, "seed one", os.WriteFile(filepath.Join(dir, "dirA", "one.txt"), []byte("from-A\n"), 0o644))
		testutil.FailErr(t, "seed keep", os.WriteFile(filepath.Join(dir, "dirA", "keep.txt"), []byte("stay\n"), 0o644))

		recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
		tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
		tctx.Source.SourceLedger = recLedger
		overlay := newTestPythonOverlay(t, dir, tctx)
		ctx := context.Background()

		if errno := overlay.Rename(ctx, "dirA/one.txt", "out.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename dirA/one.txt->out.txt: %v", errno)
		}
		if errno := overlay.Rename(ctx, "dirA", "dirB"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename dirA->dirB: %v", errno)
		}
		overlayWriteFile(t, ctx, overlay, "out.txt", []byte("!\n"), pythonruntime.OpenWrite|pythonruntime.OpenAppend)

		report, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle move-out + dir rename + append", err)
		if !report.CleanCompletion {
			t.Fatalf("expected clean completion, got %+v", report)
		}

		assertDiskAbsent(t, dir, "dirA")
		assertDiskAbsent(t, dir, "dirB/one.txt")
		assertDiskFile(t, dir, "dirB/keep.txt", "stay\n")
		assertDiskFile(t, dir, "out.txt", "from-A\n!\n")
	})
}

func TestPythonMutationDoorMixedFileAndFolderSwapAndStagingCollision(t *testing.T) {
	t.Run("mixed file and folder cycle", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed fileA", os.WriteFile(filepath.Join(dir, "fileA"), []byte("plain-file\n"), 0o644))
		testutil.FailErr(t, "mkdir dirB", os.MkdirAll(filepath.Join(dir, "dirB"), 0o755))
		testutil.FailErr(t, "seed dirB/inside.txt", os.WriteFile(filepath.Join(dir, "dirB", "inside.txt"), []byte("nested\n"), 0o644))

		recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
		tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
		tctx.Source.SourceLedger = recLedger
		overlay := newTestPythonOverlay(t, dir, tctx)
		ctx := context.Background()

		for _, pair := range [][2]string{{"fileA", "tmpEntry"}, {"dirB", "fileA"}, {"tmpEntry", "dirB"}} {
			if errno := overlay.Rename(ctx, pair[0], pair[1]); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("rename %s->%s: %v", pair[0], pair[1], errno)
			}
		}

		report, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle mixed file/dir swap", err)
		if !report.CleanCompletion {
			t.Fatalf("expected clean completion, got %+v", report)
		}

		assertDiskFile(t, dir, "fileA/inside.txt", "nested\n")
		assertDiskFile(t, dir, "dirB", "plain-file\n")
		assertDiskAbsent(t, dir, "tmpEntry")
	})

	t.Run("pre-existing .pw-settle-1 is preserved untouched", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "seed .pw-settle-1", os.WriteFile(filepath.Join(dir, ".pw-settle-1"), []byte("user-file\n"), 0o644))
		testutil.FailErr(t, "seed a.txt", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha\n"), 0o644))
		testutil.FailErr(t, "seed b.txt", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("beta\n"), 0o644))

		recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
		tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
		tctx.Source.SourceLedger = recLedger
		overlay := newTestPythonOverlay(t, dir, tctx)
		ctx := context.Background()

		for _, pair := range [][2]string{{"a.txt", "tmp.txt"}, {"b.txt", "a.txt"}, {"tmp.txt", "b.txt"}} {
			if errno := overlay.Rename(ctx, pair[0], pair[1]); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("rename %s->%s: %v", pair[0], pair[1], errno)
			}
		}

		report, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle swap with .pw-settle-1 present", err)
		if !report.CleanCompletion {
			t.Fatalf("expected clean completion, got %+v", report)
		}

		assertDiskFile(t, dir, ".pw-settle-1", "user-file\n")
		assertDiskFile(t, dir, "a.txt", "beta\n")
		assertDiskFile(t, dir, "b.txt", "alpha\n")
		assertDiskAbsent(t, dir, ".pw-settle-2")
	})
}

type diffSeedEntry struct {
	kind string // "file", "dir", "symlink"
	body string // file content or symlink target
}

type diffOp struct {
	kind string // "rename", "write", "append", "unlink", "mkdir", "rmdir", "read"
	a, b string
	body string
}

type treeEntry struct {
	kind string // "file", "dir", "symlink"
	body string
}

func seedDiffTree(t *testing.T, root string, entries map[string]diffSeedEntry) {
	t.Helper()
	// Create directories first.
	for rel, e := range entries {
		if e.kind == "dir" {
			testutil.FailErr(t, "mkdir "+rel, os.MkdirAll(filepath.Join(root, filepath.FromSlash(rel)), 0o755))
		}
	}
	for rel, e := range entries {
		abs := filepath.Join(root, filepath.FromSlash(rel))
		switch e.kind {
		case "file":
			testutil.FailErr(t, "mkdir parent "+rel, os.MkdirAll(filepath.Dir(abs), 0o755))
			testutil.FailErr(t, "write "+rel, os.WriteFile(abs, []byte(e.body), 0o644))
		case "symlink":
			testutil.FailErr(t, "mkdir parent "+rel, os.MkdirAll(filepath.Dir(abs), 0o755))
			testutil.FailErr(t, "symlink "+rel, os.Symlink(e.body, abs))
		}
	}
}

func snapshotDiskTree(t *testing.T, root string) map[string]treeEntry {
	t.Helper()
	out := make(map[string]treeEntry)
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			out[rel] = treeEntry{kind: "symlink", body: target}
		case info.IsDir():
			out[rel] = treeEntry{kind: "dir"}
		default:
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[rel] = treeEntry{kind: "file", body: string(b)}
		}
		return nil
	})
	testutil.FailErr(t, "walk "+root, err)
	return out
}

func runDiffOpOnRealDir(t *testing.T, dir string, op diffOp) string {
	t.Helper()
	absA := filepath.Join(dir, filepath.FromSlash(op.a))
	switch op.kind {
	case "rename":
		absB := filepath.Join(dir, filepath.FromSlash(op.b))
		testutil.FailErr(t, "real rename", os.Rename(absA, absB))
	case "write":
		testutil.FailErr(t, "real write", os.WriteFile(absA, []byte(op.body), 0o644))
	case "append":
		f, err := os.OpenFile(absA, os.O_WRONLY|os.O_APPEND, 0o644)
		testutil.FailErr(t, "real open append", err)
		_, err = f.WriteString(op.body)
		testutil.FailErr(t, "real write append", err)
		testutil.FailErr(t, "real close append", f.Close())
	case "unlink", "rmdir":
		testutil.FailErr(t, "real remove", os.Remove(absA))
	case "mkdir":
		testutil.FailErr(t, "real mkdir", os.Mkdir(absA, 0o755))
	case "read":
		b, err := os.ReadFile(absA)
		testutil.FailErr(t, "real read", err)
		return string(b)
	default:
		t.Fatalf("unknown op kind %q", op.kind)
	}
	return ""
}

func runDiffOpOnOverlay(t *testing.T, ctx context.Context, overlay *pythondocuments.OverlayAdapter, op diffOp) string {
	t.Helper()
	switch op.kind {
	case "rename":
		if errno := overlay.Rename(ctx, op.a, op.b); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("overlay rename %s->%s: %v", op.a, op.b, errno)
		}
	case "write":
		overlayWriteFile(t, ctx, overlay, op.a, []byte(op.body), pythonruntime.OpenWrite|pythonruntime.OpenCreate|pythonruntime.OpenTruncate)
	case "append":
		overlayWriteFile(t, ctx, overlay, op.a, []byte(op.body), pythonruntime.OpenWrite|pythonruntime.OpenAppend)
	case "unlink":
		if errno := overlay.Unlink(ctx, op.a); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("overlay unlink %s: %v", op.a, errno)
		}
	case "mkdir":
		if errno := overlay.Mkdir(ctx, op.a, 0o755); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("overlay mkdir %s: %v", op.a, errno)
		}
	case "rmdir":
		if errno := overlay.Rmdir(ctx, op.a); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("overlay rmdir %s: %v", op.a, errno)
		}
	case "read":
		f, errno := overlay.Open(ctx, pythonruntime.OpenRequest{Path: op.a, Flags: pythonruntime.OpenRead})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("overlay open read %s: %v", op.a, errno)
		}
		buf := make([]byte, 4096)
		n, rerrno := f.Read(buf)
		if rerrno != pythonruntime.ErrnoSuccess {
			t.Fatalf("overlay read %s: %v", op.a, rerrno)
		}
		_ = f.Close()
		return string(buf[:n])
	default:
		t.Fatalf("unknown op kind %q", op.kind)
	}
	return ""
}

type diffProgram struct {
	name string
	seed map[string]diffSeedEntry
	ops  []diffOp
}

func differentialSettlementPrograms() []diffProgram {
	return []diffProgram{
		{
			name: "write inside folder then swap folders",
			seed: map[string]diffSeedEntry{
				"dirA":         {kind: "dir"},
				"dirB":         {kind: "dir"},
				"dirA/one.txt": {kind: "file", body: "same\n"},
				"dirB/one.txt": {kind: "file", body: "same\n"},
			},
			ops: []diffOp{
				{kind: "write", a: "dirA/one.txt", body: "edited-in-A\n"},
				{kind: "rename", a: "dirA", b: "tmpDir"},
				{kind: "rename", a: "dirB", b: "dirA"},
				{kind: "rename", a: "tmpDir", b: "dirB"},
			},
		},
		{
			name: "edit in folder, rename folder, recreate old folder",
			seed: map[string]diffSeedEntry{
				"d":   {kind: "dir"},
				"d/x": {kind: "file", body: "old\n"},
			},
			ops: []diffOp{
				{kind: "write", a: "d/x", body: "edited\n"},
				{kind: "rename", a: "d", b: "e"},
				{kind: "mkdir", a: "d"},
				{kind: "write", a: "d/fresh.txt", body: "fresh\n"},
			},
		},
		{
			name: "rename folder then read and append untouched child",
			seed: map[string]diffSeedEntry{
				"d":   {kind: "dir"},
				"d/x": {kind: "file", body: "hello"},
			},
			ops: []diffOp{
				{kind: "rename", a: "d", b: "e"},
				{kind: "read", a: "e/x"},
				{kind: "append", a: "e/x", body: " world\n"},
			},
		},
		{
			name: "rename folder then unlink child then recreate child",
			seed: map[string]diffSeedEntry{
				"d":   {kind: "dir"},
				"d/x": {kind: "file", body: "old\n"},
				"d/y": {kind: "file", body: "stay\n"},
			},
			ops: []diffOp{
				{kind: "rename", a: "d", b: "e"},
				{kind: "unlink", a: "e/x"},
				{kind: "write", a: "e/x", body: "recreated\n"},
			},
		},
		{
			name: "rename child inside renamed folder",
			seed: map[string]diffSeedEntry{
				"d":   {kind: "dir"},
				"d/a": {kind: "file", body: "alpha\n"},
				"d/b": {kind: "file", body: "beta\n"},
			},
			ops: []diffOp{
				{kind: "rename", a: "d", b: "e"},
				{kind: "rename", a: "e/a", b: "e/c"},
				{kind: "append", a: "e/c", body: "!\n"},
			},
		},
		{
			name: "swap two symlinks",
			seed: map[string]diffSeedEntry{
				"t1.txt": {kind: "file", body: "target-1\n"},
				"t2.txt": {kind: "file", body: "target-2\n"},
				"l1":     {kind: "symlink", body: "t1.txt"},
				"l2":     {kind: "symlink", body: "t2.txt"},
			},
			ops: []diffOp{
				{kind: "rename", a: "l1", b: "tmpL"},
				{kind: "rename", a: "l2", b: "l1"},
				{kind: "rename", a: "tmpL", b: "l2"},
			},
		},
		{
			name: "rename symlink and refill old name with regular file",
			seed: map[string]diffSeedEntry{
				"target.txt": {kind: "file", body: "pointed\n"},
				"link":       {kind: "symlink", body: "target.txt"},
			},
			ops: []diffOp{
				{kind: "rename", a: "link", b: "moved_link"},
				{kind: "write", a: "link", body: "now-a-regular-file\n"},
			},
		},
		{
			name: "ring of file, folder, and symlink",
			seed: map[string]diffSeedEntry{
				"target.txt": {kind: "file", body: "pointed\n"},
				"a":          {kind: "file", body: "plain\n"},
				"b":          {kind: "dir"},
				"b/in.txt":   {kind: "file", body: "inside\n"},
				"c":          {kind: "symlink", body: "target.txt"},
			},
			ops: []diffOp{
				{kind: "write", a: "b/in.txt", body: "inside-edited\n"},
				{kind: "rename", a: "a", b: "tmp"},
				{kind: "rename", a: "b", b: "a"},
				{kind: "rename", a: "c", b: "b"},
				{kind: "rename", a: "tmp", b: "c"},
			},
		},
	}
}

func TestPythonMutationDoorDifferentialFilesFoldersAndSymlinks(t *testing.T) {
	programs := differentialSettlementPrograms()

	for _, prog := range programs {
		t.Run(prog.name, func(t *testing.T) {
			overlayDir := t.TempDir()
			realDir := t.TempDir()
			seedDiffTree(t, overlayDir, prog.seed)
			seedDiffTree(t, realDir, prog.seed)

			recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
			tctx := provenanceCtx(overlayDir, recLedger.fakeSourceLedger)
			tctx.Source.SourceLedger = recLedger
			overlay := newTestPythonOverlay(t, overlayDir, tctx)
			ctx := context.Background()

			for _, op := range prog.ops {
				wantRead := runDiffOpOnRealDir(t, realDir, op)
				gotRead := runDiffOpOnOverlay(t, ctx, overlay, op)
				if op.kind == "read" && gotRead != wantRead {
					t.Fatalf("read %s: overlay=%q, real=%q", op.a, gotRead, wantRead)
				}
			}

			report, err := overlay.Settle(ctx, true)
			testutil.FailErr(t, "settle "+prog.name, err)
			if !report.CleanCompletion {
				t.Fatalf("expected clean completion, got %+v", report)
			}

			// Part D: staging files must not appear in Published or ledger on clean completion.
			for _, pub := range report.Published {
				if strings.HasPrefix(filepath.Base(pub.Target.RelPath), ".pw-settle-") {
					t.Fatalf("clean Published contains staging target %+v", pub)
				}
				if pub.PreviousTarget != nil && strings.HasPrefix(filepath.Base(pub.PreviousTarget.RelPath), ".pw-settle-") {
					t.Fatalf("clean Published contains staging PreviousTarget %+v", pub)
				}
			}
			for _, rec := range recLedger.records {
				if strings.HasPrefix(filepath.Base(rec.Path), ".pw-settle-") || strings.HasPrefix(filepath.Base(rec.FromPath), ".pw-settle-") {
					t.Fatalf("clean SourceLedger contains staging record %+v", rec)
				}
			}

			wantTree := snapshotDiskTree(t, realDir)
			gotTree := snapshotDiskTree(t, overlayDir)
			if len(gotTree) != len(wantTree) {
				t.Fatalf("tree mismatch:\ngot:  %+v\nwant: %+v", gotTree, wantTree)
			}
			for rel, want := range wantTree {
				got, ok := gotTree[rel]
				if !ok || got != want {
					t.Fatalf("tree[%s] = %+v (ok=%v), want %+v", rel, got, ok, want)
				}
			}
		})
	}
}

func TestPythonMutationDoorStagingNamedOnMidStepFailureOnly(t *testing.T) {
	t.Run("mid-step failure names staging path and whose content it holds", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir dirA", os.MkdirAll(filepath.Join(dir, "dirA"), 0o755))
		testutil.FailErr(t, "mkdir dirB", os.MkdirAll(filepath.Join(dir, "dirB"), 0o755))
		testutil.FailErr(t, "seed dirA/one.txt", os.WriteFile(filepath.Join(dir, "dirA", "one.txt"), []byte("A\n"), 0o644))
		testutil.FailErr(t, "seed dirB/two.txt", os.WriteFile(filepath.Join(dir, "dirB", "two.txt"), []byte("B\n"), 0o644))

		recLedger := &recordingPythonLedger{fakeSourceLedger: &fakeSourceLedger{}}
		tctx := provenanceCtx(dir, recLedger.fakeSourceLedger)
		tctx.Source.SourceLedger = recLedger

		// Fail on step 3 (after dirA -> .pw-settle-1 and dirB -> dirA have succeeded,
		// so .pw-settle-1 holds the sole copy of dirB's content and must remain and be named).
		overlay := newTestPythonOverlayWithDeps(t, dir, tctx, nil, func(inner pythondocuments.MutationDoor) pythondocuments.MutationDoor {
			return &failOnStepDoor{inner: inner, failAtCall: 3}
		})
		ctx := context.Background()
		for _, pair := range [][2]string{{"dirA", "tmpDir"}, {"dirB", "dirA"}, {"tmpDir", "dirB"}} {
			if errno := overlay.Rename(ctx, pair[0], pair[1]); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("rename %s->%s: %v", pair[0], pair[1], errno)
			}
		}

		report, err := overlay.Settle(ctx, true)
		if !errors.Is(err, errInjectedStepFailure) {
			t.Fatalf("expected injected failure, got %v", err)
		}
		if !strings.Contains(err.Error(), ".pw-settle-1") || !strings.Contains(err.Error(), "dirB") {
			t.Fatalf("expected error to name staging path and owner, got %q", err.Error())
		}
		foundStaging := false
		for _, pub := range report.Published {
			if pub.Target.RelPath == ".pw-settle-1" {
				foundStaging = true
			}
		}
		if !foundStaging {
			t.Fatalf("expected mid-step failure Published to include .pw-settle-1, got %+v", report.Published)
		}
	})
}

func TestPythonMutationDoorFolderReplaceAndRecreate(t *testing.T) {
	ctx := context.Background()

	t.Run("replace folder via rmtree then rename sees new view and settles cleanly", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir out", os.MkdirAll(filepath.Join(dir, "out"), 0o755))
		testutil.FailErr(t, "mkdir tmp", os.MkdirAll(filepath.Join(dir, "tmp"), 0o755))
		testutil.FailErr(t, "write out/index.html", os.WriteFile(filepath.Join(dir, "out", "index.html"), []byte("old-out\n"), 0o644))
		testutil.FailErr(t, "write tmp/index.html", os.WriteFile(filepath.Join(dir, "tmp", "index.html"), []byte("new-tmp\n"), 0o644))

		overlay := newTestPythonOverlay(t, dir, provenanceCtx(dir, &fakeSourceLedger{}))
		if errno := overlay.Unlink(ctx, "out/index.html"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("unlink out/index.html: %v", errno)
		}
		if errno := overlay.Rmdir(ctx, "out"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rmdir out: %v", errno)
		}
		if errno := overlay.Rename(ctx, "tmp", "out"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename tmp->out: %v", errno)
		}

		// Program view immediately sees out/index.html from tmp, not stale tombstone.
		if _, errno := overlay.Stat(ctx, "out/index.html"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("stat out/index.html after replace: %v", errno)
		}
		entries, errno := overlay.ReadDir(ctx, "out")
		if errno != pythonruntime.ErrnoSuccess || len(entries) != 1 || entries[0].Name != "index.html" {
			t.Fatalf("readdir out after replace = %+v (%v), want [index.html]", entries, errno)
		}
		if got := string(overlayReadAll(t, ctx, overlay, "out/index.html")); got != "new-tmp\n" {
			t.Fatalf("read out/index.html = %q, want %q", got, "new-tmp\n")
		}

		report, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle replace folder", err)
		if !report.CleanCompletion {
			t.Fatalf("expected clean completion, got %+v", report)
		}
		if got := mustReadFile(t, filepath.Join(dir, "out", "index.html")); got != "new-tmp\n" {
			t.Fatalf("disk out/index.html = %q, want %q", got, "new-tmp\n")
		}
		if _, err := os.Lstat(filepath.Join(dir, "tmp")); !os.IsNotExist(err) {
			t.Fatalf("expected tmp absent on disk, got %v", err)
		}
	})

	t.Run("rmtree mkdir write new then rename away deletes old disk folder", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir build", os.MkdirAll(filepath.Join(dir, "build"), 0o755))
		testutil.FailErr(t, "write build/old.txt", os.WriteFile(filepath.Join(dir, "build", "old.txt"), []byte("old\n"), 0o644))

		overlay := newTestPythonOverlay(t, dir, provenanceCtx(dir, &fakeSourceLedger{}))
		if errno := overlay.Unlink(ctx, "build/old.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("unlink build/old.txt: %v", errno)
		}
		if errno := overlay.Rmdir(ctx, "build"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rmdir build: %v", errno)
		}
		if errno := overlay.Mkdir(ctx, "build", 0o755); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("mkdir build: %v", errno)
		}
		overlayWriteFile(t, ctx, overlay, "build/new.txt", []byte("new\n"), pythonruntime.OpenWrite|pythonruntime.OpenCreate|pythonruntime.OpenTruncate)
		if errno := overlay.Rename(ctx, "build", "dist"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename build->dist: %v", errno)
		}

		report, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle recreate and move", err)
		if !report.CleanCompletion {
			t.Fatalf("expected clean completion, got %+v", report)
		}
		if _, err := os.Lstat(filepath.Join(dir, "build")); !os.IsNotExist(err) {
			t.Fatalf("expected build removed on disk, got %v", err)
		}
		if got := mustReadFile(t, filepath.Join(dir, "dist", "new.txt")); got != "new\n" {
			t.Fatalf("disk dist/new.txt = %q, want %q", got, "new\n")
		}
	})

	t.Run("rmtree mkdir rewrite same filename then rename away still deletes old disk file", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir build", os.MkdirAll(filepath.Join(dir, "build"), 0o755))
		testutil.FailErr(t, "write build/old.txt", os.WriteFile(filepath.Join(dir, "build", "old.txt"), []byte("old\n"), 0o644))

		overlay := newTestPythonOverlay(t, dir, provenanceCtx(dir, &fakeSourceLedger{}))
		if errno := overlay.Unlink(ctx, "build/old.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("unlink build/old.txt: %v", errno)
		}
		if errno := overlay.Rmdir(ctx, "build"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rmdir build: %v", errno)
		}
		if errno := overlay.Mkdir(ctx, "build", 0o755); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("mkdir build: %v", errno)
		}
		overlayWriteFile(t, ctx, overlay, "build/old.txt", []byte("fresh\n"), pythonruntime.OpenWrite|pythonruntime.OpenCreate|pythonruntime.OpenTruncate)
		if errno := overlay.Rename(ctx, "build", "dist"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename build->dist: %v", errno)
		}

		report, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle rewrite same filename and move", err)
		if !report.CleanCompletion {
			t.Fatalf("expected clean completion, got %+v", report)
		}
		if _, err := os.Lstat(filepath.Join(dir, "build")); !os.IsNotExist(err) {
			t.Fatalf("expected build removed on disk, got %v", err)
		}
		if got := mustReadFile(t, filepath.Join(dir, "dist", "old.txt")); got != "fresh\n" {
			t.Fatalf("disk dist/old.txt = %q, want %q", got, "fresh\n")
		}
	})
}

func TestPythonMutationDoorMoveChildOutThenMoveParentIntoIt(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	testutil.FailErr(t, "mkdir d/sub", os.MkdirAll(filepath.Join(dir, "d", "sub"), 0o755))
	testutil.FailErr(t, "write d/top.txt", os.WriteFile(filepath.Join(dir, "d", "top.txt"), []byte("top\n"), 0o644))
	testutil.FailErr(t, "write d/sub/leaf.txt", os.WriteFile(filepath.Join(dir, "d", "sub", "leaf.txt"), []byte("leaf\n"), 0o644))

	overlay := newTestPythonOverlay(t, dir, provenanceCtx(dir, &fakeSourceLedger{}))
	if errno := overlay.Rename(ctx, "d/sub", "tmp"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename d/sub->tmp: %v", errno)
	}
	if errno := overlay.Rename(ctx, "d", "tmp/d"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename d->tmp/d: %v", errno)
	}

	report, err := overlay.Settle(ctx, true)
	testutil.FailErr(t, "settle d/sub->tmp then d->tmp/d", err)
	if !report.CleanCompletion {
		t.Fatalf("expected clean completion, got %+v", report)
	}
	if got := mustReadFile(t, filepath.Join(dir, "tmp", "leaf.txt")); got != "leaf\n" {
		t.Fatalf("tmp/leaf.txt = %q, want %q", got, "leaf\n")
	}
	if got := mustReadFile(t, filepath.Join(dir, "tmp", "d", "top.txt")); got != "top\n" {
		t.Fatalf("tmp/d/top.txt = %q, want %q", got, "top\n")
	}
	if _, err := os.Lstat(filepath.Join(dir, "d")); !os.IsNotExist(err) {
		t.Fatalf("expected d absent on disk, got %v", err)
	}
}

type failingListDirStore struct {
	pythondocuments.DocumentStore
	failRel string
	errno   pythonruntime.Errno
}

func (s *failingListDirStore) ListDir(ctx context.Context, target pythonruntime.CanonicalTarget) ([]pythonruntime.DirEntry, pythonruntime.Errno) {
	if target.RelPath == s.failRel {
		return nil, s.errno
	}
	return s.DocumentStore.ListDir(ctx, target)
}

func TestPythonMutationDoorRenameValidationAndUnreadableDir(t *testing.T) {
	ctx := context.Background()

	t.Run("rename validates non-empty dir and file-dir mismatches", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir a", os.MkdirAll(filepath.Join(dir, "a"), 0o755))
		testutil.FailErr(t, "mkdir b", os.MkdirAll(filepath.Join(dir, "b"), 0o755))
		testutil.FailErr(t, "write b/child.txt", os.WriteFile(filepath.Join(dir, "b", "child.txt"), []byte("x\n"), 0o644))
		testutil.FailErr(t, "write f.txt", os.WriteFile(filepath.Join(dir, "f.txt"), []byte("f\n"), 0o644))

		overlay := newTestPythonOverlay(t, dir, provenanceCtx(dir, &fakeSourceLedger{}))
		if errno := overlay.Rename(ctx, "a", "b"); errno != pythonruntime.ErrnoEEXIST {
			t.Fatalf("rename dir onto non-empty dir = %v, want EEXIST", errno)
		}
		if errno := overlay.Rename(ctx, "f.txt", "a"); errno != pythonruntime.ErrnoEISDIR {
			t.Fatalf("rename file onto dir = %v, want EISDIR", errno)
		}
		if errno := overlay.Rename(ctx, "a", "f.txt"); errno != pythonruntime.ErrnoENOTDIR {
			t.Fatalf("rename dir onto file = %v, want ENOTDIR", errno)
		}
		if errno := overlay.Rename(ctx, "b", "b/sub"); errno != pythonruntime.ErrnoEINVAL {
			t.Fatalf("rename dir into descendant = %v, want EINVAL", errno)
		}
	})

	t.Run("rmdir refuses when ListDir returns non-ENOENT error", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir locked", os.MkdirAll(filepath.Join(dir, "locked"), 0o755))
		roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
		door := NewPythonMutationDoor(provenanceCtx(dir, &fakeSourceLedger{}), roots)
		baseStore := pythondocuments.NewHostDocumentStore(roots, nil, door)
		overlay := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
			ExecutionID: "exec-unreadable-dir",
			Store:       &failingListDirStore{DocumentStore: baseStore, failRel: "locked", errno: pythonruntime.ErrnoEACCES},
			Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "workspace", Default: true}},
		})
		if errno := overlay.Rmdir(ctx, "locked"); errno != pythonruntime.ErrnoEACCES {
			t.Fatalf("rmdir on unreadable dir = %v, want EACCES", errno)
		}
	})
}

func TestPythonMutationDoorDirRingReviewsBeforeStaging(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	testutil.FailErr(t, "mkdir dirA", os.MkdirAll(filepath.Join(dir, "dirA"), 0o755))
	testutil.FailErr(t, "mkdir dirB", os.MkdirAll(filepath.Join(dir, "dirB"), 0o755))
	testutil.FailErr(t, "write dirA/one.txt", os.WriteFile(filepath.Join(dir, "dirA", "one.txt"), []byte("A\n"), 0o644))
	testutil.FailErr(t, "write dirB/two.txt", os.WriteFile(filepath.Join(dir, "dirB", "two.txt"), []byte("B\n"), 0o644))

	errDenied := errors.New("user denied ring move")
	var reviewed [][2]string
	tctx := provenanceCtx(dir, &fakeSourceLedger{})
	tctx.Files.FileChangeReview = func(_ context.Context, changes []tools.FileChange) error {
		for _, ch := range changes {
			reviewed = append(reviewed, [2]string{filepath.Base(ch.FromPath), filepath.Base(ch.Path)})
		}
		return errDenied
	}

	overlay := newTestPythonOverlay(t, dir, tctx)
	for _, pair := range [][2]string{{"dirA", "tmpDir"}, {"dirB", "dirA"}, {"tmpDir", "dirB"}} {
		if errno := overlay.Rename(ctx, pair[0], pair[1]); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename %s->%s: %v", pair[0], pair[1], errno)
		}
	}

	_, err := overlay.Settle(ctx, true)
	if !errors.Is(err, errDenied) {
		t.Fatalf("expected review denial, got %v", err)
	}
	if len(reviewed) == 0 {
		t.Fatalf("expected reviewAgentMutation to be called before staging move")
	}
	// Neither dirA nor dirB should have been moved to .pw-settle-1.
	if got := mustReadFile(t, filepath.Join(dir, "dirA", "one.txt")); got != "A\n" {
		t.Fatalf("dirA/one.txt changed after denial: %q", got)
	}
	if got := mustReadFile(t, filepath.Join(dir, "dirB", "two.txt")); got != "B\n" {
		t.Fatalf("dirB/two.txt changed after denial: %q", got)
	}
	if _, err := os.Lstat(filepath.Join(dir, ".pw-settle-1")); !os.IsNotExist(err) {
		t.Fatalf("expected no .pw-settle-1 after denial, got %v", err)
	}
}

func TestPythonMutationDoorSwapPreservesArrivingModeAndMovedFileUtimens(t *testing.T) {
	ctx := context.Background()

	t.Run("swap two files preserves arriving file permissions", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "write script.sh", os.WriteFile(filepath.Join(dir, "script.sh"), []byte("#!/bin/sh\n"), 0o755))
		testutil.FailErr(t, "write note.txt", os.WriteFile(filepath.Join(dir, "note.txt"), []byte("hello\n"), 0o644))

		overlay := newTestPythonOverlay(t, dir, provenanceCtx(dir, &fakeSourceLedger{}))
		for _, pair := range [][2]string{{"script.sh", "tmp"}, {"note.txt", "script.sh"}, {"tmp", "note.txt"}} {
			if errno := overlay.Rename(ctx, pair[0], pair[1]); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("rename %s->%s: %v", pair[0], pair[1], errno)
			}
		}

		report, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle mode swap", err)
		if !report.CleanCompletion {
			t.Fatalf("expected clean completion, got %+v", report)
		}
		scriptInfo, err := os.Stat(filepath.Join(dir, "script.sh"))
		testutil.FailErr(t, "stat script.sh", err)
		noteInfo, err := os.Stat(filepath.Join(dir, "note.txt"))
		testutil.FailErr(t, "stat note.txt", err)
		if scriptInfo.Mode().Perm() != 0o644 {
			t.Fatalf("script.sh perm = %#o, want 0644 (arriving note.txt)", scriptInfo.Mode().Perm())
		}
		if noteInfo.Mode().Perm() != 0o755 {
			t.Fatalf("note.txt perm = %#o, want 0755 (arriving script.sh)", noteInfo.Mode().Perm())
		}
	})

	t.Run("utimens on file whose folder is then renamed settles cleanly", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir dirA", os.MkdirAll(filepath.Join(dir, "dirA"), 0o755))
		testutil.FailErr(t, "write dirA/file.txt", os.WriteFile(filepath.Join(dir, "dirA", "file.txt"), []byte("hello\n"), 0o644))

		overlay := newTestPythonOverlay(t, dir, provenanceCtx(dir, &fakeSourceLedger{}))
		wantTime := time.Date(2025, 3, 15, 10, 30, 0, 0, time.UTC)
		if errno := overlay.Utimens(ctx, "dirA/file.txt", wantTime.UnixNano(), wantTime.UnixNano(), false); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("utimens dirA/file.txt: %v", errno)
		}
		if errno := overlay.Rename(ctx, "dirA", "dirB"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename dirA->dirB: %v", errno)
		}

		report, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle utimens then rename folder", err)
		if !report.CleanCompletion {
			t.Fatalf("expected clean completion, got %+v", report)
		}
		info, err := os.Stat(filepath.Join(dir, "dirB", "file.txt"))
		testutil.FailErr(t, "stat dirB/file.txt", err)
		if !info.ModTime().UTC().Equal(wantTime) {
			t.Fatalf("dirB/file.txt mtime = %v, want %v", info.ModTime().UTC(), wantTime)
		}
	})
}

type genTreeEntry struct {
	kind  string
	body  string
	perm  fs.FileMode
	mtime int64 // only compared when explicitMtime is tracked
}

func snapshotDiskTreeFull(t *testing.T, root string, explicitMtimes map[string]bool) map[string]genTreeEntry {
	t.Helper()
	out := make(map[string]genTreeEntry)
	err := filepath.WalkDir(root, func(p string, _ fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if p == root {
			return nil
		}
		rel, err := filepath.Rel(root, p)
		if err != nil {
			return err
		}
		rel = filepath.ToSlash(rel)
		info, err := os.Lstat(p)
		if err != nil {
			return err
		}
		var mt int64
		if explicitMtimes[rel] {
			mt = info.ModTime().UTC().Truncate(time.Second).Unix()
		}
		switch {
		case info.Mode()&os.ModeSymlink != 0:
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			out[rel] = genTreeEntry{kind: "symlink", body: target}
		case info.IsDir():
			out[rel] = genTreeEntry{kind: "dir"}
		default:
			b, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			out[rel] = genTreeEntry{kind: "file", body: string(b), perm: info.Mode().Perm(), mtime: mt}
		}
		return nil
	})
	testutil.FailErr(t, "walk "+root, err)
	return out
}

func snapshotOverlayView(t *testing.T, ctx context.Context, overlay *pythondocuments.OverlayAdapter, paths []string, explicitMtimes map[string]bool) map[string]genTreeEntry {
	t.Helper()
	out := make(map[string]genTreeEntry)
	for _, rel := range paths {
		info, errno := overlay.Lstat(ctx, rel)
		if errno != pythonruntime.ErrnoSuccess {
			continue
		}
		var mt int64
		if explicitMtimes[rel] {
			mt = info.ModTime.UTC().Truncate(time.Second).Unix()
		}
		switch {
		case info.IsSymlink:
			target, rerrno := overlay.Readlink(ctx, rel)
			if rerrno != pythonruntime.ErrnoSuccess {
				t.Fatalf("overlay readlink %s: %v", rel, rerrno)
			}
			out[rel] = genTreeEntry{kind: "symlink", body: target}
		case info.IsDir:
			out[rel] = genTreeEntry{kind: "dir"}
		default:
			b := overlayReadAll(t, ctx, overlay, rel)
			out[rel] = genTreeEntry{kind: "file", body: string(b), perm: info.Mode.Perm(), mtime: mt}
		}
	}
	return out
}

func seedGenerativeDiffTrees(t *testing.T, overlayDir, realDir string, progIdx int) {
	t.Helper()
	seedFile := func(rel, body string, perm fs.FileMode) {
		for _, root := range []string{overlayDir, realDir} {
			abs := filepath.Join(root, filepath.FromSlash(rel))
			testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(abs), 0o755))
			testutil.FailErr(t, "write", os.WriteFile(abs, []byte(body), perm))
			testutil.FailErr(t, "chmod", os.Chmod(abs, perm))
		}
	}
	for _, root := range []string{overlayDir, realDir} {
		testutil.FailErr(t, "mkdir a", os.MkdirAll(filepath.Join(root, "a"), 0o755))
		testutil.FailErr(t, "mkdir b", os.MkdirAll(filepath.Join(root, "b"), 0o755))
	}
	seedFile("a/x", "ax-0\n", 0o755)
	seedFile("a/y", "ay-0\n", 0o644)
	seedFile("b/x", "bx-0\n", 0o644)
	if progIdx%2 == 0 {
		for _, root := range []string{overlayDir, realDir} {
			testutil.FailErr(t, "symlink c", os.Symlink("a/x", filepath.Join(root, "c")))
		}
	} else {
		seedFile("c", "c-0\n", 0o755)
	}
}

func assertDirListingParity(t *testing.T, ctx context.Context, realDir string, overlay *pythondocuments.OverlayAdapter, dirs []string, step int, trace []string) {
	t.Helper()
	for _, d := range dirs {
		realEntries, rErr := os.ReadDir(filepath.Join(realDir, filepath.FromSlash(d)))
		ovEntries, oErrno := overlay.ReadDir(ctx, d)
		if (rErr == nil) != (oErrno == pythonruntime.ErrnoSuccess) {
			t.Fatalf("step %d %v: readdir(%q) mismatch real=%v overlay=%v", step, trace, d, rErr, oErrno)
		}
		if rErr != nil {
			continue
		}
		var rNames, oNames []string
		for _, e := range realEntries {
			rNames = append(rNames, e.Name())
		}
		for _, e := range ovEntries {
			oNames = append(oNames, e.Name)
		}
		sort.Strings(rNames)
		sort.Strings(oNames)
		if !slices.Equal(rNames, oNames) {
			t.Fatalf("step %d %v: readdir(%q) real=%v overlay=%v", step, trace, d, rNames, oNames)
		}
	}
}

func TestPythonMutationDoorSeededGenerativeDifferential(t *testing.T) {
	ctx := context.Background()
	rng := rand.New(rand.NewSource(20261226))
	topPaths := []string{"a", "b", "c"}
	allPaths := []string{"a", "b", "c", "a/x", "a/y", "b/x", "b/y", "c/x", "c/y"}
	baseTime := time.Date(2025, 6, 1, 12, 0, 0, 0, time.UTC)

	for progIdx := 0; progIdx < 24; progIdx++ {
		t.Run(fmt.Sprintf("seed_%02d", progIdx), func(t *testing.T) {
			overlayDir := t.TempDir()
			realDir := t.TempDir()
			seedGenerativeDiffTrees(t, overlayDir, realDir, progIdx)

			overlay := newTestPythonOverlay(t, overlayDir, provenanceCtx(overlayDir, &fakeSourceLedger{}))
			explicitMtimes := make(map[string]bool)
			var trace []string

			for step := 0; step < 14; step++ {
				opKind := rng.Intn(6)
				p := allPaths[rng.Intn(len(allPaths))]
				var realErr error
				var ovErrno pythonruntime.Errno

				switch opKind {
				case 0: // write file (with 0644 or 0755)
					body := fmt.Sprintf("w-%d-%d\n", progIdx, step)
					perm := fs.FileMode(0o644)
					if rng.Intn(2) == 1 {
						perm = 0o755
					}
					trace = append(trace, fmt.Sprintf("write(%s, %#o)", p, perm))
					abs := filepath.Join(realDir, filepath.FromSlash(p))
					// Match overlay's non-following open semantics: skip writing through symlinks.
					if info, err := os.Lstat(abs); err == nil && info.Mode()&os.ModeSymlink != 0 {
						continue
					}
					f, err := os.OpenFile(abs, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
					if err == nil {
						_, err = f.WriteString(body)
						_ = f.Close()
					}
					realErr = err
					ovFile, errno := overlay.Open(ctx, pythonruntime.OpenRequest{
						Path:  p,
						Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
						Mode:  perm,
					})
					ovErrno = errno
					if errno == pythonruntime.ErrnoSuccess {
						_, werrno := ovFile.Write([]byte(body))
						_ = ovFile.Close()
						ovErrno = werrno
					}
					if realErr == nil {
						delete(explicitMtimes, p)
					}
				case 1: // unlink
					trace = append(trace, fmt.Sprintf("unlink(%s)", p))
					abs := filepath.Join(realDir, filepath.FromSlash(p))
					if info, err := os.Lstat(abs); err == nil && info.IsDir() {
						realErr = errors.New("is dir")
					} else {
						realErr = os.Remove(abs)
					}
					ovErrno = overlay.Unlink(ctx, p)
					if realErr == nil {
						delete(explicitMtimes, p)
					}
				case 2: // mkdir
					trace = append(trace, fmt.Sprintf("mkdir(%s)", p))
					realErr = os.Mkdir(filepath.Join(realDir, filepath.FromSlash(p)), 0o755)
					ovErrno = overlay.Mkdir(ctx, p, 0o755)
				case 3: // rmdir
					trace = append(trace, fmt.Sprintf("rmdir(%s)", p))
					abs := filepath.Join(realDir, filepath.FromSlash(p))
					if info, err := os.Lstat(abs); err == nil && !info.IsDir() {
						realErr = errors.New("not dir")
					} else {
						realErr = os.Remove(abs)
					}
					ovErrno = overlay.Rmdir(ctx, p)
				case 4: // rename
					dst := allPaths[rng.Intn(len(allPaths))]
					trace = append(trace, fmt.Sprintf("rename(%s->%s)", p, dst))
					realErr = syscall.Rename(filepath.Join(realDir, filepath.FromSlash(p)), filepath.Join(realDir, filepath.FromSlash(dst)))
					ovErrno = overlay.Rename(ctx, p, dst)
					if realErr == nil {
						if explicitMtimes[p] {
							delete(explicitMtimes, p)
							explicitMtimes[dst] = true
						}
						for _, child := range allPaths {
							if strings.HasPrefix(child, p+"/") {
								suffix := strings.TrimPrefix(child, p+"/")
								if explicitMtimes[child] {
									delete(explicitMtimes, child)
									explicitMtimes[dst+"/"+suffix] = true
								}
							}
						}
					}
				case 5: // utimens on regular file
					mt := baseTime.Add(time.Duration(step+1) * time.Minute)
					trace = append(trace, fmt.Sprintf("utimens(%s)", p))
					abs := filepath.Join(realDir, filepath.FromSlash(p))
					info, err := os.Lstat(abs)
					if err != nil || info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
						continue
					}
					realErr = os.Chtimes(abs, mt, mt)
					ovErrno = overlay.Utimens(ctx, p, mt.UnixNano(), mt.UnixNano(), false)
					if realErr == nil {
						explicitMtimes[p] = true
					}
				}

				if (realErr == nil) != (ovErrno == pythonruntime.ErrnoSuccess) {
					t.Fatalf("step %d %v: error mismatch: real=%v overlay=%v", step, trace, realErr, ovErrno)
				}

				// Compare directory listings and full view after every step.
				assertDirListingParity(t, ctx, realDir, overlay, append([]string{"."}, topPaths...), step, trace)
				wantView := snapshotDiskTreeFull(t, realDir, explicitMtimes)
				gotView := snapshotOverlayView(t, ctx, overlay, allPaths, explicitMtimes)
				if len(gotView) != len(wantView) {
					t.Fatalf("step %d %v: view mismatch:\ngot:  %+v\nwant: %+v", step, trace, gotView, wantView)
				}
				for rel, want := range wantView {
					if got, ok := gotView[rel]; !ok || got != want {
						t.Fatalf("step %d %v: view[%s] = %+v (ok=%v), want %+v", step, trace, rel, got, ok, want)
					}
				}
			}

			report, err := overlay.Settle(ctx, true)
			if err != nil {
				t.Fatalf("settle %v failed: %v", trace, err)
			}
			if !report.CleanCompletion {
				t.Fatalf("settle %v not clean: %+v", trace, report)
			}

			wantDisk := snapshotDiskTreeFull(t, realDir, explicitMtimes)
			gotDisk := snapshotDiskTreeFull(t, overlayDir, explicitMtimes)
			if len(gotDisk) != len(wantDisk) {
				t.Fatalf("disk mismatch after %v:\ngot:  %+v\nwant: %+v", trace, gotDisk, wantDisk)
			}
			for rel, want := range wantDisk {
				if got, ok := gotDisk[rel]; !ok || got != want {
					t.Fatalf("disk[%s] after %v = %+v (ok=%v), want %+v", rel, trace, got, ok, want)
				}
			}
		})
	}
}

func TestPythonMutationDoorRefilledFolderAndSwappedChild(t *testing.T) {
	ctx := context.Background()

	t.Run("evacuate child move folder recreate folder and return child", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir A", os.MkdirAll(filepath.Join(dir, "A"), 0o755))
		testutil.FailErr(t, "write A/x", os.WriteFile(filepath.Join(dir, "A", "x"), []byte("payload\n"), 0o644))

		overlay := newTestPythonOverlay(t, dir, provenanceCtx(dir, &fakeSourceLedger{}))
		if errno := overlay.Rename(ctx, "A/x", "saved"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename A/x->saved: %v", errno)
		}
		if errno := overlay.Rename(ctx, "A", "B"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename A->B: %v", errno)
		}
		if errno := overlay.Mkdir(ctx, "A", 0o755); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("mkdir A: %v", errno)
		}
		if errno := overlay.Rename(ctx, "saved", "A/x"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename saved->A/x: %v", errno)
		}

		report, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle evacuate-and-return", err)
		if !report.CleanCompletion {
			t.Fatalf("expected clean completion, got %+v", report)
		}
		if got := mustReadFile(t, filepath.Join(dir, "A", "x")); got != "payload\n" {
			t.Fatalf("A/x = %q, want %q", got, "payload\n")
		}
		if _, err := os.Lstat(filepath.Join(dir, "B", "x")); !os.IsNotExist(err) {
			t.Fatalf("expected B/x absent (B empty), got %v", err)
		}
		if info, err := os.Stat(filepath.Join(dir, "B")); err != nil || !info.IsDir() {
			t.Fatalf("expected B to be an empty dir, got info=%v err=%v", info, err)
		}
	})

	t.Run("rename child inside folder then swap with existing empty folder", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir A", os.MkdirAll(filepath.Join(dir, "A"), 0o755))
		testutil.FailErr(t, "mkdir B", os.MkdirAll(filepath.Join(dir, "B"), 0o755))
		testutil.FailErr(t, "write A/x", os.WriteFile(filepath.Join(dir, "A", "x"), []byte("payload\n"), 0o644))

		overlay := newTestPythonOverlay(t, dir, provenanceCtx(dir, &fakeSourceLedger{}))
		for _, pair := range [][2]string{{"A/x", "A/y"}, {"A", "S"}, {"B", "A"}, {"S", "B"}} {
			if errno := overlay.Rename(ctx, pair[0], pair[1]); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("rename %s->%s: %v", pair[0], pair[1], errno)
			}
		}

		report, err := overlay.Settle(ctx, true)
		testutil.FailErr(t, "settle child rename + folder swap", err)
		if !report.CleanCompletion {
			t.Fatalf("expected clean completion, got %+v", report)
		}
		if got := mustReadFile(t, filepath.Join(dir, "B", "y")); got != "payload\n" {
			t.Fatalf("B/y = %q, want %q", got, "payload\n")
		}
		if _, err := os.Lstat(filepath.Join(dir, "B", "x")); !os.IsNotExist(err) {
			t.Fatalf("expected B/x absent, got %v", err)
		}
		if entries, err := os.ReadDir(filepath.Join(dir, "A")); err != nil || len(entries) != 0 {
			t.Fatalf("expected A empty dir, got entries=%v err=%v", entries, err)
		}
	})
}

type shortProgOp struct {
	kind string // "mkdir" or "rename"
	a, b string
}

type shortModelState struct {
	dirs [3]bool // A, B, S
	file string  // location of the single file x (e.g. "A/x", "S", "B/y")
}

func (s shortModelState) dirExists(name string) bool {
	switch name {
	case "A":
		return s.dirs[0]
	case "B":
		return s.dirs[1]
	case "S":
		return s.dirs[2]
	}
	return false
}

func (s *shortModelState) setDir(name string, exists bool) {
	switch name {
	case "A":
		s.dirs[0] = exists
	case "B":
		s.dirs[1] = exists
	case "S":
		s.dirs[2] = exists
	}
}

func enumerateShortPrograms(state shortModelState, maxDepth int, prefix []shortProgOp, out *[][]shortProgOp) {
	if len(prefix) > 0 {
		cp := make([]shortProgOp, len(prefix))
		copy(cp, prefix)
		*out = append(*out, cp)
	}
	if len(prefix) == maxDepth {
		return
	}
	topNames := []string{"A", "B", "S"}
	// 1. mkdir for absent top-level slots not occupied by the file.
	for _, d := range topNames {
		if !state.dirExists(d) && state.file != d {
			next := state
			next.setDir(d, true)
			enumerateShortPrograms(next, maxDepth, append(prefix, shortProgOp{kind: "mkdir", a: d}), out)
		}
	}
	// 2. rename existing dirs among topNames (into absent or empty dir).
	for _, src := range topNames {
		if !state.dirExists(src) {
			continue
		}
		for _, dst := range topNames {
			if dst == src || state.file == dst {
				continue
			}
			if state.dirExists(dst) {
				continue
			}
			next := state
			next.setDir(src, false)
			next.setDir(dst, true)
			if strings.HasPrefix(next.file, src+"/") {
				next.file = dst + strings.TrimPrefix(next.file, src)
			}
			enumerateShortPrograms(next, maxDepth, append(prefix, shortProgOp{kind: "rename", a: src, b: dst}), out)
		}
	}
	// 3. rename the file to S (if not a dir) or any <existing-dir>/{x,y}.
	if state.file != "" {
		var fileTargets []string
		if !state.dirExists("S") {
			fileTargets = append(fileTargets, "S")
		}
		for _, d := range topNames {
			if state.dirExists(d) {
				fileTargets = append(fileTargets, d+"/x", d+"/y")
			}
		}
		for _, dst := range fileTargets {
			if dst == state.file {
				continue
			}
			next := state
			next.file = dst
			enumerateShortPrograms(next, maxDepth, append(prefix, shortProgOp{kind: "rename", a: state.file, b: dst}), out)
		}
	}
}

func TestPythonMutationDoorExhaustiveShortPrograms(t *testing.T) {
	ctx := context.Background()
	start := time.Now()
	allPaths := []string{"A", "B", "S", "A/x", "A/y", "B/x", "B/y", "S/x", "S/y"}

	seeds := []struct {
		name  string
		state shortModelState
		dirs  []string
	}{
		{name: "one_folder", state: shortModelState{dirs: [3]bool{true, false, false}, file: "A/x"}, dirs: []string{"A"}},
		{name: "two_folders", state: shortModelState{dirs: [3]bool{true, true, false}, file: "A/x"}, dirs: []string{"A", "B"}},
	}

	totalPrograms := 0
	for _, seed := range seeds {
		var programs [][]shortProgOp
		enumerateShortPrograms(seed.state, 4, nil, &programs)
		for _, prog := range programs {
			totalPrograms++
			overlayDir := t.TempDir()
			realDir := t.TempDir()
			for _, root := range []string{overlayDir, realDir} {
				for _, d := range seed.dirs {
					testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(root, d), 0o755))
				}
				testutil.FailErr(t, "write A/x", os.WriteFile(filepath.Join(root, "A", "x"), []byte("v\n"), 0o644))
			}

			overlay := newTestPythonOverlay(t, overlayDir, provenanceCtx(overlayDir, &fakeSourceLedger{}))
			for _, op := range prog {
				switch op.kind {
				case "mkdir":
					testutil.FailErr(t, "real mkdir", os.Mkdir(filepath.Join(realDir, op.a), 0o755))
					if errno := overlay.Mkdir(ctx, op.a, 0o755); errno != pythonruntime.ErrnoSuccess {
						t.Fatalf("%s prog %+v: overlay mkdir %s: %v", seed.name, prog, op.a, errno)
					}
				case "rename":
					testutil.FailErr(t, "real rename", os.Rename(filepath.Join(realDir, filepath.FromSlash(op.a)), filepath.Join(realDir, filepath.FromSlash(op.b))))
					if errno := overlay.Rename(ctx, op.a, op.b); errno != pythonruntime.ErrnoSuccess {
						t.Fatalf("%s prog %+v: overlay rename %s->%s: %v", seed.name, prog, op.a, op.b, errno)
					}
				}
			}

			// Compare overlay view against real directory before settle.
			wantView := snapshotDiskTreeFull(t, realDir, nil)
			gotView := snapshotOverlayView(t, ctx, overlay, allPaths, nil)
			if len(gotView) != len(wantView) {
				t.Fatalf("%s prog %+v: view mismatch got=%+v want=%+v", seed.name, prog, gotView, wantView)
			}
			for rel, want := range wantView {
				if got, ok := gotView[rel]; !ok || got != want {
					t.Fatalf("%s prog %+v: view[%s] = %+v (ok=%v), want %+v", seed.name, prog, rel, got, ok, want)
				}
			}

			// Settle and compare final disk state.
			report, err := overlay.Settle(ctx, true)
			if err != nil || !report.CleanCompletion {
				t.Fatalf("%s prog %+v: settle failed: err=%v report=%+v", seed.name, prog, err, report)
			}
			gotDisk := snapshotDiskTreeFull(t, overlayDir, nil)
			if len(gotDisk) != len(wantView) {
				t.Fatalf("%s prog %+v: disk mismatch got=%+v want=%+v", seed.name, prog, gotDisk, wantView)
			}
			for rel, want := range wantView {
				if got, ok := gotDisk[rel]; !ok || got != want {
					t.Fatalf("%s prog %+v: disk[%s] = %+v (ok=%v), want %+v", seed.name, prog, rel, got, ok, want)
				}
			}
		}
	}
	t.Logf("exhaustive short programs: %d programs verified in %v", totalPrograms, time.Since(start))
}

func TestPythonMutationDoorSwapOpenFilesPreCheckAndReplacedFolder(t *testing.T) {
	ctx := context.Background()

	t.Run("swap of two open files edited before settle conflicts without leaving staging file", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("saved-A\n"), 0o644))
		testutil.FailErr(t, "write b.txt", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("saved-B\n"), 0o644))

		editor := &swapTestEditorBridge{
			dir: dir,
			drafts: map[string]pythondocuments.EditorDraft{
				"r1//a.txt": {DocumentID: "doc-a", Revision: "rev-1", Bytes: []byte("unsaved-A\n"), Dirty: true},
				"r1//b.txt": {DocumentID: "doc-b", Revision: "rev-1", Bytes: []byte("unsaved-B\n"), Dirty: true},
			},
		}
		overlay := newTestPythonOverlayWithDeps(t, dir, provenanceCtx(dir, &fakeSourceLedger{}), editor, nil)
		for _, pair := range [][2]string{{"a.txt", "tmp"}, {"b.txt", "a.txt"}, {"tmp", "b.txt"}} {
			if errno := overlay.Rename(ctx, pair[0], pair[1]); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("rename %s->%s: %v", pair[0], pair[1], errno)
			}
		}

		// User types in a.txt in the editor before Settle.
		editor.mu.Lock()
		editor.drafts["r1//a.txt"] = pythondocuments.EditorDraft{DocumentID: "doc-a", Revision: "rev-2", Bytes: []byte("typed-A\n"), Dirty: true}
		editor.mu.Unlock()

		_, err := overlay.Settle(ctx, true)
		var conflictErr *pythondocuments.RevisionConflictError
		if !errors.As(err, &conflictErr) {
			t.Fatalf("expected RevisionConflictError, got %v", err)
		}
		// Both editor drafts remain untouched and NO .pw-settle-* file exists on disk.
		editor.mu.Lock()
		gotA := string(editor.drafts["r1//a.txt"].Bytes)
		gotB := string(editor.drafts["r1//b.txt"].Bytes)
		editor.mu.Unlock()
		if gotA != "typed-A\n" || gotB != "unsaved-B\n" {
			t.Fatalf("editor drafts changed on conflict: a=%q b=%q", gotA, gotB)
		}
		entries, err := os.ReadDir(dir)
		testutil.FailErr(t, "readdir", err)
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".pw-settle-") {
				t.Fatalf("unexpected staging file left after pre-check conflict: %s", e.Name())
			}
		}
	})

	t.Run("swap stopped after first real file replaced keeps and names staging file", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "write a.txt", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("AAA\n"), 0o644))
		testutil.FailErr(t, "write b.txt", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("BBB\n"), 0o644))

		// Call 1 = staging create, Call 2 = first real target write, Call 3 = second real target write (fails!).
		overlay := newTestPythonOverlayWithDeps(t, dir, provenanceCtx(dir, &fakeSourceLedger{}), nil, func(inner pythondocuments.MutationDoor) pythondocuments.MutationDoor {
			return &failOnStepDoor{inner: inner, failAtCall: 3}
		})
		for _, pair := range [][2]string{{"a.txt", "tmp"}, {"b.txt", "a.txt"}, {"tmp", "b.txt"}} {
			if errno := overlay.Rename(ctx, pair[0], pair[1]); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("rename %s->%s: %v", pair[0], pair[1], errno)
			}
		}

		_, err := overlay.Settle(ctx, true)
		if !errors.Is(err, errInjectedStepFailure) {
			t.Fatalf("expected injected failure, got %v", err)
		}
		if !strings.Contains(err.Error(), ".pw-settle-1") {
			t.Fatalf("expected error to name .pw-settle-1 after first real replace, got %q", err.Error())
		}
		if _, statErr := os.Lstat(filepath.Join(dir, ".pw-settle-1")); statErr != nil {
			t.Fatalf("expected .pw-settle-1 to remain on disk: %v", statErr)
		}
	})

	t.Run("folder replaced between look and settle conflicts for simple rename ring and removal", func(t *testing.T) {
		replaceFolder := func(t *testing.T, dir, name, marker string) {
			t.Helper()
			// Create replacement sibling FIRST so inode cannot be reused.
			other := filepath.Join(dir, name+"-replacement")
			testutil.FailErr(t, "mkdir replacement", os.MkdirAll(other, 0o755))
			if marker != "" {
				testutil.FailErr(t, "write marker", os.WriteFile(filepath.Join(other, "marker.txt"), []byte(marker), 0o644))
			}
			orig := filepath.Join(dir, name)
			testutil.FailErr(t, "remove orig dir", os.RemoveAll(orig))
			testutil.FailErr(t, "rename replacement into place", os.Rename(other, orig))
		}

		// 1. Simple folder rename.
		dir1 := t.TempDir()
		testutil.FailErr(t, "mkdir d1", os.MkdirAll(filepath.Join(dir1, "d1"), 0o755))
		ov1 := newTestPythonOverlay(t, dir1, provenanceCtx(dir1, &fakeSourceLedger{}))
		if errno := ov1.Rename(ctx, "d1", "d2"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename d1->d2: %v", errno)
		}
		replaceFolder(t, dir1, "d1", "external\n")
		if _, err := ov1.Settle(ctx, true); err == nil {
			t.Fatal("expected conflict on replaced folder simple rename, got nil")
		}
		if _, err := os.Lstat(filepath.Join(dir1, "d2")); !os.IsNotExist(err) {
			t.Fatalf("expected d2 absent after conflict, got %v", err)
		}

		// 2. Folder ring swap.
		dir2 := t.TempDir()
		testutil.FailErr(t, "mkdir a", os.MkdirAll(filepath.Join(dir2, "a"), 0o755))
		testutil.FailErr(t, "mkdir b", os.MkdirAll(filepath.Join(dir2, "b"), 0o755))
		ov2 := newTestPythonOverlay(t, dir2, provenanceCtx(dir2, &fakeSourceLedger{}))
		for _, pair := range [][2]string{{"a", "tmp"}, {"b", "a"}, {"tmp", "b"}} {
			if errno := ov2.Rename(ctx, pair[0], pair[1]); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("rename %s->%s: %v", pair[0], pair[1], errno)
			}
		}
		replaceFolder(t, dir2, "a", "external-a\n")
		if _, err := ov2.Settle(ctx, true); err == nil {
			t.Fatal("expected conflict on replaced folder ring swap, got nil")
		}
		if got := mustReadFile(t, filepath.Join(dir2, "a", "marker.txt")); got != "external-a\n" {
			t.Fatalf("expected external folder a untouched, got %q", got)
		}

		// 3. Folder removal (rmdir).
		dir3 := t.TempDir()
		testutil.FailErr(t, "mkdir gone", os.MkdirAll(filepath.Join(dir3, "gone"), 0o755))
		ov3 := newTestPythonOverlay(t, dir3, provenanceCtx(dir3, &fakeSourceLedger{}))
		if errno := ov3.Rmdir(ctx, "gone"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rmdir gone: %v", errno)
		}
		replaceFolder(t, dir3, "gone", "")
		if _, err := ov3.Settle(ctx, true); err == nil {
			t.Fatal("expected conflict on replaced folder rmdir, got nil")
		}
		if _, err := os.Lstat(filepath.Join(dir3, "gone")); err != nil {
			t.Fatalf("expected replaced folder gone to remain untouched: %v", err)
		}
	})
}

func TestPythonMutationDoorRingFailureMatrixPreservesAllContent(t *testing.T) {
	ctx := context.Background()
	type ringItem struct {
		name string
		kind string // "file", "dir", "symlink"
		body string
	}
	rings := []struct {
		name    string
		items   []ringItem
		unsaved bool
	}{
		{"2_file_file", []ringItem{{"e0", "file", "F0\n"}, {"e1", "file", "F1\n"}}, false},
		{"2_file_file_unsaved", []ringItem{{"e0", "file", "F0\n"}, {"e1", "file", "F1\n"}}, true},
		{"2_file_dir", []ringItem{{"e0", "file", "F0\n"}, {"e1", "dir", "D1\n"}}, false},
		{"2_dir_file", []ringItem{{"e0", "dir", "D0\n"}, {"e1", "file", "F1\n"}}, false},
		{"2_dir_dir", []ringItem{{"e0", "dir", "D0\n"}, {"e1", "dir", "D1\n"}}, false},
		{"2_link_file", []ringItem{{"e0", "symlink", "target-0"}, {"e1", "file", "F1\n"}}, false},
		{"2_file_link", []ringItem{{"e0", "file", "F0\n"}, {"e1", "symlink", "target-1"}}, false},
		{"2_link_dir", []ringItem{{"e0", "symlink", "target-0"}, {"e1", "dir", "D1\n"}}, false},
		{"3_file_dir_link", []ringItem{{"e0", "file", "F0\n"}, {"e1", "dir", "D1\n"}, {"e2", "symlink", "target-2"}}, false},
		{"3_dir_link_file", []ringItem{{"e0", "dir", "D0\n"}, {"e1", "symlink", "target-1"}, {"e2", "file", "F2\n"}}, false},
		{"3_link_file_dir", []ringItem{{"e0", "symlink", "target-0"}, {"e1", "file", "F1\n"}, {"e2", "dir", "D2\n"}}, false},
		{"3_file_file_file_unsaved", []ringItem{{"e0", "file", "F0\n"}, {"e1", "file", "F1\n"}, {"e2", "file", "F2\n"}}, true},
	}

	readContent := func(root, name, kind string) (string, bool) {
		abs := filepath.Join(root, name)
		switch kind {
		case "file":
			b, err := os.ReadFile(abs)
			return string(b), err == nil
		case "dir":
			b, err := os.ReadFile(filepath.Join(abs, "inside.txt"))
			return string(b), err == nil
		case "symlink":
			tgt, err := os.Readlink(abs)
			return tgt, err == nil
		}
		return "", false
	}

	for _, ring := range rings {
		for failAt := 1; failAt <= len(ring.items)+2; failAt++ {
			t.Run(fmt.Sprintf("%s_fail_at_%d", ring.name, failAt), func(t *testing.T) {
				dir := t.TempDir()
				drafts := map[string]pythondocuments.EditorDraft{}
				for _, it := range ring.items {
					abs := filepath.Join(dir, it.name)
					switch it.kind {
					case "file":
						testutil.FailErr(t, "seed file", os.WriteFile(abs, []byte(it.body), 0o644))
						if ring.unsaved {
							drafts["r1//"+it.name] = pythondocuments.EditorDraft{
								DocumentID: "doc-" + it.name,
								Revision:   "rev-1",
								Bytes:      []byte("unsaved-" + it.body),
								Dirty:      true,
							}
						}
					case "dir":
						testutil.FailErr(t, "seed dir", os.MkdirAll(abs, 0o755))
						testutil.FailErr(t, "seed inside", os.WriteFile(filepath.Join(abs, "inside.txt"), []byte(it.body), 0o644))
					case "symlink":
						testutil.FailErr(t, "seed link", os.Symlink(it.body, abs))
					}
				}
				var editor pythondocuments.EditorBridge
				var fakeEd *swapTestEditorBridge
				if len(drafts) > 0 {
					fakeEd = &swapTestEditorBridge{dir: dir, drafts: drafts}
					editor = fakeEd
				}
				overlay := newTestPythonOverlayWithDeps(t, dir, provenanceCtx(dir, &fakeSourceLedger{}), editor, func(inner pythondocuments.MutationDoor) pythondocuments.MutationDoor {
					return &failOnStepDoor{inner: inner, failAtCall: failAt}
				})

				// Rotate ring: e0 -> tmp, e1 -> e0, ..., e_{n-1} -> e_{n-2}, tmp -> e_{n-1}.
				if errno := overlay.Rename(ctx, ring.items[0].name, "tmp-rot"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("rename %s->tmp-rot: %v", ring.items[0].name, errno)
				}
				for i := 1; i < len(ring.items); i++ {
					if errno := overlay.Rename(ctx, ring.items[i].name, ring.items[i-1].name); errno != pythonruntime.ErrnoSuccess {
						t.Fatalf("rename %s->%s: %v", ring.items[i].name, ring.items[i-1].name, errno)
					}
				}
				if errno := overlay.Rename(ctx, "tmp-rot", ring.items[len(ring.items)-1].name); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("rename tmp-rot->%s: %v", ring.items[len(ring.items)-1].name, errno)
				}

				report, err := overlay.Settle(ctx, true)
				// Collect every surviving content across all ring names, editor drafts, and any named staging path.
				found := make(map[string]bool)
				checkAt := func(name string) {
					for _, kind := range []string{"file", "dir", "symlink"} {
						if body, ok := readContent(dir, name, kind); ok {
							found[body] = true
						}
					}
				}
				for _, it := range ring.items {
					checkAt(it.name)
				}
				if fakeEd != nil {
					fakeEd.mu.Lock()
					for _, d := range fakeEd.drafts {
						found[string(d.Bytes)] = true
					}
					fakeEd.mu.Unlock()
				}
				if err != nil {
					for _, pub := range report.Published {
						if strings.HasPrefix(filepath.Base(pub.Target.RelPath), ".pw-settle-") {
							checkAt(pub.Target.RelPath)
						}
					}
					if strings.Contains(err.Error(), ".pw-settle-1") {
						checkAt(".pw-settle-1")
					}
				}

				for _, it := range ring.items {
					want := it.body
					if ring.unsaved && it.kind == "file" {
						want = "unsaved-" + it.body
					}
					if !found[want] {
						t.Fatalf("lost content %q for %s (err=%v, published=%+v, found=%v)", want, it.name, err, report.Published, found)
					}
				}
			})
		}
	}

	// removeStagingPath must refuse StagingOriginal even if called directly.
	dir := t.TempDir()
	testutil.FailErr(t, "seed orig", os.WriteFile(filepath.Join(dir, ".pw-settle-1"), []byte("sole-copy"), 0o644))
	door := NewPythonMutationDoor(provenanceCtx(dir, &fakeSourceLedger{}), []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}})
	if _, err := door.RemovePath(ctx, pythondocuments.PublishDeleteRequest{
		Target:          pythonruntime.CanonicalTarget{RootID: "r1", RelPath: ".pw-settle-1"},
		BaseRevision:    pythondocuments.DocumentRevision{RootID: "r1", DiskSHA256: pythondocuments.SHA256Hex([]byte("sole-copy"))},
		InternalStaging: true,
		StagingKind:     pythondocuments.StagingOriginal,
	}); err == nil {
		t.Fatal("expected removeStagingPath to refuse StagingOriginal")
	}
	if got := mustReadFile(t, filepath.Join(dir, ".pw-settle-1")); got != "sole-copy" {
		t.Fatalf("original staging file was modified/removed: %q", got)
	}
}

func overlayReadAll(t *testing.T, ctx context.Context, overlay *pythondocuments.OverlayAdapter, rel string) []byte {
	t.Helper()
	f, errno := overlay.Open(ctx, pythonruntime.OpenRequest{Path: rel, Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("overlay open read %s: %v", rel, errno)
	}
	defer func() { _ = f.Close() }()
	var out []byte
	buf := make([]byte, 4096)
	for {
		n, rerrno := f.Read(buf)
		if rerrno != pythonruntime.ErrnoSuccess {
			t.Fatalf("overlay read %s: %v", rel, rerrno)
		}
		if n == 0 {
			break
		}
		out = append(out, buf[:n]...)
	}
	return out
}

func overlayWriteAll(t *testing.T, ctx context.Context, overlay *pythondocuments.OverlayAdapter, rel string, data []byte) {
	t.Helper()
	f, errno := overlay.Open(ctx, pythonruntime.OpenRequest{
		Path:  rel,
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
		Mode:  0o644,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("overlay open write %s: %v", rel, errno)
	}
	if _, werrno := f.Write(data); werrno != pythonruntime.ErrnoSuccess {
		_ = f.Close()
		t.Fatalf("overlay write %s: %v", rel, werrno)
	}
	if cerrno := f.Close(); cerrno != pythonruntime.ErrnoSuccess {
		t.Fatalf("overlay close %s: %v", rel, cerrno)
	}
}

func mustReadFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	testutil.FailErr(t, "read "+path, err)
	return string(b)
}

func TestPythonMutationDoorPreSettleChecksEveryVersionBeforeFirstWrite(t *testing.T) {
	ctx := context.Background()

	type planCase struct {
		name    string
		seed    map[string]string
		dirs    []string
		run     func(t *testing.T, ov *pythondocuments.OverlayAdapter)
		targets []string // each involved file mutated once from outside before Settle
	}

	cases := []planCase{
		{
			name: "move",
			seed: map[string]string{"a.txt": "alpha\n", "b.txt": "beta\n"},
			run: func(t *testing.T, ov *pythondocuments.OverlayAdapter) {
				if errno := ov.Rename(ctx, "a.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("rename a->b: %v", errno)
				}
			},
			targets: []string{"a.txt", "b.txt"},
		},
		{
			name: "refilled_move",
			seed: map[string]string{"a.txt": "alpha\n", "b.txt": "beta\n"},
			run: func(t *testing.T, ov *pythondocuments.OverlayAdapter) {
				if errno := ov.Rename(ctx, "a.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("rename a->b: %v", errno)
				}
				overlayWriteAll(t, ctx, ov, "a.txt", []byte("new-alpha\n"))
			},
			targets: []string{"a.txt", "b.txt"},
		},
		{
			name: "ring",
			seed: map[string]string{"a.txt": "alpha\n", "b.txt": "beta\n"},
			run: func(t *testing.T, ov *pythondocuments.OverlayAdapter) {
				if errno := ov.Rename(ctx, "a.txt", "tmp.txt"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("a->tmp: %v", errno)
				}
				if errno := ov.Rename(ctx, "b.txt", "a.txt"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("b->a: %v", errno)
				}
				if errno := ov.Rename(ctx, "tmp.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("tmp->b: %v", errno)
				}
			},
			targets: []string{"a.txt", "b.txt"},
		},
		{
			name: "chain",
			seed: map[string]string{"a.txt": "alpha\n", "b.txt": "beta\n", "c.txt": "gamma\n"},
			run: func(t *testing.T, ov *pythondocuments.OverlayAdapter) {
				if errno := ov.Rename(ctx, "b.txt", "c.txt"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("b->c: %v", errno)
				}
				if errno := ov.Rename(ctx, "a.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("a->b: %v", errno)
				}
			},
			targets: []string{"a.txt", "b.txt", "c.txt"},
		},
		{
			name: "folder_with_children",
			dirs: []string{"dirA"},
			seed: map[string]string{"dirA/one.txt": "one\n", "dirA/two.txt": "two\n"},
			run: func(t *testing.T, ov *pythondocuments.OverlayAdapter) {
				overlayWriteAll(t, ctx, ov, "dirA/one.txt", []byte("one-edited\n"))
				if errno := ov.Rename(ctx, "dirA", "dirB"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("dirA->dirB: %v", errno)
				}
			},
			targets: []string{"dirA/one.txt", "dirA"},
		},
	}

	for _, tc := range cases {
		for _, mutateRel := range tc.targets {
			t.Run(tc.name+"_external_change_"+strings.ReplaceAll(mutateRel, "/", "_"), func(t *testing.T) {
				dir := t.TempDir()
				for _, d := range tc.dirs {
					testutil.FailErr(t, "mkdir "+d, os.MkdirAll(filepath.Join(dir, filepath.FromSlash(d)), 0o755))
				}
				for rel, body := range tc.seed {
					abs := filepath.Join(dir, filepath.FromSlash(rel))
					testutil.FailErr(t, "mkdir parent", os.MkdirAll(filepath.Dir(abs), 0o755))
					testutil.FailErr(t, "seed "+rel, os.WriteFile(abs, []byte(body), 0o644))
				}
				ov := newTestPythonOverlay(t, dir, provenanceCtx(dir, &fakeSourceLedger{}))
				tc.run(t, ov)

				// Mutate mutateRel externally before Settle.
				mutAbs := filepath.Join(dir, filepath.FromSlash(mutateRel))
				if info, err := os.Lstat(mutAbs); err == nil && info.IsDir() {
					other := filepath.Join(dir, "replaced-dir-holder")
					testutil.FailErr(t, "mkdir other", os.Mkdir(other, 0o755))
					for rel, body := range tc.seed {
						if strings.HasPrefix(rel, mutateRel+"/") {
							sub := strings.TrimPrefix(rel, mutateRel+"/")
							testutil.FailErr(t, "copy child", os.WriteFile(filepath.Join(other, filepath.FromSlash(sub)), []byte(body), 0o644))
						}
					}
					testutil.FailErr(t, "remove old dir", os.RemoveAll(mutAbs))
					testutil.FailErr(t, "swap in new dir", os.Rename(other, mutAbs))
				} else {
					testutil.FailErr(t, "external edit "+mutateRel, os.WriteFile(mutAbs, []byte("external-override\n"), 0o644))
				}
				before := snapshotDiskTreeFull(t, dir, nil)

				report, err := ov.Settle(ctx, true)
				if err == nil {
					t.Fatalf("expected conflict on %s, got nil", mutateRel)
				}
				var revErr *pythondocuments.RevisionConflictError
				if !errors.As(err, &revErr) {
					t.Fatalf("expected RevisionConflictError, got %T: %v", err, err)
				}
				if len(report.Published) != 0 {
					t.Fatalf("expected 0 published steps on pre-settle conflict, got %+v", report.Published)
				}
				if len(report.Conflicts) != 1 || report.Conflicts[0].Target.RelPath != mutateRel {
					t.Fatalf("report.Conflicts = %+v, want conflict naming %q", report.Conflicts, mutateRel)
				}
				after := snapshotDiskTreeFull(t, dir, nil)
				if !reflect.DeepEqual(before, after) {
					t.Fatalf("disk changed despite pre-settle conflict:\nbefore=%+v\nafter=%+v", before, after)
				}
			})
		}
	}

	t.Run("refilled_move_with_unsaved_editor_draft_changed_externally", func(t *testing.T) {
		verifyRefilledMoveEditorConflict(t, ctx)
	})

	t.Run("unreadable_origin_returns_refusal_not_conflict", func(t *testing.T) {
		verifyUnreadableOriginRefusal(t, ctx)
	})
}

func verifyRefilledMoveEditorConflict(t *testing.T, ctx context.Context) {
	t.Helper()
	dir := t.TempDir()
	testutil.FailErr(t, "seed a", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("disk-a\n"), 0o644))
	testutil.FailErr(t, "seed b", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("disk-b\n"), 0o644))

	fakeEd := &swapTestEditorBridge{dir: dir, drafts: map[string]pythondocuments.EditorDraft{
		"r1//a.txt": {DocumentID: "doc-a", Revision: "rev-a-1", Bytes: []byte("unsaved-a\n"), Dirty: true},
	}}
	roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
	door := NewPythonMutationDoor(provenanceCtx(dir, &fakeSourceLedger{}), roots)
	store := pythondocuments.NewHostDocumentStore(roots, fakeEd, door)
	ov := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
		ExecutionID: "exec-precheck-ed",
		Store:       store,
		Roots:       []pythondocuments.RootSpec{{ID: "r1", GuestPath: "/workspace", PhysicalDir: dir, Default: true}},
	})

	if errno := ov.Rename(ctx, "a.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename a->b: %v", errno)
	}
	overlayWriteAll(t, ctx, ov, "a.txt", []byte("new-a\n"))

	// User edits unsaved draft of a.txt before settlement.
	fakeEd.mu.Lock()
	fakeEd.drafts["r1//a.txt"] = pythondocuments.EditorDraft{DocumentID: "doc-a", Revision: "rev-a-2", Bytes: []byte("user-typed\n"), Dirty: true}
	fakeEd.mu.Unlock()

	report, err := ov.Settle(ctx, true)
	if err == nil {
		t.Fatal("expected conflict when unsaved editor draft of a.txt changed")
	}
	if len(report.Published) != 0 || len(report.Conflicts) != 1 || report.Conflicts[0].Target.RelPath != "a.txt" {
		t.Fatalf("unexpected report: published=%+v conflicts=%+v", report.Published, report.Conflicts)
	}
	if got := mustReadFile(t, filepath.Join(dir, "b.txt")); got != "disk-b\n" {
		t.Fatalf("b.txt was modified despite conflict on a.txt: %q", got)
	}
}

func verifyUnreadableOriginRefusal(t *testing.T, ctx context.Context) {
	t.Helper()
	if os.Geteuid() == 0 {
		t.Skip("chmod 000 does not deny read as root")
	}
	dir := t.TempDir()
	aAbs := filepath.Join(dir, "a.txt")
	testutil.FailErr(t, "seed a", os.WriteFile(aAbs, []byte("alpha\n"), 0o644))
	testutil.FailErr(t, "seed b", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("beta\n"), 0o644))

	ov := newTestPythonOverlay(t, dir, provenanceCtx(dir, &fakeSourceLedger{}))
	if errno := ov.Rename(ctx, "a.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("rename a->b: %v", errno)
	}
	overlayWriteAll(t, ctx, ov, "a.txt", []byte("new-a\n"))

	testutil.FailErr(t, "chmod 000 a.txt", os.Chmod(aAbs, 0o000))
	t.Cleanup(func() { _ = os.Chmod(aAbs, 0o644) })

	report, err := ov.Settle(ctx, true)
	if err == nil {
		t.Fatal("expected refusal error when origin a.txt is unreadable")
	}
	var revErr *pythondocuments.RevisionConflictError
	if errors.As(err, &revErr) || len(report.Conflicts) != 0 {
		t.Fatalf("unreadable origin must be a refusal, not a conflict: err=%v conflicts=%+v", err, report.Conflicts)
	}
	if len(report.Published) != 0 {
		t.Fatalf("expected 0 published steps on unreadable origin refusal, got %+v", report.Published)
	}
	if got := mustReadFile(t, filepath.Join(dir, "b.txt")); got != "beta\n" {
		t.Fatalf("b.txt was modified despite unreadable origin refusal: %q", got)
	}
}

type faultOutcomeMode int

const (
	faultBeforeEffect faultOutcomeMode = iota
	faultAfterEffectUncertain
	faultAfterEffectApplied
)

type faultOutcomeDoor struct {
	inner      pythondocuments.MutationDoor
	failAtCall int
	mode       faultOutcomeMode
	calls      int
}

func (d *faultOutcomeDoor) wrap(call func() (pythondocuments.PublishResult, error)) (pythondocuments.PublishResult, error) {
	d.calls++
	if d.calls != d.failAtCall {
		return call()
	}
	switch d.mode {
	case faultBeforeEffect:
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged}, errors.New("injected pre-effect failure")
	case faultAfterEffectUncertain:
		_, _ = call()
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeUnknown}, errors.New("injected post-effect sync failure")
	case faultAfterEffectApplied:
		res, _ := call()
		res.Outcome = pythondocuments.PublishOutcomeChanged
		return res, &sourceeffect.AppliedError{Cause: errors.New("injected journal write failure")}
	default:
		return call()
	}
}

func (d *faultOutcomeDoor) ApplyFile(ctx context.Context, req pythondocuments.PublishWriteRequest) (pythondocuments.PublishResult, error) {
	return d.wrap(func() (pythondocuments.PublishResult, error) { return d.inner.ApplyFile(ctx, req) })
}

func (d *faultOutcomeDoor) RemovePath(ctx context.Context, req pythondocuments.PublishDeleteRequest) (pythondocuments.PublishResult, error) {
	return d.wrap(func() (pythondocuments.PublishResult, error) { return d.inner.RemovePath(ctx, req) })
}

func (d *faultOutcomeDoor) RenamePath(ctx context.Context, req pythondocuments.PublishMoveRequest) (pythondocuments.PublishResult, error) {
	return d.wrap(func() (pythondocuments.PublishResult, error) { return d.inner.RenamePath(ctx, req) })
}

func (d *faultOutcomeDoor) MkdirPath(ctx context.Context, req pythondocuments.PublishMkdirRequest) (pythondocuments.PublishResult, error) {
	return d.wrap(func() (pythondocuments.PublishResult, error) { return d.inner.MkdirPath(ctx, req) })
}

func (d *faultOutcomeDoor) SetTimesPath(ctx context.Context, req pythondocuments.PublishSetTimesRequest) (pythondocuments.PublishResult, error) {
	return d.wrap(func() (pythondocuments.PublishResult, error) { return d.inner.SetTimesPath(ctx, req) })
}

func collectAllRegularContents(t *testing.T, dir string) map[string]string {
	t.Helper()
	out := make(map[string]string)
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() || d.Type()&os.ModeSymlink != 0 {
			return nil
		}
		rel, err := filepath.Rel(dir, p)
		if err != nil {
			return err
		}
		raw, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		out[filepath.ToSlash(rel)] = string(raw)
		return nil
	})
	testutil.FailErr(t, "walk dir", err)
	return out
}

func TestPythonMutationDoorOutcomeAwareFailures(t *testing.T) {
	ctx := context.Background()
	scenarios := []struct {
		name      string
		failCalls []int
		hasStage  bool
		seed      func(t *testing.T, dir string)
		run       func(t *testing.T, ctx context.Context, ov *pythondocuments.OverlayAdapter)
		required  []string
	}{
		{
			name:      "swap",
			failCalls: []int{2},
			hasStage:  true,
			seed: func(t *testing.T, dir string) {
				testutil.FailErr(t, "a", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha\n"), 0o644))
				testutil.FailErr(t, "b", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("beta\n"), 0o644))
			},
			run: func(t *testing.T, ctx context.Context, ov *pythondocuments.OverlayAdapter) {
				for _, pair := range [][2]string{{"a.txt", "tmp.txt"}, {"b.txt", "a.txt"}, {"tmp.txt", "b.txt"}} {
					if errno := ov.Rename(ctx, pair[0], pair[1]); errno != pythonruntime.ErrnoSuccess {
						t.Fatalf("rename %s->%s: %v", pair[0], pair[1], errno)
					}
				}
			},
			required: []string{"alpha\n", "beta\n"},
		},
		{
			name:      "ring_of_three",
			failCalls: []int{2, 3},
			hasStage:  true,
			seed: func(t *testing.T, dir string) {
				testutil.FailErr(t, "a", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha\n"), 0o644))
				testutil.FailErr(t, "b", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("beta\n"), 0o644))
				testutil.FailErr(t, "c", os.WriteFile(filepath.Join(dir, "c.txt"), []byte("gamma\n"), 0o644))
			},
			run: func(t *testing.T, ctx context.Context, ov *pythondocuments.OverlayAdapter) {
				for _, pair := range [][2]string{{"a.txt", "tmp.txt"}, {"b.txt", "a.txt"}, {"c.txt", "b.txt"}, {"tmp.txt", "c.txt"}} {
					if errno := ov.Rename(ctx, pair[0], pair[1]); errno != pythonruntime.ErrnoSuccess {
						t.Fatalf("rename %s->%s: %v", pair[0], pair[1], errno)
					}
				}
			},
			required: []string{"alpha\n", "beta\n", "gamma\n"},
		},
		{
			name:      "chain",
			failCalls: []int{1, 2},
			hasStage:  false,
			seed: func(t *testing.T, dir string) {
				testutil.FailErr(t, "a", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha\n"), 0o644))
				testutil.FailErr(t, "b", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("beta\n"), 0o644))
			},
			run: func(t *testing.T, ctx context.Context, ov *pythondocuments.OverlayAdapter) {
				if errno := ov.Rename(ctx, "b.txt", "c.txt"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("rename b->c: %v", errno)
				}
				if errno := ov.Rename(ctx, "a.txt", "b.txt"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("rename a->b: %v", errno)
				}
			},
			required: []string{"alpha\n", "beta\n"},
		},
		{
			name:      "folder_with_children",
			failCalls: []int{2},
			hasStage:  true,
			seed: func(t *testing.T, dir string) {
				testutil.FailErr(t, "dirA", os.MkdirAll(filepath.Join(dir, "dirA"), 0o755))
				testutil.FailErr(t, "dirB", os.MkdirAll(filepath.Join(dir, "dirB"), 0o755))
				testutil.FailErr(t, "one", os.WriteFile(filepath.Join(dir, "dirA", "one.txt"), []byte("one\n"), 0o644))
				testutil.FailErr(t, "two", os.WriteFile(filepath.Join(dir, "dirB", "two.txt"), []byte("two\n"), 0o644))
			},
			run: func(t *testing.T, ctx context.Context, ov *pythondocuments.OverlayAdapter) {
				for _, pair := range [][2]string{{"dirA", "tmp"}, {"dirB", "dirA"}, {"tmp", "dirB"}} {
					if errno := ov.Rename(ctx, pair[0], pair[1]); errno != pythonruntime.ErrnoSuccess {
						t.Fatalf("rename %s->%s: %v", pair[0], pair[1], errno)
					}
				}
			},
			required: []string{"one\n", "two\n"},
		},
	}

	modes := []struct {
		name string
		mode faultOutcomeMode
	}{
		{"before_effect", faultBeforeEffect},
		{"after_effect_uncertain", faultAfterEffectUncertain},
		{"after_effect_applied_error", faultAfterEffectApplied},
	}

	for _, sc := range scenarios {
		for _, failCall := range sc.failCalls {
			for _, m := range modes {
				t.Run(fmt.Sprintf("%s/call%d/%s", sc.name, failCall, m.name), func(t *testing.T) {
					dir := t.TempDir()
					sc.seed(t, dir)
					ov := newTestPythonOverlayWithDeps(t, dir, provenanceCtx(dir, &fakeSourceLedger{}), nil, func(inner pythondocuments.MutationDoor) pythondocuments.MutationDoor {
						return &faultOutcomeDoor{inner: inner, failAtCall: failCall, mode: m.mode}
					})
					sc.run(t, ctx, ov)
					report, err := ov.Settle(ctx, true)
					if err == nil {
						t.Fatal("expected settlement error on injected fault")
					}
					files := collectAllRegularContents(t, dir)
					for _, req := range sc.required {
						found := false
						for _, body := range files {
							if body == req {
								found = true
								break
							}
						}
						if !found {
							t.Fatalf("original content %q lost on disk; files=%v report=%+v", req, files, report)
						}
					}
					if sc.hasStage && failCall == 2 {
						switch m.mode {
						case faultBeforeEffect:
							if strings.Contains(report.PartialFailureError, ".pw-settle-") {
								t.Fatalf("before-effect failure at first replace should clean/restore staging, got err=%q", report.PartialFailureError)
							}
							if _, statErr := os.Lstat(filepath.Join(dir, ".pw-settle-1")); !os.IsNotExist(statErr) {
								t.Fatalf("before-effect failure should not leave .pw-settle-1 on disk, stat err=%v", statErr)
							}
						case faultAfterEffectUncertain, faultAfterEffectApplied:
							if !strings.Contains(report.PartialFailureError, ".pw-settle-1") {
								t.Fatalf("post-effect failure at first replace must retain and name .pw-settle-1, got err=%q", report.PartialFailureError)
							}
							if _, statErr := os.Lstat(filepath.Join(dir, ".pw-settle-1")); statErr != nil {
								t.Fatalf("named staging path .pw-settle-1 missing on disk: %v", statErr)
							}
						}
					}
					if m.mode == faultAfterEffectApplied {
						if len(report.Published) == 0 {
							t.Fatalf("applied error must record committed step in report.Published, got %+v", report)
						}
					}
				})
			}
		}
	}
}

func TestRenamedFolderModifiedChildCases(t *testing.T) {
	ctx := context.Background()

	t.Run("rename_dir_and_overwrite_child", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(dir, "dir1"), 0o755))
		testutil.FailErr(t, "seed a", os.WriteFile(filepath.Join(dir, "dir1", "a.txt"), []byte("old-a\n"), 0o644))
		testutil.FailErr(t, "seed b", os.WriteFile(filepath.Join(dir, "dir1", "b.txt"), []byte("old-b\n"), 0o644))

		ov := newTestPythonOverlay(t, dir, provenanceCtx(dir, &fakeSourceLedger{}))
		if errno := ov.Rename(ctx, "dir1", "dir2"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename dir1->dir2: %v", errno)
		}
		overlayWriteAll(t, ctx, ov, "dir2/a.txt", []byte("new-a\n"))

		if _, err := ov.Settle(ctx, true); err != nil {
			t.Fatalf("Settle failed: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(dir, "dir1")); !os.IsNotExist(err) {
			t.Fatalf("dir1 should be gone, stat err=%v", err)
		}
		if got := mustReadFile(t, filepath.Join(dir, "dir2", "a.txt")); got != "new-a\n" {
			t.Fatalf("dir2/a.txt = %q, want %q", got, "new-a\n")
		}
		if got := mustReadFile(t, filepath.Join(dir, "dir2", "b.txt")); got != "old-b\n" {
			t.Fatalf("dir2/b.txt = %q, want %q", got, "old-b\n")
		}
	})

	t.Run("nested_dir_rename_and_overwrite_child", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(dir, "dir1", "sub"), 0o755))
		testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(dir, "dir1", "sub", "a.txt"), []byte("old\n"), 0o644))

		ov := newTestPythonOverlay(t, dir, provenanceCtx(dir, &fakeSourceLedger{}))
		if errno := ov.Rename(ctx, "dir1", "dir2"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename dir1->dir2: %v", errno)
		}
		overlayWriteAll(t, ctx, ov, "dir2/sub/a.txt", []byte("new-nested\n"))

		if _, err := ov.Settle(ctx, true); err != nil {
			t.Fatalf("Settle failed: %v", err)
		}
		if got := mustReadFile(t, filepath.Join(dir, "dir2", "sub", "a.txt")); got != "new-nested\n" {
			t.Fatalf("dir2/sub/a.txt = %q, want %q", got, "new-nested\n")
		}
	})

	t.Run("move_within_renamed_dir_and_edit", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(dir, "dir1"), 0o755))
		testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(dir, "dir1", "a.txt"), []byte("old\n"), 0o644))

		ov := newTestPythonOverlay(t, dir, provenanceCtx(dir, &fakeSourceLedger{}))
		if errno := ov.Rename(ctx, "dir1", "dir2"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename dir1->dir2: %v", errno)
		}
		if errno := ov.Rename(ctx, "dir2/a.txt", "dir2/c.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename dir2/a.txt->dir2/c.txt: %v", errno)
		}
		overlayWriteAll(t, ctx, ov, "dir2/c.txt", []byte("moved-and-edited\n"))

		if _, err := ov.Settle(ctx, true); err != nil {
			t.Fatalf("Settle failed: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(dir, "dir2", "a.txt")); !os.IsNotExist(err) {
			t.Fatalf("dir2/a.txt should be gone, err=%v", err)
		}
		if got := mustReadFile(t, filepath.Join(dir, "dir2", "c.txt")); got != "moved-and-edited\n" {
			t.Fatalf("dir2/c.txt = %q, want %q", got, "moved-and-edited\n")
		}
	})

	t.Run("move_out_of_renamed_dir", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(dir, "dir1"), 0o755))
		testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(dir, "dir1", "a.txt"), []byte("old\n"), 0o644))

		ov := newTestPythonOverlay(t, dir, provenanceCtx(dir, &fakeSourceLedger{}))
		if errno := ov.Rename(ctx, "dir1", "dir2"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename dir1->dir2: %v", errno)
		}
		if errno := ov.Rename(ctx, "dir2/a.txt", "out.txt"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename dir2/a.txt->out.txt: %v", errno)
		}
		overlayWriteAll(t, ctx, ov, "out.txt", []byte("moved-out\n"))

		if _, err := ov.Settle(ctx, true); err != nil {
			t.Fatalf("Settle failed: %v", err)
		}
		if _, err := os.Lstat(filepath.Join(dir, "dir2", "a.txt")); !os.IsNotExist(err) {
			t.Fatalf("dir2/a.txt should be gone, err=%v", err)
		}
		if got := mustReadFile(t, filepath.Join(dir, "out.txt")); got != "moved-out\n" {
			t.Fatalf("out.txt = %q, want %q", got, "moved-out\n")
		}
	})

	t.Run("new_file_under_old_dir_name", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(dir, "dir1"), 0o755))
		testutil.FailErr(t, "seed", os.WriteFile(filepath.Join(dir, "dir1", "a.txt"), []byte("old\n"), 0o644))

		ov := newTestPythonOverlay(t, dir, provenanceCtx(dir, &fakeSourceLedger{}))
		if errno := ov.Rename(ctx, "dir1", "dir2"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename dir1->dir2: %v", errno)
		}
		if errno := ov.Mkdir(ctx, "dir1", 0o755); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("mkdir dir1: %v", errno)
		}
		overlayWriteAll(t, ctx, ov, "dir1/a.txt", []byte("fresh-under-old\n"))

		if _, err := ov.Settle(ctx, true); err != nil {
			t.Fatalf("Settle failed: %v", err)
		}
		if got := mustReadFile(t, filepath.Join(dir, "dir2", "a.txt")); got != "old\n" {
			t.Fatalf("dir2/a.txt = %q, want %q", got, "old\n")
		}
		if got := mustReadFile(t, filepath.Join(dir, "dir1", "a.txt")); got != "fresh-under-old\n" {
			t.Fatalf("dir1/a.txt = %q, want %q", got, "fresh-under-old\n")
		}
	})

	t.Run("swap_inside_renamed_dir_with_existing_staging_file", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(dir, "old"), 0o755))
		testutil.FailErr(t, "seed a", os.WriteFile(filepath.Join(dir, "old", "a.txt"), []byte("alpha\n"), 0o644))
		testutil.FailErr(t, "seed b", os.WriteFile(filepath.Join(dir, "old", "b.txt"), []byte("beta\n"), 0o644))
		testutil.FailErr(t, "seed staging", os.WriteFile(filepath.Join(dir, "old", ".pw-settle-1"), []byte("keep-staging\n"), 0o644))

		ov := newTestPythonOverlay(t, dir, provenanceCtx(dir, &fakeSourceLedger{}))
		if errno := ov.Rename(ctx, "old", "new"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("rename old->new: %v", errno)
		}
		for _, pair := range [][2]string{{"new/a.txt", "new/tmp.txt"}, {"new/b.txt", "new/a.txt"}, {"new/tmp.txt", "new/b.txt"}} {
			if errno := ov.Rename(ctx, pair[0], pair[1]); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("rename %s->%s: %v", pair[0], pair[1], errno)
			}
		}
		if _, err := ov.Settle(ctx, true); err != nil {
			t.Fatalf("Settle failed: %v", err)
		}
		if got := mustReadFile(t, filepath.Join(dir, "new", "a.txt")); got != "beta\n" {
			t.Fatalf("new/a.txt = %q, want beta", got)
		}
		if got := mustReadFile(t, filepath.Join(dir, "new", "b.txt")); got != "alpha\n" {
			t.Fatalf("new/b.txt = %q, want alpha", got)
		}
		if got := mustReadFile(t, filepath.Join(dir, "new", ".pw-settle-1")); got != "keep-staging\n" {
			t.Fatalf("new/.pw-settle-1 = %q, want keep-staging", got)
		}
	})
}

func TestRenamedFolderGeneratedEquivalence(t *testing.T) {
	ctx := context.Background()
	names := []string{"d1", "d2", "d1/a", "d1/b", "d2/a", "d2/b", "top"}
	for seed := int64(1); seed <= 35; seed++ {
		rng := rand.New(rand.NewSource(seed * 9973))
		refDir := t.TempDir()
		ovDir := t.TempDir()
		for _, d := range []string{refDir, ovDir} {
			testutil.FailErr(t, "seed d1", os.MkdirAll(filepath.Join(d, "d1"), 0o755))
			testutil.FailErr(t, "seed d1/a", os.WriteFile(filepath.Join(d, "d1", "a"), []byte("init-d1-a\n"), 0o644))
			testutil.FailErr(t, "seed d1/b", os.WriteFile(filepath.Join(d, "d1", "b"), []byte("init-d1-b\n"), 0o644))
			testutil.FailErr(t, "seed d1/.pw-settle-1", os.WriteFile(filepath.Join(d, "d1", ".pw-settle-1"), []byte("pre-d1-stage\n"), 0o644))
			testutil.FailErr(t, "seed .pw-settle-1", os.WriteFile(filepath.Join(d, ".pw-settle-1"), []byte("pre-root-stage\n"), 0o644))
			testutil.FailErr(t, "seed top", os.WriteFile(filepath.Join(d, "top"), []byte("init-top\n"), 0o644))
		}
		ov := newTestPythonOverlay(t, ovDir, provenanceCtx(ovDir, &fakeSourceLedger{}))
		for step := 0; step < 5; step++ {
			op := rng.Intn(5)
			a := names[rng.Intn(len(names))]
			b := names[rng.Intn(len(names))]
			switch op {
			case 0: // rename
				refErr := os.Rename(filepath.Join(refDir, filepath.FromSlash(a)), filepath.Join(refDir, filepath.FromSlash(b)))
				ovErrno := ov.Rename(ctx, a, b)
				if (refErr == nil) != (ovErrno == pythonruntime.ErrnoSuccess) {
					t.Fatalf("seed %d step %d rename(%s,%s): os=%v ov=%v", seed, step, a, b, refErr, ovErrno)
				}
			case 1: // write
				body := []byte(fmt.Sprintf("seed-%d-step-%d\n", seed, step))
				refErr := os.WriteFile(filepath.Join(refDir, filepath.FromSlash(a)), body, 0o644)
				h, ovErrno := ov.Open(ctx, pythonruntime.OpenRequest{
					Path:  a,
					Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
					Mode:  0o644,
				})
				if ovErrno == pythonruntime.ErrnoSuccess {
					_, ovErrno = h.Write(body)
					_ = h.Close()
				}
				if (refErr == nil) != (ovErrno == pythonruntime.ErrnoSuccess) {
					t.Fatalf("seed %d step %d write(%s): os=%v ov=%v", seed, step, a, refErr, ovErrno)
				}
			case 2: // unlink
				refErr := os.Remove(filepath.Join(refDir, filepath.FromSlash(a)))
				ovErrno := ov.Unlink(ctx, a)
				if ovErrno == pythonruntime.ErrnoEISDIR || ovErrno == pythonruntime.ErrnoEPERM {
					ovErrno = ov.Rmdir(ctx, a)
				}
				if (refErr == nil) != (ovErrno == pythonruntime.ErrnoSuccess) {
					t.Fatalf("seed %d step %d remove(%s): os=%v ov=%v", seed, step, a, refErr, ovErrno)
				}
			case 3: // mkdir
				refErr := os.Mkdir(filepath.Join(refDir, filepath.FromSlash(a)), 0o755)
				ovErrno := ov.Mkdir(ctx, a, 0o755)
				if (refErr == nil) != (ovErrno == pythonruntime.ErrnoSuccess) {
					t.Fatalf("seed %d step %d mkdir(%s): os=%v ov=%v", seed, step, a, refErr, ovErrno)
				}
			case 4: // refill-then-move-folder: move child out, refill child slot, move folder
				childSrc := "d1/a"
				childDst := "top"
				if rng.Intn(2) == 0 {
					childDst = "d1/b"
				}
				_ = os.Rename(filepath.Join(refDir, filepath.FromSlash(childSrc)), filepath.Join(refDir, filepath.FromSlash(childDst)))
				_ = ov.Rename(ctx, childSrc, childDst)
				body := []byte(fmt.Sprintf("refill-%d-%d\n", seed, step))
				if os.WriteFile(filepath.Join(refDir, filepath.FromSlash(childSrc)), body, 0o644) == nil {
					if h, errno := ov.Open(ctx, pythonruntime.OpenRequest{
						Path:  childSrc,
						Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
						Mode:  0o644,
					}); errno == pythonruntime.ErrnoSuccess {
						_, _ = h.Write(body)
						_ = h.Close()
					}
				}
				_ = os.Rename(filepath.Join(refDir, "d1"), filepath.Join(refDir, "d2"))
				_ = ov.Rename(ctx, "d1", "d2")
			}
		}
		rep, err := ov.Settle(ctx, true)
		if err != nil {
			t.Fatalf("seed %d Settle failed: %v", seed, err)
		}
		refFiles := collectAllRegularContents(t, refDir)
		ovFiles := collectAllRegularContents(t, ovDir)
		if !reflect.DeepEqual(refFiles, ovFiles) {
			t.Fatalf("seed %d disk mismatch:\nwant=%v\ngot =%v", seed, refFiles, ovFiles)
		}
		verifyUncleanDiscardedTargetsOnce(t, ctx, seed, names, ovFiles)
		verifyStopAfterEachStepPreservesOriginalContent(t, ctx, seed, names, refFiles, len(rep.Published))
	}
}

func verifyUncleanDiscardedTargetsOnce(t *testing.T, ctx context.Context, seed int64, names []string, settledFiles map[string]string) {
	t.Helper()
	uncleanDir := t.TempDir()
	testutil.FailErr(t, "seed d1", os.MkdirAll(filepath.Join(uncleanDir, "d1"), 0o755))
	testutil.FailErr(t, "seed d1/a", os.WriteFile(filepath.Join(uncleanDir, "d1", "a"), []byte("init-d1-a\n"), 0o644))
	testutil.FailErr(t, "seed d1/b", os.WriteFile(filepath.Join(uncleanDir, "d1", "b"), []byte("init-d1-b\n"), 0o644))
	testutil.FailErr(t, "seed d1/.pw-settle-1", os.WriteFile(filepath.Join(uncleanDir, "d1", ".pw-settle-1"), []byte("pre-d1-stage\n"), 0o644))
	testutil.FailErr(t, "seed .pw-settle-1", os.WriteFile(filepath.Join(uncleanDir, ".pw-settle-1"), []byte("pre-root-stage\n"), 0o644))
	testutil.FailErr(t, "seed top", os.WriteFile(filepath.Join(uncleanDir, "top"), []byte("init-top\n"), 0o644))
	uov := newTestPythonOverlay(t, uncleanDir, provenanceCtx(uncleanDir, &fakeSourceLedger{}))
	rng := rand.New(rand.NewSource(seed * 9973))
	for step := 0; step < 5; step++ {
		op := rng.Intn(5)
		a := names[rng.Intn(len(names))]
		b := names[rng.Intn(len(names))]
		switch op {
		case 0:
			_ = uov.Rename(ctx, a, b)
		case 1:
			body := []byte(fmt.Sprintf("seed-%d-step-%d\n", seed, step))
			if h, errno := uov.Open(ctx, pythonruntime.OpenRequest{Path: a, Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate, Mode: 0o644}); errno == pythonruntime.ErrnoSuccess {
				_, _ = h.Write(body)
				_ = h.Close()
			}
		case 2:
			if errno := uov.Unlink(ctx, a); errno == pythonruntime.ErrnoEISDIR || errno == pythonruntime.ErrnoEPERM {
				_ = uov.Rmdir(ctx, a)
			}
		case 3:
			_ = uov.Mkdir(ctx, a, 0o755)
		case 4:
			childSrc := "d1/a"
			childDst := "top"
			if rng.Intn(2) == 0 {
				childDst = "d1/b"
			}
			_ = uov.Rename(ctx, childSrc, childDst)
			body := []byte(fmt.Sprintf("refill-%d-%d\n", seed, step))
			if h, errno := uov.Open(ctx, pythonruntime.OpenRequest{Path: childSrc, Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate, Mode: 0o644}); errno == pythonruntime.ErrnoSuccess {
				_, _ = h.Write(body)
				_ = h.Close()
			}
			_ = uov.Rename(ctx, "d1", "d2")
		}
	}
	rep, err := uov.Settle(ctx, false)
	testutil.FailErr(t, "unclean settle", err)
	seenDiscarded := make(map[string]bool, len(rep.Discarded))
	for _, dt := range rep.Discarded {
		if seenDiscarded[dt.RelPath] {
			t.Fatalf("seed %d: duplicate discarded path %q in %+v", seed, dt.RelPath, rep.Discarded)
		}
		seenDiscarded[dt.RelPath] = true
	}
	initFiles := map[string]string{
		"d1/a": "init-d1-a\n", "d1/b": "init-d1-b\n", "d1/.pw-settle-1": "pre-d1-stage\n",
		".pw-settle-1": "pre-root-stage\n", "top": "init-top\n",
	}
	for rel, body := range settledFiles {
		if initBody, ok := initFiles[rel]; !ok || initBody != body {
			parentDir := strings.Split(rel, "/")[0]
			if !seenDiscarded[rel] && !seenDiscarded[parentDir] {
				t.Fatalf("seed %d: changed path %q missing from discarded list %+v", seed, rel, rep.Discarded)
			}
		}
	}
}

type failingRecordSourceLedger struct {
	*fakeSourceLedger
}

func (f *failingRecordSourceLedger) Record(context.Context, sourceledger.RecordInput) error {
	return errors.New("injected ledger commit failure")
}

func TestPythonMutationDoorAppliedErrorOutcomes(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	testutil.FailErr(t, "seed a", os.WriteFile(filepath.Join(dir, "a.txt"), []byte("alpha\n"), 0o644))
	testutil.FailErr(t, "seed b", os.WriteFile(filepath.Join(dir, "b.txt"), []byte("beta\n"), 0o644))

	tctx := provenanceCtx(dir, &fakeSourceLedger{})
	tctx.Source.SourceLedger = &failingRecordSourceLedger{fakeSourceLedger: &fakeSourceLedger{}}
	roots := []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}
	door := NewPythonMutationDoor(tctx, roots)

	targetA := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "a.txt"}
	targetB := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "b.txt"}
	targetC := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "c.txt"}
	targetDir := pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "r1", RelPath: "sub"}

	res, err := door.ApplyFile(ctx, pythondocuments.PublishWriteRequest{
		Target:       targetA,
		BaseRevision: pythondocuments.DocumentRevision{RootID: "r1", DiskSHA256: pythondocuments.SHA256Hex([]byte("alpha\n"))},
		Bytes:        []byte("alpha-2\n"),
		Mode:         0o644,
	})
	if err == nil || res.Outcome != pythondocuments.PublishOutcomeChanged {
		t.Fatalf("ApplyFile applied error: outcome=%v err=%v", res.Outcome, err)
	}

	now := time.Now().UTC().Truncate(time.Second)
	res, err = door.SetTimesPath(ctx, pythondocuments.PublishSetTimesRequest{
		Target:       targetA,
		BaseRevision: pythondocuments.DocumentRevision{RootID: "r1", DiskSHA256: pythondocuments.SHA256Hex([]byte("alpha-2\n"))},
		Modify:       &now,
	})
	if err == nil || res.Outcome != pythondocuments.PublishOutcomeChanged {
		t.Fatalf("SetTimesPath applied error: outcome=%v err=%v", res.Outcome, err)
	}

	res, err = door.RenamePath(ctx, pythondocuments.PublishMoveRequest{
		Source:             targetB,
		Target:             targetC,
		SourceBaseRevision: pythondocuments.DocumentRevision{RootID: "r1", DiskSHA256: pythondocuments.SHA256Hex([]byte("beta\n"))},
		TargetBaseRevision: pythondocuments.DocumentRevision{RootID: "r1", Absent: true},
	})
	if err == nil || res.Outcome != pythondocuments.PublishOutcomeChanged {
		t.Fatalf("RenamePath applied error: outcome=%v err=%v", res.Outcome, err)
	}

	res, err = door.RemovePath(ctx, pythondocuments.PublishDeleteRequest{
		Target:       targetC,
		BaseRevision: pythondocuments.DocumentRevision{RootID: "r1", DiskSHA256: pythondocuments.SHA256Hex([]byte("beta\n"))},
	})
	if err == nil || res.Outcome != pythondocuments.PublishOutcomeChanged {
		t.Fatalf("RemovePath applied error: outcome=%v err=%v", res.Outcome, err)
	}

	res, err = door.MkdirPath(ctx, pythondocuments.PublishMkdirRequest{Target: targetDir, Mode: 0o755})
	if err == nil || res.Outcome != pythondocuments.PublishOutcomeChanged {
		t.Fatalf("MkdirPath applied error: outcome=%v err=%v", res.Outcome, err)
	}

	if got := errorPublishOutcome(nil); got != pythondocuments.PublishOutcomeChanged {
		t.Fatalf("errorPublishOutcome(nil) = %v, want Changed", got)
	}
	if got := errorPublishOutcome(&sourceeffect.AppliedError{Cause: errors.New("x")}); got != pythondocuments.PublishOutcomeChanged {
		t.Fatalf("errorPublishOutcome(AppliedError) = %v, want Changed", got)
	}
	if got := errorPublishOutcome(&pythondocuments.RevisionConflictError{}); got != pythondocuments.PublishOutcomeNotChanged {
		t.Fatalf("errorPublishOutcome(RevisionConflictError) = %v, want NotChanged", got)
	}
	if got := errorPublishOutcome(&toolrejection.ToolReject{}); got != pythondocuments.PublishOutcomeNotChanged {
		t.Fatalf("errorPublishOutcome(ToolReject) = %v, want NotChanged", got)
	}
	if got := errorPublishOutcome(fseffect.ErrSymlink); got != pythondocuments.PublishOutcomeNotChanged {
		t.Fatalf("errorPublishOutcome(ErrSymlink) = %v, want NotChanged", got)
	}
	if got := errorPublishOutcome(errors.New("unknown")); got != pythondocuments.PublishOutcomeUnknown {
		t.Fatalf("errorPublishOutcome(other) = %v, want Unknown", got)
	}
}

type stepStopDoor struct {
	pythondocuments.MutationDoor
	failAt int
	calls  int
}

func (d *stepStopDoor) nextFail() (pythondocuments.PublishResult, error, bool) {
	d.calls++
	if d.calls == d.failAt {
		return pythondocuments.PublishResult{Outcome: pythondocuments.PublishOutcomeNotChanged}, errors.New("injected mid-plan stop"), true
	}
	return pythondocuments.PublishResult{}, nil, false
}

func (d *stepStopDoor) ApplyFile(ctx context.Context, req pythondocuments.PublishFileRequest) (pythondocuments.PublishResult, error) {
	if res, err, stop := d.nextFail(); stop {
		return res, err
	}
	return d.MutationDoor.ApplyFile(ctx, req)
}

func (d *stepStopDoor) RenamePath(ctx context.Context, req pythondocuments.PublishMoveRequest) (pythondocuments.PublishResult, error) {
	if res, err, stop := d.nextFail(); stop {
		return res, err
	}
	return d.MutationDoor.RenamePath(ctx, req)
}

func (d *stepStopDoor) RemovePath(ctx context.Context, req pythondocuments.PublishDeleteRequest) (pythondocuments.PublishResult, error) {
	if res, err, stop := d.nextFail(); stop {
		return res, err
	}
	return d.MutationDoor.RemovePath(ctx, req)
}

func (d *stepStopDoor) MkdirPath(ctx context.Context, req pythondocuments.PublishMkdirRequest) (pythondocuments.PublishResult, error) {
	if res, err, stop := d.nextFail(); stop {
		return res, err
	}
	return d.MutationDoor.MkdirPath(ctx, req)
}

func verifyStopAfterEachStepPreservesOriginalContent(t *testing.T, ctx context.Context, seed int64, names []string, finalFiles map[string]string, maxSteps int) {
	t.Helper()
	initContents := map[string]bool{
		"init-d1-a\n": true, "init-d1-b\n": true, "pre-d1-stage\n": true,
		"pre-root-stage\n": true, "init-top\n": true,
	}
	wantedOriginals := make(map[string]bool)
	for _, body := range finalFiles {
		if initContents[body] {
			wantedOriginals[body] = true
		}
	}
	if len(wantedOriginals) == 0 || maxSteps == 0 {
		return
	}
	for failAt := 1; failAt <= maxSteps; failAt++ {
		stopDir := t.TempDir()
		testutil.FailErr(t, "seed d1", os.MkdirAll(filepath.Join(stopDir, "d1"), 0o755))
		testutil.FailErr(t, "seed d1/a", os.WriteFile(filepath.Join(stopDir, "d1", "a"), []byte("init-d1-a\n"), 0o644))
		testutil.FailErr(t, "seed d1/b", os.WriteFile(filepath.Join(stopDir, "d1", "b"), []byte("init-d1-b\n"), 0o644))
		testutil.FailErr(t, "seed d1/.pw-settle-1", os.WriteFile(filepath.Join(stopDir, "d1", ".pw-settle-1"), []byte("pre-d1-stage\n"), 0o644))
		testutil.FailErr(t, "seed .pw-settle-1", os.WriteFile(filepath.Join(stopDir, ".pw-settle-1"), []byte("pre-root-stage\n"), 0o644))
		testutil.FailErr(t, "seed top", os.WriteFile(filepath.Join(stopDir, "top"), []byte("init-top\n"), 0o644))

		baseDoor := NewPythonMutationDoor(PythonMutationDoorConfig{
			ToolCtx: provenanceCtx(stopDir, &fakeSourceLedger{}),
			Roots:   []pythondocuments.HostRootConfig{{ID: "r1", Dir: stopDir}},
		})
		door := &stepStopDoor{MutationDoor: baseDoor, failAt: failAt}
		store := pythondocuments.NewHostDocumentStore([]pythondocuments.HostRootConfig{{ID: "r1", Dir: stopDir}}, nil, door)
		ov := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
			ExecutionID: fmt.Sprintf("stop-%d-%d", seed, failAt),
			Store:       store,
			Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "work", GuestPath: "/work", Default: true}},
			CWD:         "/work",
		})
		rng := rand.New(rand.NewSource(seed * 9973))
		for step := 0; step < 5; step++ {
			op := rng.Intn(5)
			a := names[rng.Intn(len(names))]
			b := names[rng.Intn(len(names))]
			switch op {
			case 0:
				_ = ov.Rename(ctx, a, b)
			case 1:
				body := []byte(fmt.Sprintf("seed-%d-step-%d\n", seed, step))
				if h, errno := ov.Open(ctx, pythonruntime.OpenRequest{Path: a, Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate, Mode: 0o644}); errno == pythonruntime.ErrnoSuccess {
					_, _ = h.Write(body)
					_ = h.Close()
				}
			case 2:
				if errno := ov.Unlink(ctx, a); errno == pythonruntime.ErrnoEISDIR || errno == pythonruntime.ErrnoEPERM {
					_ = ov.Rmdir(ctx, a)
				}
			case 3:
				_ = ov.Mkdir(ctx, a, 0o755)
			case 4:
				childSrc := "d1/a"
				childDst := "top"
				if rng.Intn(2) == 0 {
					childDst = "d1/b"
				}
				_ = ov.Rename(ctx, childSrc, childDst)
				body := []byte(fmt.Sprintf("refill-%d-%d\n", seed, step))
				if h, errno := ov.Open(ctx, pythonruntime.OpenRequest{Path: childSrc, Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate, Mode: 0o644}); errno == pythonruntime.ErrnoSuccess {
					_, _ = h.Write(body)
					_ = h.Close()
				}
				_ = ov.Rename(ctx, "d1", "d2")
			}
		}
		_ = ov.Settle(ctx)
		_ = ov.Close()

		onDisk := collectAllRegularContents(t, stopDir)
		present := make(map[string]bool, len(onDisk))
		for _, body := range onDisk {
			present[body] = true
		}
		for want := range wantedOriginals {
			if !present[want] {
				t.Fatalf("seed %d stop at step %d: wanted original content %q disappeared from disk; onDisk=%v", seed, failAt, want, onDisk)
			}
		}
	}
}

func TestRefillSlotThenMoveEnclosingFolderPreservesContentAtEveryStep(t *testing.T) {
	ctx := context.Background()
	for _, tc := range []struct {
		name     string
		dst      string
		wantDst  string
		wantNewX string
	}{
		{name: "move_out_of_folder_refill_then_rename_folder", dst: "b", wantDst: "b", wantNewX: "c/x"},
		{name: "move_within_folder_refill_then_rename_folder", dst: "a/y", wantDst: "c/y", wantNewX: "c/x"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runSeq := func(dir string, failAt int) (pythondocuments.SettlementReport, error) {
				testutil.FailErr(t, "mkdir a", os.MkdirAll(filepath.Join(dir, "a"), 0o755))
				testutil.FailErr(t, "write a/x", os.WriteFile(filepath.Join(dir, "a", "x"), []byte("content-X\n"), 0o644))
				baseDoor := NewPythonMutationDoor(PythonMutationDoorConfig{
					ToolCtx: provenanceCtx(dir, &fakeSourceLedger{}),
					Roots:   []pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}},
				})
				var door pythondocuments.MutationDoor = baseDoor
				if failAt > 0 {
					door = &stepStopDoor{MutationDoor: baseDoor, failAt: failAt}
				}
				store := pythondocuments.NewHostDocumentStore([]pythondocuments.HostRootConfig{{ID: "r1", Dir: dir}}, nil, door)
				ov := pythondocuments.NewOverlayAdapter(pythondocuments.OverlayConfig{
					ExecutionID: fmt.Sprintf("refill-%s-%d", tc.name, failAt),
					Store:       store,
					Roots:       []pythondocuments.RootSpec{{ID: "r1", Label: "work", GuestPath: "/work", Default: true}},
					CWD:         "/work",
				})
				defer func() { _ = ov.Close() }()
				if errno := ov.Rename(ctx, "a/x", tc.dst); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("rename a/x -> %s: %v", tc.dst, errno)
				}
				h, errno := ov.Open(ctx, pythonruntime.OpenRequest{
					Path:  "a/x",
					Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
					Mode:  0o644,
				})
				if errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("open a/x: %v", errno)
				}
				_, _ = h.Write([]byte("content-Y\n"))
				_ = h.Close()
				if errno := ov.Rename(ctx, "a", "c"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("rename a -> c: %v", errno)
				}
				rep := ov.Settle(ctx)
				return rep, nil
			}

			fullDir := t.TempDir()
			rep, _ := runSeq(fullDir, 0)
			if rep.HasConflict || rep.PartialFailureError != "" {
				t.Fatalf("clean settle failed: %+v", rep)
			}
			got := collectAllRegularContents(t, fullDir)
			want := map[string]string{tc.wantDst: "content-X\n", tc.wantNewX: "content-Y\n"}
			if !reflect.DeepEqual(got, want) {
				t.Fatalf("final disk = %v, want %v", got, want)
			}

			for failAt := 1; failAt <= len(rep.Published); failAt++ {
				stopDir := t.TempDir()
				_, _ = runSeq(stopDir, failAt)
				onDisk := collectAllRegularContents(t, stopDir)
				foundX := false
				for _, body := range onDisk {
					if body == "content-X\n" {
						foundX = true
						break
					}
				}
				if !foundX {
					t.Fatalf("stop at step %d lost content-X from disk: onDisk=%v", failAt, onDisk)
				}
			}
		})
	}
}
