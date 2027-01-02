package pythondocuments

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

// refusingStore refuses to describe one path and to list one folder.
type refusingStore struct {
	DocumentStore
	stat, list string
}

func (s *refusingStore) StatDocument(ctx context.Context, target pythonruntime.CanonicalTarget) (DocumentSnapshot, pythonruntime.Errno) {
	if s.stat != "" && cleanRelPath(target.RelPath) == s.stat {
		return DocumentSnapshot{Target: target}, pythonruntime.ErrnoEACCES
	}
	return s.DocumentStore.StatDocument(ctx, target)
}

func (s *refusingStore) ListDir(ctx context.Context, target pythonruntime.CanonicalTarget) ([]pythonruntime.DirEntry, pythonruntime.Errno) {
	if s.list != "" && cleanRelPath(target.RelPath) == s.list {
		return nil, pythonruntime.ErrnoEACCES
	}
	return s.DocumentStore.ListDir(ctx, target)
}

type dirAwareMutationDoor struct {
	*testMutationDoor
}

func (d *dirAwareMutationDoor) RenamePath(ctx context.Context, req PublishMoveRequest) (PublishResult, error) {
	if req.Mode.IsDir() {
		src := filepath.Join(d.rootDir, filepath.FromSlash(cleanRelPath(req.Source.RelPath)))
		dst := filepath.Join(d.rootDir, filepath.FromSlash(cleanRelPath(req.Target.RelPath)))
		if err := os.Rename(src, dst); err != nil {
			return PublishResult{}, err
		}
		return PublishResult{CommittedRevision: DocumentRevision{
			RootID:           req.Target.RootID,
			Branch:           req.Target.Branch,
			DocumentRevision: "dir:moved",
		}}, nil
	}
	return d.testMutationDoor.RenamePath(ctx, req)
}

func TestOverlayRenameDirectoryMovesDescendantsInOverlayAndOnDisk(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("new folder created in overlay", func(t *testing.T) {
		t.Parallel()
		rootDir := t.TempDir()
		store := NewHostDocumentStore([]HostRootConfig{
			{ID: "ws", Dir: rootDir},
		}, nil, &dirAwareMutationDoor{testMutationDoor: &testMutationDoor{rootDir: rootDir}})
		adapter := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "exec-new-dir",
			Store:       store,
			Roots:       []RootSpec{{ID: "ws", Label: "ws", GuestPath: "/ws", Default: true}},
		})

		if errno := adapter.Mkdir(ctx, "/ws/dirA", 0o755); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Mkdir dirA: %v", errno)
		}
		f, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
			Path:  "/ws/dirA/hello.txt",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
			Mode:  0o644,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Open dirA/hello.txt: %v", errno)
		}
		if _, wErrno := f.Write([]byte("from-new-dir")); wErrno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Write dirA/hello.txt: %v", wErrno)
		}
		if cErrno := f.Close(); cErrno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Close dirA/hello.txt: %v", cErrno)
		}

		if errno := adapter.Rename(ctx, "/ws/dirA", "/ws/dirB"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename dirA -> dirB: %v", errno)
		}

		entries, rdErrno := adapter.ReadDir(ctx, "/ws/dirB")
		if rdErrno != pythonruntime.ErrnoSuccess || len(entries) != 1 || entries[0].Name != "hello.txt" {
			t.Fatalf("ReadDir /ws/dirB = %+v (%v), want [hello.txt]", entries, rdErrno)
		}
		if _, stErrno := adapter.Stat(ctx, "/ws/dirA/hello.txt"); stErrno != pythonruntime.ErrnoENOENT {
			t.Fatalf("Stat /ws/dirA/hello.txt = %v, want ENOENT", stErrno)
		}

		report, err := adapter.Settle(ctx, true)
		if err != nil || len(report.Published) == 0 {
			t.Fatalf("Settle: report=%+v err=%v", report, err)
		}
		got, err := os.ReadFile(filepath.Join(rootDir, "dirB", "hello.txt"))
		if err != nil || string(got) != "from-new-dir" {
			t.Fatalf("disk dirB/hello.txt = %q (%v), want from-new-dir", string(got), err)
		}
		if _, err := os.Stat(filepath.Join(rootDir, "dirA")); !os.IsNotExist(err) {
			t.Fatalf("disk dirA still exists: %v", err)
		}
	})

	t.Run("existing folder on disk with new and existing files", func(t *testing.T) {
		t.Parallel()
		rootDir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(rootDir, "oldDir"), 0o755); err != nil {
			t.Fatalf("mkdir oldDir: %v", err)
		}
		if err := os.WriteFile(filepath.Join(rootDir, "oldDir", "existing.txt"), []byte("orig"), 0o600); err != nil {
			t.Fatalf("write existing.txt: %v", err)
		}
		store := NewHostDocumentStore([]HostRootConfig{
			{ID: "ws", Dir: rootDir},
		}, nil, &dirAwareMutationDoor{testMutationDoor: &testMutationDoor{rootDir: rootDir}})
		adapter := NewOverlayAdapter(OverlayConfig{
			ExecutionID: "exec-existing-dir",
			Store:       store,
			Roots:       []RootSpec{{ID: "ws", Label: "ws", GuestPath: "/ws", Default: true}},
		})

		f, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
			Path:  "/ws/oldDir/added.txt",
			Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
			Mode:  0o644,
		})
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Open oldDir/added.txt: %v", errno)
		}
		if _, wErrno := f.Write([]byte("added-before-rename")); wErrno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Write oldDir/added.txt: %v", wErrno)
		}
		if cErrno := f.Close(); cErrno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Close oldDir/added.txt: %v", cErrno)
		}

		if errno := adapter.Rename(ctx, "/ws/oldDir", "/ws/newDir"); errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("Rename oldDir -> newDir: %v", errno)
		}

		entries, rdErrno := adapter.ReadDir(ctx, "/ws/newDir")
		if rdErrno != pythonruntime.ErrnoSuccess || len(entries) != 2 {
			t.Fatalf("ReadDir /ws/newDir = %+v (%v), want 2 entries (added.txt, existing.txt)", entries, rdErrno)
		}
		if _, stErrno := adapter.Stat(ctx, "/ws/oldDir/added.txt"); stErrno != pythonruntime.ErrnoENOENT {
			t.Fatalf("Stat /ws/oldDir/added.txt = %v, want ENOENT", stErrno)
		}

		report, err := adapter.Settle(ctx, true)
		if err != nil || len(report.Published) == 0 {
			t.Fatalf("Settle: report=%+v err=%v", report, err)
		}
		gotAdded, err := os.ReadFile(filepath.Join(rootDir, "newDir", "added.txt"))
		if err != nil || string(gotAdded) != "added-before-rename" {
			t.Fatalf("disk newDir/added.txt = %q (%v), want added-before-rename", string(gotAdded), err)
		}
		gotExisting, err := os.ReadFile(filepath.Join(rootDir, "newDir", "existing.txt"))
		if err != nil || string(gotExisting) != "orig" {
			t.Fatalf("disk newDir/existing.txt = %q (%v), want orig", string(gotExisting), err)
		}
		if _, err := os.Stat(filepath.Join(rootDir, "oldDir")); !os.IsNotExist(err) {
			t.Fatalf("disk oldDir still exists: %v", err)
		}
	})
}

func TestOverlayReadDirCaseFoldingPreservesSpellingAndBlocksRmdir(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	store := NewMemoryDocumentStore()
	adapter := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "exec-casefold",
		Store:       store,
		Roots: []RootSpec{{
			ID:        "ws",
			Label:     "ws",
			GuestPath: "/ws",
			Default:   true,
			Folding:   layeredfs.NameFolding{Case: true, Unicode: true},
		}},
	})

	if errno := adapter.Mkdir(ctx, "/ws/Docs", 0o755); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Mkdir Docs: %v", errno)
	}
	f, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
		Path:  "/ws/Docs/Report.md",
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenCreate | pythonruntime.OpenTruncate,
		Mode:  0o644,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open Docs/Report.md: %v", errno)
	}
	if _, wErrno := f.Write([]byte("hi")); wErrno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Write Docs/Report.md: %v", wErrno)
	}
	if cErrno := f.Close(); cErrno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Close Docs/Report.md: %v", cErrno)
	}

	entries, rdErrno := adapter.ReadDir(ctx, "/ws/Docs")
	if rdErrno != pythonruntime.ErrnoSuccess || len(entries) != 1 || entries[0].Name != "Report.md" {
		t.Fatalf("ReadDir /ws/Docs = %+v (%v), want [Report.md]", entries, rdErrno)
	}
	if rmErrno := adapter.Rmdir(ctx, "/ws/Docs"); rmErrno != pythonruntime.ErrnoEEXIST {
		t.Fatalf("Rmdir non-empty /ws/Docs = %v, want EEXIST", rmErrno)
	}
}

// caselessStore finds the stored path under any case, as such a disk does.
type caselessStore struct {
	DocumentStore
	stored []string
}

func (s *caselessStore) onDisk(target pythonruntime.CanonicalTarget) pythonruntime.CanonicalTarget {
	for _, rel := range s.stored {
		if strings.EqualFold(rel, target.RelPath) {
			target.RelPath = rel
		}
	}
	return target
}

func (s *caselessStore) ReadDocument(ctx context.Context, target pythonruntime.CanonicalTarget) (DocumentSnapshot, pythonruntime.Errno) {
	snap, errno := s.DocumentStore.ReadDocument(ctx, s.onDisk(target))
	snap.Target = target
	return snap, errno
}

func (s *caselessStore) StatDocument(ctx context.Context, target pythonruntime.CanonicalTarget) (DocumentSnapshot, pythonruntime.Errno) {
	snap, errno := s.DocumentStore.StatDocument(ctx, s.onDisk(target))
	snap.Target = target
	return snap, errno
}

func (s *caselessStore) ListDir(ctx context.Context, target pythonruntime.CanonicalTarget) ([]pythonruntime.DirEntry, pythonruntime.Errno) {
	return s.DocumentStore.ListDir(ctx, s.onDisk(target))
}

// On a disk without case, a listing holds a stored file once and as the disk
// spells it, until the program renames or removes it.
func TestOverlayReadDirMergesOtherSpellingsOfAStoredFile(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := NewMemoryDocumentStore()
	base.SetDir("ws", "", "Docs", 0o755)
	base.SetSaved("ws", "", "Docs/Report.md", []byte("stored"), 0o644)
	adapter := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "exec-other-spelling",
		Store:       &caselessStore{DocumentStore: base, stored: []string{"Docs", "Docs/Report.md"}},
		Roots: []RootSpec{{
			ID: "ws", Label: "ws", GuestPath: "/ws", Default: true,
			Folding: layeredfs.NameFolding{Case: true, Unicode: true},
		}},
	})
	listed := func() []string {
		t.Helper()
		entries, errno := adapter.ReadDir(ctx, "/ws/docs")
		if errno != pythonruntime.ErrnoSuccess {
			t.Fatalf("ReadDir: %v", errno)
		}
		var names []string
		for _, entry := range entries {
			names = append(names, entry.Name)
		}
		return names
	}

	f, errno := adapter.Open(ctx, pythonruntime.OpenRequest{
		Path:  "/ws/docs/report.md",
		Flags: pythonruntime.OpenWrite | pythonruntime.OpenTruncate,
	})
	if errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open under another spelling: %v", errno)
	}
	_ = f.Close()
	if got := listed(); !slices.Equal(got, []string{"Report.md"}) {
		t.Fatalf("after a write: %q, want Report.md once", got)
	}
	if errno := adapter.Rename(ctx, "/ws/Docs/Report.md", "/ws/Docs/REPORT.md"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Rename to another case: %v", errno)
	}
	if got := listed(); !slices.Equal(got, []string{"REPORT.md"}) {
		t.Fatalf("after a rename: %q, want REPORT.md once", got)
	}
	if errno := adapter.Unlink(ctx, "/ws/DOCS/report.MD"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Unlink under another spelling: %v", errno)
	}
	if got := listed(); len(got) != 0 {
		t.Fatalf("after a removal: %q, want nothing", got)
	}
}

func TestOverlayReadDirAndRmdirPropagateHostListDirError(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := NewMemoryDocumentStore()
	base.SetDir("ws", "", "locked", 0o755)
	store := &refusingStore{DocumentStore: base, list: "locked"}
	adapter := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "exec-listdir-err",
		Store:       store,
		Roots:       []RootSpec{{ID: "ws", Label: "ws", GuestPath: "/ws", Default: true}},
	})

	if _, rdErrno := adapter.ReadDir(ctx, "/ws/locked"); rdErrno != pythonruntime.ErrnoEACCES {
		t.Fatalf("ReadDir /ws/locked = %v, want EACCES", rdErrno)
	}
	if rmErrno := adapter.Rmdir(ctx, "/ws/locked"); rmErrno != pythonruntime.ErrnoEACCES {
		t.Fatalf("Rmdir /ws/locked = %v, want EACCES", rmErrno)
	}
}

// A path that the host refuses to describe is not a free one.
func TestOverlayMkdirAndRenameRefuseATargetTheHostDoesNotDescribe(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := NewMemoryDocumentStore()
	base.SetSaved("ws", "", "source.txt", []byte("source"), 0o644)
	base.SetSaved("ws", "", "refused", []byte("kept"), 0o644)
	adapter := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "exec-refused-target",
		Store:       &refusingStore{DocumentStore: base, stat: "refused"},
		Roots:       []RootSpec{{ID: "ws", Label: "ws", GuestPath: "/ws", Default: true}},
	})

	if errno := adapter.Mkdir(ctx, "/ws/refused", 0o755); errno != pythonruntime.ErrnoEACCES {
		t.Fatalf("Mkdir over a refused path = %v, want EACCES", errno)
	}
	if errno := adapter.Rename(ctx, "/ws/source.txt", "/ws/refused"); errno != pythonruntime.ErrnoEACCES {
		t.Fatalf("Rename onto a refused path = %v, want EACCES", errno)
	}
	if _, errno := adapter.Stat(ctx, "/ws/source.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Stat of the source after the refused rename = %v, want success", errno)
	}
}

// A folder rename that stops at an unreadable subfolder leaves it unreadable,
// not empty.
func TestOverlayFailedFolderRenameKeepsTheUnreadableSubfolder(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	base := NewMemoryDocumentStore()
	base.SetDir("ws", "", "old", 0o755)
	base.SetDir("ws", "", "old/sub", 0o755)
	base.SetSaved("ws", "", "old/sub/kept.txt", []byte("kept"), 0o644)
	adapter := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "exec-refused-subfolder",
		Store:       &refusingStore{DocumentStore: base, list: "old/sub"},
		Roots:       []RootSpec{{ID: "ws", Label: "ws", GuestPath: "/ws", Default: true}},
	})

	if errno := adapter.Rename(ctx, "/ws/old", "/ws/new"); errno != pythonruntime.ErrnoEACCES {
		t.Fatalf("Rename = %v, want EACCES", errno)
	}
	if entries, errno := adapter.ReadDir(ctx, "/ws/old/sub"); errno != pythonruntime.ErrnoEACCES {
		t.Fatalf("ReadDir after the failed rename = %+v (%v), want EACCES", entries, errno)
	}
	if errno := adapter.Rmdir(ctx, "/ws/old/sub"); errno != pythonruntime.ErrnoEACCES {
		t.Fatalf("Rmdir after the failed rename = %v, want EACCES", errno)
	}
	if _, errno := adapter.Stat(ctx, "/ws/old/sub/kept.txt"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Stat of the file in the unreadable folder = %v, want success", errno)
	}
}

type countingReadStore struct {
	DocumentStore
	readCalls       int
	deniedRelPath   string
	deniedReadErrno pythonruntime.Errno
}

func (s *countingReadStore) ReadDocument(ctx context.Context, target pythonruntime.CanonicalTarget) (DocumentSnapshot, pythonruntime.Errno) {
	if s.deniedRelPath != "" && cleanRelPath(target.RelPath) == s.deniedRelPath {
		s.readCalls++
		return DocumentSnapshot{Target: target}, s.deniedReadErrno
	}
	if cleanRelPath(target.RelPath) != "" {
		s.readCalls++
	}
	return s.DocumentStore.ReadDocument(ctx, target)
}

func TestOverlayRenameDirectoryIsLazyAndSurfacesUnreadableFileOnOpen(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	rootDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(rootDir, "old"), 0o755); err != nil {
		t.Fatalf("mkdir old: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "old", "ok.txt"), []byte("hello"), 0o600); err != nil {
		t.Fatalf("write ok.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "old", "secret.txt"), []byte("nope"), 0o600); err != nil {
		t.Fatalf("write secret.txt: %v", err)
	}

	base := NewHostDocumentStore([]HostRootConfig{
		{ID: "ws", Dir: rootDir},
	}, nil, &dirAwareMutationDoor{testMutationDoor: &testMutationDoor{rootDir: rootDir}})
	store := &countingReadStore{
		DocumentStore:   base,
		deniedRelPath:   "old/secret.txt",
		deniedReadErrno: pythonruntime.ErrnoEACCES,
	}
	adapter := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "exec-lazy-rename",
		Store:       store,
		Roots:       []RootSpec{{ID: "ws", Label: "ws", GuestPath: "/ws", Default: true}},
	})

	if errno := adapter.Rename(ctx, "/ws/old", "/ws/new"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Rename /ws/old -> /ws/new: %v", errno)
	}
	// Rename only reads metadata for the directory itself (and destination absence),
	// never eagerly reading descendant file bodies.
	if store.readCalls > 2 {
		t.Fatalf("ReadDocument called %d times during directory rename, want <= 2 (no eager descendant reads)", store.readCalls)
	}

	// ReadDir works without reading descendant file bodies.
	readsBeforeDir := store.readCalls
	entries, rdErrno := adapter.ReadDir(ctx, "/ws/new")
	if rdErrno != pythonruntime.ErrnoSuccess || len(entries) != 2 {
		t.Fatalf("ReadDir /ws/new = %+v (%v), want 2 entries", entries, rdErrno)
	}
	if store.readCalls != readsBeforeDir {
		t.Fatalf("ReadDir triggered %d unexpected ReadDocument calls", store.readCalls-readsBeforeDir)
	}

	// Old descendant path must be missing after rename.
	if _, stErrno := adapter.Stat(ctx, "/ws/old/ok.txt"); stErrno != pythonruntime.ErrnoENOENT {
		t.Fatalf("Stat /ws/old/ok.txt = %v, want ENOENT", stErrno)
	}

	// Opening an unreadable descendant surfaces EACCES lazily.
	if _, openErr := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "/ws/new/secret.txt", Flags: pythonruntime.OpenRead}); openErr != pythonruntime.ErrnoEACCES {
		t.Fatalf("Open /ws/new/secret.txt = %v, want EACCES", openErr)
	}

	// Opening a readable descendant lazily loads its contents.
	f, openErr := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "/ws/new/ok.txt", Flags: pythonruntime.OpenRead})
	if openErr != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open /ws/new/ok.txt: %v", openErr)
	}
	buf := make([]byte, 32)
	n, _ := f.Read(buf)
	_ = f.Close()
	if string(buf[:n]) != "hello" {
		t.Fatalf("read /ws/new/ok.txt = %q, want %q", string(buf[:n]), "hello")
	}

	if _, err := adapter.Settle(ctx, true); err != nil {
		t.Fatalf("Settle: %v", err)
	}
	got, err := os.ReadFile(filepath.Join(rootDir, "new", "ok.txt"))
	if err != nil || string(got) != "hello" {
		t.Fatalf("disk new/ok.txt = %q (%v), want hello", string(got), err)
	}
}

func TestOverlayRenameMoveOutThenTouchOrRemainsOrderedBeforeFolderMove(t *testing.T) {
	ctx := context.Background()
	for _, variant := range []string{"append_moved_file", "move_file_again"} {
		t.Run(variant, func(t *testing.T) {
			rootDir := t.TempDir()
			if err := os.MkdirAll(filepath.Join(rootDir, "old"), 0o750); err != nil {
				t.Fatalf("mkdir old: %v", err)
			}
			if err := os.WriteFile(filepath.Join(rootDir, "old", "a.txt"), []byte("alpha"), 0o600); err != nil {
				t.Fatalf("write old/a.txt: %v", err)
			}
			if err := os.WriteFile(filepath.Join(rootDir, "old", "b.txt"), []byte("beta"), 0o600); err != nil {
				t.Fatalf("write old/b.txt: %v", err)
			}

			door := &dirAwareMutationDoor{testMutationDoor: &testMutationDoor{rootDir: rootDir}}
			store := NewHostDocumentStore([]HostRootConfig{{ID: "ws", Dir: rootDir}}, nil, door)
			adapter := NewOverlayAdapter(OverlayConfig{
				ExecutionID: "exec-" + variant,
				Store:       store,
				Roots:       []RootSpec{{ID: "ws", Label: "ws", GuestPath: "/ws", Default: true}},
			})

			if errno := adapter.Rename(ctx, "/ws/old/a.txt", "/ws/x.txt"); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("Rename old/a.txt -> x.txt: %v", errno)
			}
			if errno := adapter.Rename(ctx, "/ws/old", "/ws/new"); errno != pythonruntime.ErrnoSuccess {
				t.Fatalf("Rename old -> new: %v", errno)
			}
			wantPath := filepath.Join(rootDir, "x.txt")
			wantContent := "alpha"
			if variant == "append_moved_file" {
				f, openErr := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "/ws/x.txt", Flags: pythonruntime.OpenWrite | pythonruntime.OpenAppend})
				if openErr != pythonruntime.ErrnoSuccess {
					t.Fatalf("Open x.txt for append: %v", openErr)
				}
				if _, wErr := f.Write([]byte("-more")); wErr != pythonruntime.ErrnoSuccess {
					t.Fatalf("Write x.txt: %v", wErr)
				}
				if cErr := f.Close(); cErr != pythonruntime.ErrnoSuccess {
					t.Fatalf("Close x.txt: %v", cErr)
				}
				wantContent = "alpha-more"
			} else {
				if errno := adapter.Rename(ctx, "/ws/x.txt", "/ws/y.txt"); errno != pythonruntime.ErrnoSuccess {
					t.Fatalf("Rename x.txt -> y.txt: %v", errno)
				}
				wantPath = filepath.Join(rootDir, "y.txt")
			}

			report, err := adapter.Settle(ctx, true)
			if err != nil {
				t.Fatalf("Settle(%s): %v (report=%+v)", variant, err, report)
			}
			gotMoved, err := os.ReadFile(wantPath)
			if err != nil || string(gotMoved) != wantContent {
				t.Fatalf("disk %s = %q (%v), want %q", wantPath, gotMoved, err, wantContent)
			}
			gotB, err := os.ReadFile(filepath.Join(rootDir, "new", "b.txt"))
			if err != nil || string(gotB) != "beta" {
				t.Fatalf("disk new/b.txt = %q (%v), want beta", gotB, err)
			}
			if _, err := os.Lstat(filepath.Join(rootDir, "old")); !os.IsNotExist(err) {
				t.Fatalf("old dir still exists: %v", err)
			}
		})
	}
}

func TestRelocateRelPathCaseInsensitiveCutsByPathParts(t *testing.T) {
	if got := relocateRelPath("Docs/Report.md", "docs", "New"); got != "New/Report.md" {
		t.Fatalf("relocateRelPath(Docs/Report.md, docs, New) = %q, want New/Report.md", got)
	}
	if got := relocateRelPath("A/B/C.txt", "a/b", "X/Y"); got != "X/Y/C.txt" {
		t.Fatalf("relocateRelPath(A/B/C.txt, a/b, X/Y) = %q, want X/Y/C.txt", got)
	}
}

func TestOverlayRenameDirSetTimesUnopenedFileAndPostSettleRead(t *testing.T) {
	ctx := context.Background()
	rootDir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(rootDir, "old"), 0o750); err != nil {
		t.Fatalf("mkdir old: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "old", "unopened.txt"), []byte("still-here"), 0o600); err != nil {
		t.Fatalf("write unopened.txt: %v", err)
	}
	if err := os.WriteFile(filepath.Join(rootDir, "old", "untouched.txt"), []byte("read-after-settle"), 0o600); err != nil {
		t.Fatalf("write untouched.txt: %v", err)
	}

	door := &dirAwareMutationDoor{testMutationDoor: &testMutationDoor{rootDir: rootDir}}
	store := NewHostDocumentStore([]HostRootConfig{{ID: "ws", Dir: rootDir}}, nil, door)
	adapter := NewOverlayAdapter(OverlayConfig{
		ExecutionID: "exec-rename-utimes",
		Store:       store,
		Roots:       []RootSpec{{ID: "ws", Label: "ws", GuestPath: "/ws", Default: true}},
	})

	if errno := adapter.Rename(ctx, "/ws/old", "/ws/new"); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Rename old -> new: %v", errno)
	}
	targetTime := time.Date(2025, 4, 5, 6, 7, 8, 0, time.UTC).UnixNano()
	if errno := adapter.Utimens(ctx, "/ws/new/unopened.txt", targetTime, targetTime, true); errno != pythonruntime.ErrnoSuccess {
		t.Fatalf("Utimens unopened file: %v", errno)
	}
	if _, err := adapter.Settle(ctx, true); err != nil {
		t.Fatalf("Settle after Utimes on unopened renamed file: %v", err)
	}
	// Post-settle read of an untouched file through the same adapter must resolve at new/untouched.txt.
	f, openErr := adapter.Open(ctx, pythonruntime.OpenRequest{Path: "/ws/new/untouched.txt", Flags: pythonruntime.OpenRead})
	if openErr != pythonruntime.ErrnoSuccess {
		t.Fatalf("Open /ws/new/untouched.txt after Settle: %v", openErr)
	}
	buf := make([]byte, 32)
	n, _ := f.Read(buf)
	_ = f.Close()
	if string(buf[:n]) != "read-after-settle" {
		t.Fatalf("post-settle read = %q, want read-after-settle", string(buf[:n]))
	}
}
