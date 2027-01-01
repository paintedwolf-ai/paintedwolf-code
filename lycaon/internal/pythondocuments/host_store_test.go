package pythondocuments

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/testutil"
)

type testEditorBridge struct {
	mu           sync.Mutex
	rootDir      string
	drafts       map[string]EditorDraft
	captureErr   error
	revSeq       int64
	captureCalls int
	statCalls    int
}

func newTestEditorBridge(rootDir string) *testEditorBridge {
	return &testEditorBridge{
		rootDir: rootDir,
		drafts:  make(map[string]EditorDraft),
	}
}

func (b *testEditorBridge) setDraft(rel string, data []byte) EditorDraft {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.revSeq++
	d := EditorDraft{
		DocumentID: "ed-" + rel,
		Revision:   b.revSeq,
		Bytes:      append([]byte(nil), data...),
		Unsaved:    true,
	}
	b.drafts[rel] = d
	return d
}

func (b *testEditorBridge) StatDraft(_ context.Context, _, _, rel string) (EditorDraft, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.statCalls++
	if b.captureErr != nil {
		return EditorDraft{}, false, b.captureErr
	}
	d, ok := b.drafts[rel]
	if !ok {
		return EditorDraft{}, false, nil
	}
	return EditorDraft{
		DocumentID: d.DocumentID,
		Revision:   d.Revision,
		Size:       int64(len(d.Bytes)),
		BaseSHA256: d.BaseSHA256,
		Unsaved:    d.Unsaved,
		Absent:     d.Absent,
	}, true, nil
}

func (b *testEditorBridge) CaptureDraft(_ context.Context, _, _, rel string) (EditorDraft, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.captureCalls++
	if b.captureErr != nil {
		return EditorDraft{}, false, b.captureErr
	}
	d, ok := b.drafts[rel]
	return d, ok, nil
}

func (*testEditorBridge) UnreadVersion(_ context.Context, _ string, current int64) (int64, error) {
	return current, nil
}

func (b *testEditorBridge) PublishDraft(_ context.Context, _, rootID, branch, rel string, base DocumentVersion, data []byte, begin func()) (DocumentRevision, bool, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	cur, ok := b.drafts[rel]
	if !ok {
		return DocumentRevision{}, false, nil
	}
	curRev := DocumentRevision{
		RootID:       rootID,
		Branch:       branch,
		DocumentID:   cur.DocumentID,
		Version:      cur.Revision,
		DiskSHA256:   SHA256Hex(cur.Bytes),
		UnsavedDraft: cur.Unsaved,
	}
	if base.ID() != cur.DocumentID || base.Revision() != cur.Revision {
		return DocumentRevision{}, true, &RevisionConflictError{
			Conflict: pythonruntime.RevisionConflict{
				Target: pythonruntime.CanonicalTarget{
					Namespace:  pythonruntime.NamespaceWorkspace,
					RootID:     rootID,
					Branch:     branch,
					RelPath:    rel,
					DocumentID: cur.DocumentID,
				},
				ExpectedRevision: fmt.Sprint(base.Revision()),
				ActualRevision:   curRev.Identity(),
			},
		}
	}
	begin()
	res, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location:     fseffect.Location{Root: b.rootDir, Rel: filepath.FromSlash(rel)},
		Source:       bytes.NewReader(data),
		Mode:         0o644,
		PreserveMode: true,
	})
	if err != nil {
		return DocumentRevision{}, true, err
	}
	b.revSeq++
	updated := EditorDraft{
		DocumentID: cur.DocumentID,
		Revision:   b.revSeq,
		Bytes:      append([]byte(nil), data...),
		Unsaved:    false,
	}
	b.drafts[rel] = updated
	return DocumentRevision{
		RootID:     rootID,
		Branch:     branch,
		DocumentID: updated.DocumentID,
		Version:    updated.Revision,
		DiskSHA256: res.SHA256,
	}, true, nil
}

// testMutationDoor simulates Painted Wolf's single apply-and-record
// source_write.go door in unit tests, recording every applied mutation and
// enforcing revision preconditions via fseffect.
type testMutationDoor struct {
	mu       sync.Mutex
	rootDir  string
	recorded []string
}

func (*testMutationDoor) SetOperationLedger(OperationLedger) {}

func (*testMutationDoor) WriteLanded(PublishWriteRequest) (PublishResult, bool) {
	return PublishResult{}, false
}

func (d *testMutationDoor) ApplyFile(_ context.Context, req PublishWriteRequest) (PublishResult, error) {
	rel := cleanRelPath(req.Target.RelPath)
	var conflict *pythonruntime.RevisionConflict
	res, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location:     fseffect.Location{Root: d.rootDir, Rel: filepath.FromSlash(rel)},
		Source:       bytes.NewReader(req.Bytes),
		Mode:         0o644,
		PreserveMode: !req.Create,
		BeforeCommit: func(current fseffect.Target, _ fseffect.Result) error {
			info, statErr := current.Lstat()
			if os.IsNotExist(statErr) {
				if req.BaseRevision.Absent {
					return nil
				}
				conflict = &pythonruntime.RevisionConflict{Target: req.Target, ExpectedRevision: req.BaseRevision.Identity(), ActualRevision: "absent"}
				return &RevisionConflictError{Conflict: *conflict}
			}
			if statErr != nil {
				return statErr
			}
			if req.BaseRevision.Absent {
				conflict = &pythonruntime.RevisionConflict{Target: req.Target, ExpectedRevision: req.BaseRevision.Identity(), ActualRevision: "exists"}
				return &RevisionConflictError{Conflict: *conflict}
			}
			if info.IsDir() || req.BaseRevision.DiskSHA256 == "" {
				return nil
			}
			f, openErr := current.Open()
			if openErr != nil {
				return openErr
			}
			defer func() { _ = f.Close() }()
			raw, readErr := io.ReadAll(f)
			if readErr != nil {
				return readErr
			}
			actualSHA := SHA256Hex(raw)
			if actualSHA != req.BaseRevision.DiskSHA256 {
				conflict = &pythonruntime.RevisionConflict{
					Target:           req.Target,
					ExpectedRevision: req.BaseRevision.Identity(),
					ActualRevision:   "sha256=" + actualSHA,
				}
				return &RevisionConflictError{Conflict: *conflict}
			}
			return nil
		},
	})
	if err != nil {
		return PublishResult{Conflict: conflict}, err
	}
	d.mu.Lock()
	d.recorded = append(d.recorded, "apply:"+rel)
	d.mu.Unlock()
	return PublishResult{
		CommittedRevision: DocumentRevision{
			RootID:     req.Target.RootID,
			Branch:     req.Target.Branch,
			DiskSHA256: res.SHA256,
		},
		BytesWritten: res.Bytes,
	}, nil
}

func (d *testMutationDoor) RemovePath(_ context.Context, req PublishDeleteRequest) (PublishResult, error) {
	rel := cleanRelPath(req.Target.RelPath)
	kind := fseffect.RemoveFile
	if req.IsDir {
		kind = fseffect.RemoveFolder
	}
	if _, err := fseffect.Remove(fseffect.RemoveRequest{Kind: kind, Location: fseffect.Location{Root: d.rootDir, Rel: filepath.FromSlash(rel)}}); err != nil {
		return PublishResult{}, err
	}
	d.mu.Lock()
	d.recorded = append(d.recorded, "remove:"+rel)
	d.mu.Unlock()
	return PublishResult{CommittedRevision: DocumentRevision{RootID: req.Target.RootID, Branch: req.Target.Branch, Absent: true}}, nil
}

func (d *testMutationDoor) RenamePath(ctx context.Context, req PublishMoveRequest) (PublishResult, error) {
	body := req.Bytes
	if !req.HasModifiedBytes {
		var err error
		body, err = os.ReadFile(filepath.Join(d.rootDir, filepath.FromSlash(cleanRelPath(req.Source.RelPath))))
		if err != nil {
			return PublishResult{}, err
		}
	}
	res, err := d.ApplyFile(ctx, PublishWriteRequest{Target: req.Target, BaseRevision: req.TargetBaseRevision, Bytes: body, Mode: req.Mode, Create: req.TargetBaseRevision.Absent})
	if err != nil {
		return res, err
	}
	_, err = d.RemovePath(ctx, PublishDeleteRequest{Target: req.Source, BaseRevision: req.SourceBaseRevision})
	return res, err
}

func (d *testMutationDoor) MkdirPath(_ context.Context, req PublishMkdirRequest) (PublishResult, error) {
	rel := cleanRelPath(req.Target.RelPath)
	if _, err := fseffect.MkdirAll(fseffect.Location{Root: d.rootDir, Rel: filepath.FromSlash(rel)}, 0o755); err != nil {
		return PublishResult{}, err
	}
	d.mu.Lock()
	d.recorded = append(d.recorded, "mkdir:"+rel)
	d.mu.Unlock()
	rev := DocumentRevision{RootID: req.Target.RootID, Branch: req.Target.Branch}
	if info, err := os.Lstat(filepath.Join(d.rootDir, filepath.FromSlash(rel))); err == nil {
		_, _, rev.BackingIdentity, _ = statBackingMeta(info)
	}
	return PublishResult{CommittedRevision: rev}, nil
}

func (d *testMutationDoor) SetTimesPath(_ context.Context, req PublishSetTimesRequest) (PublishResult, error) {
	rel := cleanRelPath(req.Target.RelPath)
	if _, err := fseffect.ChangeTimes(fseffect.TimesRequest{
		Location: fseffect.Location{Root: d.rootDir, Rel: filepath.FromSlash(rel)},
		Access:   req.Access,
		Modify:   req.Modify,
	}); err != nil {
		return PublishResult{}, err
	}
	d.mu.Lock()
	d.recorded = append(d.recorded, "set_times:"+rel)
	d.mu.Unlock()
	rev := req.BaseRevision
	if !rev.HasIdentity() {
		rev = DocumentRevision{RootID: req.Target.RootID, Branch: req.Target.Branch}
		if info, err := os.Lstat(filepath.Join(d.rootDir, filepath.FromSlash(rel))); err == nil {
			_, _, rev.BackingIdentity, _ = statBackingMeta(info)
		}
	}
	return PublishResult{CommittedRevision: rev, BytesWritten: 0}, nil
}

func TestHostDocumentStoreRealDiskAndEditorDraftLifecycle(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()

	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: rootDir, Rel: "app.toml"},
		Source:   bytes.NewReader([]byte("saved = 1\n")),
		Mode:     0o644,
	})
	testutil.FailErr(t, "seed app.toml", err)

	editor := newTestEditorBridge(rootDir)
	editor.setDraft("app.toml", []byte("draft = 2\n"))
	door := &testMutationDoor{rootDir: rootDir}

	store := NewHostDocumentStore([]HostRootConfig{
		{ID: "root-real", Dir: rootDir},
	}, editor, door)

	adapter := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "exec-host-real",
		Store:       store,
		Roots:       []RootSpec{{ID: "root-real", Label: "main", Default: true}},
	})

	rf, errno := adapter.Open(pythonruntime.WithParentOperationID(ctx, "sysfs-read-1"), pythonruntime.OpenRequest{
		Path:  "app.toml",
		Flags: pythonruntime.OpenRead,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open app.toml: %s", errno)
	}
	got := string(readAllGuest(t, rf))
	_ = rf.Close()
	if got != "draft = 2\n" {
		t.Fatalf("guest read %q, want %q", got, "draft = 2\n")
	}

	tmp, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
		Path:  ".app.tmp.1",
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open temp: %s", errno)
	}
	_, _ = tmp.Write([]byte("published = 3\n"))
	_ = tmp.Close()
	if errno := adapter.Rename(ctx, ".app.tmp.1", "app.toml"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Rename temp->app.toml: %s", errno)
	}

	nf, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
		Path:  "created.txt",
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open created.txt: %s", errno)
	}
	_, _ = nf.Write([]byte("hello real disk"))
	_ = nf.Close()

	report, err := publishChanges(ctx, adapter)
	testutil.FailErr(t, "Settle real host store", err)
	if len(report.Published) != 2 {
		t.Fatalf("published %d changes, want 2: %+v", len(report.Published), report.Published)
	}
	if len(door.recorded) != 1 || door.recorded[0] != "apply:created.txt" {
		t.Fatalf("door recorded = %v, want [apply:created.txt]", door.recorded)
	}
	diskApp, err := os.ReadFile(filepath.Join(rootDir, "app.toml"))
	testutil.FailErr(t, "read app.toml after settle", err)
	if string(diskApp) != "published = 3\n" {
		t.Fatalf("app.toml on disk = %q, want %q", string(diskApp), "published = 3\n")
	}
	diskCreated, err := os.ReadFile(filepath.Join(rootDir, "created.txt"))
	testutil.FailErr(t, "read created.txt after settle", err)
	if string(diskCreated) != "hello real disk" {
		t.Fatalf("created.txt on disk = %q, want %q", string(diskCreated), "hello real disk")
	}
}

func TestHostDocumentStorePreservesSavedDocumentIdentity(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "write saved document", os.WriteFile(filepath.Join(root, "saved.txt"), []byte("saved"), 0o600))
	store := NewHostDocumentStore([]HostRootConfig{{ID: "root", Dir: root}}, nil, nil)
	target := pythonruntime.CanonicalTarget{RootID: "root", RelPath: "saved.txt", DocumentID: "saved-document"}

	snapshot, errno := store.ReadDocument(t.Context(), target)
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("read saved document: %s", errno)
	}
	if snapshot.Revision.DocumentID != target.DocumentID {
		t.Fatalf("saved document revision has ID %q, want %q", snapshot.Revision.DocumentID, target.DocumentID)
	}
}

func TestHostDocumentStoreConcurrentDiskModificationConflicts(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()

	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: rootDir, Rel: "plain.txt"},
		Source:   bytes.NewReader([]byte("v1")),
		Mode:     0o644,
	})
	testutil.FailErr(t, "seed plain.txt", err)

	door := &testMutationDoor{rootDir: rootDir}
	store := NewHostDocumentStore([]HostRootConfig{
		{ID: "root-real", Dir: rootDir},
	}, nil, door)
	adapter := NewOverlayAdapter(OverlayConfig{
		Store: store,
		Roots: []RootSpec{{ID: "root-real", Label: "main", Default: true}},
	})

	rf, errno := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "plain.txt", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open plain.txt: %s", errno)
	}
	_ = readAllGuest(t, rf)
	_ = rf.Close()

	_, err = fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: rootDir, Rel: "plain.txt"},
		Source:   bytes.NewReader([]byte("external-v2")),
		Mode:     0o644,
	})
	testutil.FailErr(t, "external update plain.txt", err)

	wf, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
		Path:  "plain.txt",
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open write plain.txt: %s", errno)
	}
	_, _ = wf.Write([]byte("stale-agent-write"))
	_ = wf.Close()

	report, err := publishChanges(ctx, adapter)
	if !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("expected ErrRevisionConflict on concurrent disk edit, got %v", err)
	}
	if len(report.Conflicts) != 1 || report.Conflicts[0].Target.RelPath != "plain.txt" {
		t.Fatalf("unexpected conflicts: %+v", report.Conflicts)
	}
	diskNow, err := os.ReadFile(filepath.Join(rootDir, "plain.txt"))
	testutil.FailErr(t, "read plain.txt after conflict", err)
	if string(diskNow) != "external-v2" {
		t.Fatalf("disk content = %q, want %q", string(diskNow), "external-v2")
	}
}

func TestHostDocumentStorePropagatesEditorCaptureError(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()

	_, err := fseffect.Replace(fseffect.ReplaceRequest{
		Location: fseffect.Location{Root: rootDir, Rel: "guarded.txt"},
		Source:   bytes.NewReader([]byte("stale disk bytes")),
		Mode:     0o644,
	})
	testutil.FailErr(t, "seed guarded.txt", err)

	editor := newTestEditorBridge(rootDir)
	editor.captureErr = errors.New("editor document core unavailable")

	store := NewHostDocumentStore([]HostRootConfig{
		{ID: "root-real", Dir: rootDir},
	}, editor, &testMutationDoor{rootDir: rootDir})
	adapter := NewOverlayAdapter(OverlayConfig{
		Store: store,
		Roots: []RootSpec{{ID: "root-real", Label: "main", Default: true}},
	})

	f, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
		Path:  "guarded.txt",
		Flags: pythonruntime.OpenRead,
	})
	if errno != pythonruntime.ErrnoEIO {
		t.Fatalf("Open with failing editor capture = %s, want EIO (must not fall back to disk)", errno)
	}
	if f != nil {
		t.Fatal("expected nil GuestFile when editor capture fails")
	}
	if pins := adapter.Pins().Snapshot(); len(pins) != 0 {
		t.Fatalf("failed editor capture must not install a disk pin, got %+v", pins)
	}
}

func TestHostDocumentStoreStatsDirectoryWithoutEditorCapture(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "create directory", os.Mkdir(filepath.Join(root, "config"), 0o755))
	editor := newTestEditorBridge(root)
	editor.captureErr = errors.New("directory has no editable text")
	store := NewHostDocumentStore([]HostRootConfig{{ID: "workspace", Dir: root}}, editor, nil)
	snap, errno := store.StatDocument(t.Context(), pythonruntime.CanonicalTarget{RootID: "workspace", RelPath: "config"})
	if errno != pythonruntime.ErrnoSuccess || !snap.IsDir {
		t.Fatalf("stat directory: isDir=%v, errno=%v", snap.IsDir, errno)
	}
}

func TestHostDocumentStoreFailsClosedWithoutMutationDoor(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()

	store := NewHostDocumentStore([]HostRootConfig{
		{ID: "root-real", Dir: rootDir},
	}, nil, nil)
	adapter := NewOverlayAdapter(OverlayConfig{
		Store: store,
		Roots: []RootSpec{{ID: "root-real", Label: "main", Default: true}},
	})

	wf, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
		Path:  "blocked.txt",
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open blocked.txt: %s", errno)
	}
	_, _ = wf.Write([]byte("must not bypass mutation door"))
	_ = wf.Close()

	_, err := publishChanges(ctx, adapter)
	if !errors.Is(err, ErrMutationDoorUnavailable) {
		t.Fatalf("Settle without MutationDoor err = %v, want ErrMutationDoorUnavailable", err)
	}
	if _, statErr := os.Stat(filepath.Join(rootDir, "blocked.txt")); !os.IsNotExist(statErr) {
		t.Fatalf("blocked.txt should not exist on disk when MutationDoor is nil, statErr=%v", statErr)
	}
}

func TestHostDocumentStoreListDirSymlinks(t *testing.T) {
	rootDir := t.TempDir()
	outsideDir := t.TempDir()
	outsideTarget := filepath.Join(outsideDir, "outside.txt")
	testutil.FailErr(t, "write outside target", os.WriteFile(outsideTarget, []byte("outside"), 0o644))
	testutil.FailErr(t, "write readable source", os.WriteFile(filepath.Join(rootDir, "source.txt"), []byte("ok"), 0o644))
	testutil.FailErr(t, "write private source", os.WriteFile(filepath.Join(rootDir, "private.txt"), []byte("secret"), 0o644))
	testutil.FailErr(t, "symlink readable", os.Symlink("source.txt", filepath.Join(rootDir, "good-link.txt")))
	testutil.FailErr(t, "symlink unadmitted target", os.Symlink("private.txt", filepath.Join(rootDir, "private-link.txt")))
	testutil.FailErr(t, "symlink excluded name", os.Symlink("source.txt", filepath.Join(rootDir, "unlisted-link.txt")))
	testutil.FailErr(t, "symlink dangling admitted target", os.Symlink("admitted-missing.txt", filepath.Join(rootDir, "admitted-dangling.txt")))
	testutil.FailErr(t, "symlink dangling unadmitted target", os.Symlink("missing.txt", filepath.Join(rootDir, "dangling.txt")))
	testutil.FailErr(t, "symlink outside root", os.Symlink(outsideTarget, filepath.Join(rootDir, "outside-link.txt")))

	allowed := map[string]bool{
		"":                      true,
		"source.txt":            true,
		"good-link.txt":         true,
		"private-link.txt":      true,
		"admitted-dangling.txt": true,
		"admitted-missing.txt":  true,
		"dangling.txt":          true,
		"outside-link.txt":      true,
	}
	listNames := func(cfg HostRootConfig) []string {
		t.Helper()
		store := NewHostDocumentStore([]HostRootConfig{cfg}, nil, nil)
		entries, errno := store.ListDir(t.Context(), pythonruntime.CanonicalTarget{RootID: "root"})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("ListDir errno = %s, want success", errno)
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			names = append(names, e.Name)
		}
		return names
	}

	scopedNames := listNames(HostRootConfig{
		ID:  "root",
		Dir: rootDir,
		AdmitListLink: func(rel string) error {
			if !allowed[rel] {
				return fs.ErrPermission
			}
			return nil
		},
		AdmitPath: func(_ context.Context, rel string, _ PathUse, _ bool) error {
			if rel == "private-link.txt" || !allowed[rel] {
				return fs.ErrPermission
			}
			return nil
		},
	})
	wantScoped := []string{"good-link.txt", "source.txt"}
	if !slices.Equal(scopedNames, wantScoped) {
		t.Fatalf("scoped ListDir = %v, want %v", scopedNames, wantScoped)
	}

	unscopedNames := listNames(HostRootConfig{
		ID:  "root",
		Dir: rootDir,
	})
	for _, want := range []string{"admitted-dangling.txt", "dangling.txt", "good-link.txt", "source.txt"} {
		if !slices.Contains(unscopedNames, want) {
			t.Fatalf("unscoped ListDir = %v, expected %q to remain visible", unscopedNames, want)
		}
	}
}

func TestHostDocumentStoreMapsPathKindErrorsByErrno(t *testing.T) {
	root := t.TempDir()
	testutil.FailErr(t, "create file", os.WriteFile(filepath.Join(root, "file.txt"), []byte("x"), 0o644))
	testutil.FailErr(t, "create directory", os.Mkdir(filepath.Join(root, "dir"), 0o755))
	store := NewHostDocumentStore([]HostRootConfig{{ID: "workspace", Dir: root}}, nil, nil)
	target := func(rel string) pythonruntime.CanonicalTarget {
		return pythonruntime.CanonicalTarget{RootID: "workspace", RelPath: rel}
	}

	if _, errno := store.ListDir(t.Context(), target("file.txt")); errno != pythonruntime.ErrnoENOTDIR {
		t.Fatalf("list a file as a directory: errno %v, want ENOTDIR", errno)
	}
	if _, errno := store.ReadDocument(t.Context(), target("file.txt/child")); errno != pythonruntime.ErrnoENOTDIR {
		t.Fatalf("read below a file: errno %v, want ENOTDIR", errno)
	}

	_, fileAsDir := os.ReadDir(filepath.Join(root, "file.txt", "child"))
	_, dirAsFile := os.ReadFile(filepath.Join(root, "dir"))
	for _, tc := range []struct {
		err  error
		want pythonruntime.Errno
	}{
		{fileAsDir, pythonruntime.ErrnoENOTDIR},
		{dirAsFile, pythonruntime.ErrnoEISDIR},
		{errors.New(fileAsDir.Error()), pythonruntime.ErrnoEIO},
		{errors.New(dirAsFile.Error()), pythonruntime.ErrnoEIO},
	} {
		editor := newTestEditorBridge(root)
		editor.captureErr = fmt.Errorf("capture draft: %w", tc.err)
		withEditor := NewHostDocumentStore([]HostRootConfig{{ID: "workspace", Dir: root}}, editor, nil)
		if _, errno := withEditor.ReadDocument(t.Context(), target("file.txt")); errno != tc.want {
			t.Fatalf("editor capture error %v: errno %v, want %v", tc.err, errno, tc.want)
		}
	}
}

func TestStatDocumentEditorOpenDoesNotCopyText(t *testing.T) {
	root := t.TempDir()
	editor := newTestEditorBridge(root)
	payload := []byte("open draft payload in editor\n")
	editor.setDraft("notes.md", payload)
	store := NewHostDocumentStore([]HostRootConfig{{ID: "workspace", Dir: root}}, editor, nil)

	snap, errno := store.StatDocument(t.Context(), pythonruntime.CanonicalTarget{
		Namespace: pythonruntime.NamespaceWorkspace,
		RootID:    "workspace",
		RelPath:   "notes.md",
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("StatDocument: %v", errno)
	}
	if snap.Size != int64(len(payload)) {
		t.Fatalf("Size = %d, want %d", snap.Size, len(payload))
	}
	if snap.Text != nil {
		t.Fatalf("expected StatDocument on editor-open file to leave Text nil, got %+v", snap.Text)
	}
	if editor.statCalls != 1 || editor.captureCalls != 0 {
		t.Fatalf("expected StatDraft=1 CaptureDraft=0, got stat=%d capture=%d", editor.statCalls, editor.captureCalls)
	}
}

func TestOverlayReadWriteCloseReleasesDescriptorsAndKeepsRevision(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	const fileCount = 32
	for i := range fileCount {
		name := fmt.Sprintf("f%02d.txt", i)
		if err := os.WriteFile(filepath.Join(root, name), []byte(fmt.Sprintf("payload-%02d\n", i)), 0o600); err != nil {
			t.Fatalf("seed %s: %v", name, err)
		}
	}
	store := NewHostDocumentStore([]HostRootConfig{{ID: "workspace", Dir: root}}, nil, nil)
	overlay := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "exec-rw-close",
		Store:       store,
		Roots: []RootSpec{{
			ID:          "workspace",
			Label:       "main",
			GuestPath:   "/workspace",
			PhysicalDir: root,
			Default:     true,
		}},
		CWD: "/workspace",
	})
	defer overlay.Close()

	// 1. Opening many files with r+ and closing them without writing holds at most 1 descriptor
	//    while keeping every pinned revision.
	maxTexts := 0
	for i := range fileCount {
		guest := fmt.Sprintf("/workspace/f%02d.txt", i)
		f, errno := overlay.Open(ctx, pythonruntime.OpenRequest{Path: guest, Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Open(%s r+): %v", guest, errno)
		}
		overlay.mu.Lock()
		if len(overlay.texts) > maxTexts {
			maxTexts = len(overlay.texts)
		}
		overlay.mu.Unlock()
		if errno := f.Close(); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Close(%s): %v", guest, errno)
		}
	}
	if maxTexts > 1 {
		t.Fatalf("peak open descriptors across sequential r+ opens = %d, want <= 1", maxTexts)
	}
	overlay.mu.Lock()
	remaining := len(overlay.texts)
	overlay.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("open descriptors after closing all unchanged r+ handles = %d, want 0", remaining)
	}
	for i := range fileCount {
		target := pythonruntime.CanonicalTarget{
			Namespace: pythonruntime.NamespaceWorkspace,
			RootID:    "workspace",
			RelPath:   fmt.Sprintf("f%02d.txt", i),
		}
		if _, ok := overlay.Pins().Get(target); !ok {
			t.Fatalf("lost remembered revision for %s after closing unchanged r+ handle", target.RelPath)
		}
	}

	// 2. A reader still open beside an r+ handle keeps its content when r+ closes untouched.
	rf, errno := overlay.Open(ctx, pythonruntime.OpenRequest{Path: "/workspace/f00.txt", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open(f00.txt r): %v", errno)
	}
	wf, errno := overlay.Open(ctx, pythonruntime.OpenRequest{Path: "/workspace/f00.txt", Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open(f00.txt r+): %v", errno)
	}
	if errno := wf.Close(); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Close(f00.txt r+): %v", errno)
	}
	buf := make([]byte, 32)
	n, errno := rf.Read(buf)
	if errno != pythonruntime.ErrnoSuccess || string(buf[:n]) != "payload-00\n" {
		t.Fatalf("reader after r+ close: n=%d got=%q errno=%v", n, string(buf[:n]), errno)
	}
	if errno := rf.Close(); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Close(f00.txt r): %v", errno)
	}
	overlay.mu.Lock()
	remaining = len(overlay.texts)
	overlay.mu.Unlock()
	if remaining != 0 {
		t.Fatalf("open descriptors after closing reader and r+ = %d, want 0", remaining)
	}

	// 3. A changed file stays in the overlay until Settle.
	cf, errno := overlay.Open(ctx, pythonruntime.OpenRequest{Path: "/workspace/f01.txt", Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open(f01.txt r+): %v", errno)
	}
	if _, errno := cf.Write([]byte("changed")); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Write(f01.txt): %v", errno)
	}
	if errno := cf.Close(); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Close(f01.txt): %v", errno)
	}
	overlay.mu.Lock()
	muts := overlay.collectSurvivingMutationsLocked()
	overlay.mu.Unlock()
	if len(muts) != 1 || muts[0].target.RelPath != "f01.txt" {
		t.Fatalf("changed file did not stay in overlay: muts=%+v", muts)
	}
}

func TestOverlayZeroByteWriteBehindEOFChangesNothing(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "small.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatalf("seed small.txt: %v", err)
	}
	store := NewHostDocumentStore([]HostRootConfig{{ID: "workspace", Dir: root}}, nil, nil)
	overlay := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "exec-zero-write",
		Store:       store,
		Roots: []RootSpec{{
			ID:          "workspace",
			Label:       "main",
			GuestPath:   "/workspace",
			PhysicalDir: root,
			Default:     true,
		}},
		CWD: "/workspace",
	})
	defer overlay.Close()

	f, errno := overlay.Open(ctx, pythonruntime.OpenRequest{Path: "/workspace/small.txt", Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open(small.txt r+): %v", errno)
	}
	if off, errno := f.SeekGuest(100, 0); errno != pythonruntime.ErrnoSuccess || off != 100 {
		t.Fatalf("SeekGuest(100): off=%d errno=%v", off, errno)
	}
	if n, errno := f.Write(nil); errno != pythonruntime.ErrnoSuccess || n != 0 {
		t.Fatalf("Write(nil) behind EOF: n=%d errno=%v", n, errno)
	}
	info, errno := overlay.Stat(ctx, "/workspace/small.txt")
	if errno != pythonruntime.ErrnoSuccess || info.Size != 5 {
		t.Fatalf("Stat after zero-byte write behind EOF: size=%d errno=%v, want size=5", info.Size, errno)
	}
	if errno := f.Close(); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Close: %v", errno)
	}
	overlay.mu.Lock()
	muts := overlay.collectSurvivingMutationsLocked()
	openTexts := len(overlay.texts)
	overlay.mu.Unlock()
	if len(muts) != 0 || openTexts != 0 {
		t.Fatalf("zero-byte write behind EOF left muts=%d openTexts=%d, want 0, 0", len(muts), openTexts)
	}
}

func TestOverlayOpenFileStatAfterRemoveOrReplaceAndLoadRelease(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	removedContent := []byte("removed-file-content")
	replacedContent := []byte("replaced-original-bytes")
	loadedContent := []byte("file-backed-then-edited")
	testutil.FailErr(t, "seed removed.txt", os.WriteFile(filepath.Join(root, "removed.txt"), removedContent, 0o600))
	testutil.FailErr(t, "seed replaced.txt", os.WriteFile(filepath.Join(root, "replaced.txt"), replacedContent, 0o600))
	testutil.FailErr(t, "seed replacement.txt", os.WriteFile(filepath.Join(root, "replacement.txt"), []byte("short"), 0o600))
	testutil.FailErr(t, "seed loaded.txt", os.WriteFile(filepath.Join(root, "loaded.txt"), loadedContent, 0o600))

	store := NewHostDocumentStore([]HostRootConfig{{ID: "workspace", Dir: root}}, nil, nil)
	overlay := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "exec-unlinked-stat",
		Store:       store,
		Roots: []RootSpec{{
			ID:          "workspace",
			Label:       "main",
			GuestPath:   "/workspace",
			PhysicalDir: root,
			Default:     true,
		}},
		CWD: "/workspace",
	})
	defer overlay.Close()

	// 1. Open read-only, then remove the file: Stat, seek-end, and Read must all agree.
	rf, errno := overlay.Open(ctx, pythonruntime.OpenRequest{Path: "/workspace/removed.txt", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open(removed.txt): %v", errno)
	}
	if errno := overlay.Unlink(ctx, "/workspace/removed.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Unlink(removed.txt): %v", errno)
	}
	rStat, errno := rf.Stat()
	if errno != pythonruntime.ErrnoSuccess || rStat.Size != int64(len(removedContent)) {
		t.Fatalf("removed open handle Stat: size=%d errno=%v, want %d", rStat.Size, errno, len(removedContent))
	}
	rEnd, errno := rf.SeekGuest(0, 2)
	if errno != pythonruntime.ErrnoSuccess || rEnd != int64(len(removedContent)) {
		t.Fatalf("removed open handle SeekEnd: off=%d errno=%v, want %d", rEnd, errno, len(removedContent))
	}
	if _, errno := rf.SeekGuest(0, 0); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("removed open handle SeekStart: %v", errno)
	}
	buf := make([]byte, len(removedContent)+8)
	n, errno := rf.Read(buf)
	if errno != pythonruntime.ErrnoSuccess || string(buf[:n]) != string(removedContent) {
		t.Fatalf("removed open handle Read: got %q errno=%v, want %q", string(buf[:n]), errno, string(removedContent))
	}
	if errno := rf.Close(); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Close(removed.txt): %v", errno)
	}

	// 2. Open read-only, then replace the path by rename: open handle keeps original size/bytes.
	pf, errno := overlay.Open(ctx, pythonruntime.OpenRequest{Path: "/workspace/replaced.txt", Flags: pythonruntime.OpenRead})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open(replaced.txt): %v", errno)
	}
	if errno := overlay.Rename(ctx, "/workspace/replacement.txt", "/workspace/replaced.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Rename replacement -> replaced: %v", errno)
	}
	pStat, errno := pf.Stat()
	if errno != pythonruntime.ErrnoSuccess || pStat.Size != int64(len(replacedContent)) {
		t.Fatalf("replaced open handle Stat: size=%d errno=%v, want %d", pStat.Size, errno, len(replacedContent))
	}
	pEnd, errno := pf.SeekGuest(0, 2)
	if errno != pythonruntime.ErrnoSuccess || pEnd != int64(len(replacedContent)) {
		t.Fatalf("replaced open handle SeekEnd: off=%d errno=%v, want %d", pEnd, errno, len(replacedContent))
	}
	if _, errno := pf.SeekGuest(0, 0); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("replaced open handle SeekStart: %v", errno)
	}
	pBuf := make([]byte, len(replacedContent)+8)
	pn, errno := pf.Read(pBuf)
	if errno != pythonruntime.ErrnoSuccess || string(pBuf[:pn]) != string(replacedContent) {
		t.Fatalf("replaced open handle Read: got %q errno=%v, want %q", string(pBuf[:pn]), errno, string(replacedContent))
	}
	if errno := pf.Close(); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Close(replaced.txt): %v", errno)
	}
	// Path stat sees the new replacement file, not the old handle's text.
	newPathStat, errno := overlay.Stat(ctx, "/workspace/replaced.txt")
	if errno != pythonruntime.ErrnoSuccess || newPathStat.Size != int64(len("short")) {
		t.Fatalf("path Stat(replaced.txt): size=%d errno=%v, want %d", newPathStat.Size, errno, len("short"))
	}

	// 3. Loading a file-backed node on write releases its entry from overlay.texts immediately.
	wf, errno := overlay.Open(ctx, pythonruntime.OpenRequest{Path: "/workspace/loaded.txt", Flags: pythonruntime.OpenRead | pythonruntime.OpenWrite})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open(loaded.txt r+): %v", errno)
	}
	if _, errno := wf.Write([]byte("X")); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Write(loaded.txt): %v", errno)
	}
	overlay.mu.Lock()
	openTextsAfterLoad := len(overlay.texts)
	overlay.mu.Unlock()
	if openTextsAfterLoad != 0 {
		t.Fatalf("overlay.texts after load() = %d, want 0", openTextsAfterLoad)
	}
	if errno := wf.Close(); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Close(loaded.txt): %v", errno)
	}
}
