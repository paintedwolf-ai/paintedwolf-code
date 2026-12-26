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

		// Fail on step 2 (after dirA -> .pw-settle-1 has succeeded, while .pw-settle-1 holds dirB's content).
		overlay := newTestPythonOverlayWithDeps(t, dir, tctx, nil, func(inner pythondocuments.MutationDoor) pythondocuments.MutationDoor {
			return &failOnStepDoor{inner: inner, failAtCall: 2}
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
