package native

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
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
		return pythondocuments.PublishResult{}, err
	}
	return d.inner.ApplyFile(ctx, req)
}

func (d *failOnStepDoor) RemovePath(ctx context.Context, req pythondocuments.PublishDeleteRequest) (pythondocuments.PublishResult, error) {
	if err := d.next(); err != nil {
		return pythondocuments.PublishResult{}, err
	}
	return d.inner.RemovePath(ctx, req)
}

func (d *failOnStepDoor) RenamePath(ctx context.Context, req pythondocuments.PublishMoveRequest) (pythondocuments.PublishResult, error) {
	if err := d.next(); err != nil {
		return pythondocuments.PublishResult{}, err
	}
	return d.inner.RenamePath(ctx, req)
}

func (d *failOnStepDoor) MkdirPath(ctx context.Context, req pythondocuments.PublishMkdirRequest) (pythondocuments.PublishResult, error) {
	if err := d.next(); err != nil {
		return pythondocuments.PublishResult{}, err
	}
	return d.inner.MkdirPath(ctx, req)
}

func (d *failOnStepDoor) SetTimesPath(ctx context.Context, req pythondocuments.PublishSetTimesRequest) (pythondocuments.PublishResult, error) {
	if err := d.next(); err != nil {
		return pythondocuments.PublishResult{}, err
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
