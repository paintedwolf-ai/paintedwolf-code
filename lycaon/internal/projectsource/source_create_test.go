package projectsource

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"syscall"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/desktoptrash"
	"github.com/lycaon/lycaon/internal/fseffect"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/sourceeffect"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestCreateProjectSourceEntryFileRoundTrip(t *testing.T) {
	t.Parallel()
	p, root := writeTestProject(t, nil)

	rel, err := createProjectSourceEntry(p, SourceEntryCreateRequest{
		Path: "src/hello.go",
		Kind: SourceEntryFile,
	})
	testutil.FailErr(t, "create", err)
	if rel != "src/hello.go" {
		t.Fatalf("path = %q", rel)
	}
	info, err := os.Stat(filepath.Join(root, "src", "hello.go"))
	testutil.FailErr(t, "stat", err)
	if info.Size() != 0 {
		t.Fatalf("new file is not empty: %d bytes", info.Size())
	}

	// A new file supplies a base hash for its first write.
	read, err := ReadProjectSource(p, SourceReadRequest{Path: "src/hello.go"})
	testutil.FailErr(t, "read", err)
	if read.SHA256 == "" {
		t.Fatal("read of a new file reported no sha256 to save against")
	}
	if _, err := writeProjectSource(p, SourceWriteRequest{
		Path:       "src/hello.go",
		Content:    "package main\n",
		Encoding:   read.Encoding,
		BaseSHA256: read.SHA256,
	}); err != nil {
		t.Fatalf("save after create: %v", err)
	}
	onDisk, err := os.ReadFile(filepath.Join(root, "src", "hello.go"))
	testutil.FailErr(t, "read back", err)
	if string(onDisk) != "package main\n" {
		t.Fatalf("on disk = %q", onDisk)
	}
}

func TestCreateProjectSourceEntryFolder(t *testing.T) {
	t.Parallel()
	p, root := writeTestProject(t, nil)

	rel, err := createProjectSourceEntry(p, SourceEntryCreateRequest{
		Path: "pkg/inner",
		Kind: SourceEntryFolder,
	})
	testutil.FailErr(t, "create folder", err)
	if rel != "pkg/inner" {
		t.Fatalf("path = %q", rel)
	}
	info, err := os.Stat(filepath.Join(root, "pkg", "inner"))
	testutil.FailErr(t, "stat", err)
	if !info.IsDir() {
		t.Fatal("created entry is not a directory")
	}

	// The new folder is browsable and can immediately take a file.
	listing, err := BrowseProjectSource(p, "", "pkg/inner")
	testutil.FailErr(t, "browse", err)
	if len(listing.Entries) != 0 {
		t.Fatalf("new folder is not empty: %+v", listing.Entries)
	}
	if _, err := createProjectSourceEntry(p, SourceEntryCreateRequest{
		Path: "pkg/inner/x.go",
		Kind: SourceEntryFile,
	}); err != nil {
		t.Fatalf("create in new folder: %v", err)
	}
}

func TestCreateProjectSourceEntryMakesParentFolders(t *testing.T) {
	t.Parallel()
	p, root := writeTestProject(t, nil)

	_, err := createProjectSourceEntry(p, SourceEntryCreateRequest{
		Path: "a/b/c/deep.txt",
		Kind: SourceEntryFile,
	})
	testutil.FailErr(t, "create", err)

	if _, err := os.Stat(filepath.Join(root, "a", "b", "c", "deep.txt")); err != nil {
		t.Fatalf("nested file missing: %v", err)
	}
}

func TestCreateProjectSourceEntryRefusesExisting(t *testing.T) {
	t.Parallel()
	p, root := writeTestProject(t, map[string]string{"src/hello.go": "package main\n"})

	// Neither kind may overwrite a file or adopt a folder that is already there.
	for _, kind := range []SourceEntryKind{SourceEntryFile, SourceEntryFolder} {
		for _, path := range []string{"src/hello.go", "src"} {
			_, err := createProjectSourceEntry(p, SourceEntryCreateRequest{Path: path, Kind: kind})
			if !errors.Is(err, ErrSourceExists) {
				t.Fatalf("%s %q err = %v, want ErrSourceExists", kind, path, err)
			}
		}
	}
	onDisk, err := os.ReadFile(filepath.Join(root, "src", "hello.go"))
	testutil.FailErr(t, "read back", err)
	if string(onDisk) != "package main\n" {
		t.Fatalf("existing file was clobbered: %q", onDisk)
	}
}

func TestCreateProjectSourceEntryJail(t *testing.T) {
	t.Parallel()
	p, _ := writeTestProject(t, nil)

	for _, kind := range []SourceEntryKind{SourceEntryFile, SourceEntryFolder} {
		for _, path := range []string{"../escape", "src/../../escape"} {
			_, err := createProjectSourceEntry(p, SourceEntryCreateRequest{Path: path, Kind: kind})
			if !errors.Is(err, ErrSourcePathDenied) {
				t.Fatalf("%s %q err = %v, want ErrSourcePathDenied", kind, path, err)
			}
		}
		_, err := createProjectSourceEntry(p, SourceEntryCreateRequest{Path: "", Kind: kind})
		if !errors.Is(err, ErrSourcePathInvalid) {
			t.Fatalf("%s empty path err = %v, want ErrSourcePathInvalid", kind, err)
		}
		name := "   "
		if kind == SourceEntryFolder {
			name = "  "
		}
		got, err := createProjectSourceEntry(p, SourceEntryCreateRequest{Path: name, Kind: kind})
		testutil.FailErr(t, "create whitespace name", err)
		if got != name {
			t.Fatalf("created %s at %q, want %q", kind, got, name)
		}
	}
}

func TestCreateProjectSourceEntryKindRequired(t *testing.T) {
	t.Parallel()
	p, root := writeTestProject(t, nil)

	for _, kind := range []SourceEntryKind{"", "symlink", "FILE"} {
		if _, err := createProjectSourceEntry(p, SourceEntryCreateRequest{
			Path: "new.txt",
			Kind: kind,
		}); !errors.Is(err, ErrSourceKindInvalid) {
			t.Fatalf("kind %q err = %v, want ErrSourceKindInvalid", kind, err)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "new.txt")); !os.IsNotExist(err) {
		t.Fatalf("refused create left something behind: %v", err)
	}
}

func TestCreateProjectSourceEntryUnknownRoot(t *testing.T) {
	t.Parallel()
	p, _ := writeTestProject(t, nil)

	if _, err := createProjectSourceEntry(p, SourceEntryCreateRequest{
		Path:   "new.txt",
		Kind:   SourceEntryFile,
		RootID: "nope",
	}); !errors.Is(err, ErrSourceNotFound) {
		t.Fatalf("err = %v, want ErrSourceNotFound", err)
	}
}

func TestCreateProjectSourceEntryPinsSelectedRoot(t *testing.T) {
	t.Parallel()
	primary := t.TempDir()
	secondary := t.TempDir()
	p := &Project{
		ID: "p1",
		Roots: []Root{
			{ID: "r1", Path: primary, IsPrimary: true},
			{ID: "r2", Path: secondary},
		},
	}

	_, err := createProjectSourceEntry(p, SourceEntryCreateRequest{
		Path:   "only-here.txt",
		Kind:   SourceEntryFile,
		RootID: "r2",
	})
	testutil.FailErr(t, "create", err)

	if _, err := os.Stat(filepath.Join(secondary, "only-here.txt")); err != nil {
		t.Fatalf("file missing from selected root: %v", err)
	}
	if _, err := os.Stat(filepath.Join(primary, "only-here.txt")); !os.IsNotExist(err) {
		t.Fatalf("file leaked into the primary root: %v", err)
	}
}

func TestCreateProjectSourceEntryNoRoots(t *testing.T) {
	t.Parallel()
	for _, kind := range []SourceEntryKind{SourceEntryFile, SourceEntryFolder} {
		if _, err := createProjectSourceEntry(&Project{ID: "p1"}, SourceEntryCreateRequest{
			Path: "new",
			Kind: kind,
		}); !errors.Is(err, ErrSourceNoRoot) {
			t.Fatalf("%s err = %v, want ErrSourceNoRoot", kind, err)
		}
	}
}

func TestCreateNeverAdoptsAnEntryMadeByAnotherWriter(t *testing.T) {
	for _, tc := range []struct {
		name  string
		kind  SourceEntryKind
		other func(string) error
	}{
		{"equal file", SourceEntryFile, func(path string) error { return os.WriteFile(path, nil, 0o600) }},
		{"other file", SourceEntryFile, func(path string) error { return os.WriteFile(path, []byte("theirs"), 0o600) }},
		{"empty folder", SourceEntryFolder, func(path string) error { return os.Mkdir(path, 0o700) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, p, root, _ := sourceMutationFixture(t)
			path := filepath.Join(root, "output")
			ctx := WithSourceEffect(t.Context(), func() error { return tc.other(path) })
			_, err := service.Create(ctx, uuid.NewString(), p, SourceEntryCreateRequest{RootID: p.Roots[0].ID, Path: "output", Kind: tc.kind})
			if !errors.Is(err, ErrSourceExists) {
				t.Fatalf("create error = %v, want ErrSourceExists", err)
			}
			info, err := os.Lstat(path)
			testutil.FailErr(t, "inspect other writer's entry", err)
			if want := map[SourceEntryKind]os.FileMode{SourceEntryFile: 0o600, SourceEntryFolder: 0o700}[tc.kind]; info.Mode().Perm() != want {
				t.Fatalf("mode = %v, want the other writer's %v", info.Mode(), want)
			}
			entries, err := os.ReadDir(root)
			testutil.FailErr(t, "list root", err)
			if len(entries) != 1 {
				t.Fatalf("create left temporary entries: %v", entries)
			}
			history, err := service.History.State(t.Context(), p.ID)
			testutil.FailErr(t, "read history", err)
			if history.Undo != nil {
				t.Fatalf("create offers to undo another writer's entry: %+v", history.Undo)
			}
		})
	}
}

func TestCreateRecoveryActsOnlyOnItsOwnEntry(t *testing.T) {
	interrupted := errors.New("fixture crash")
	for _, tc := range []struct {
		name    string
		arrange func(t *testing.T, service *SourceMutationService, row *sourceMutationRow, path string)
		status  SourceMutationStatus
		present bool
	}{
		{"folder of another writer", func(t *testing.T, _ *SourceMutationService, row *sourceMutationRow, path string) {
			// The stop falls between the recorded publication and the rename.
			entry := filepath.Join(row.Plan.StageAbs, "entry")
			testutil.FailErr(t, "drop staged file", os.Remove(entry))
			testutil.FailErr(t, "stage folder", os.Mkdir(entry, 0o755))
			identity, err := fspath.EntryIdentity(entry)
			testutil.FailErr(t, "identify staged folder", err)
			row.Plan.EntryKind, row.Plan.EffectStarted = SourceEntryFolder, true
			row.Plan.DestinationIdentity, row.Plan.PublicationMode = identity, uint32(os.ModeDir|0o755)
			testutil.FailErr(t, "create their folder", os.Mkdir(path, 0o700))
		}, SourceMutationFailed, true},
		{"equal file of another writer", func(t *testing.T, _ *SourceMutationService, row *sourceMutationRow, path string) {
			row.Plan.EffectStarted = true
			testutil.FailErr(t, "write equal file", os.WriteFile(path, nil, 0o600))
		}, SourceMutationFailed, true},
		{"own file removed afterwards", func(t *testing.T, service *SourceMutationService, row *sourceMutationRow, path string) {
			testutil.FailErr(t, "publish", service.Effects.applyMutation(t.Context(), row))
			row.Status = SourceMutationFileApplied
			testutil.FailErr(t, "remove created file", os.Remove(path))
		}, SourceMutationDiverged, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, p, root, _ := sourceMutationFixture(t)
			path, id := filepath.Join(root, "output"), uuid.NewString()
			func() {
				defer func() { _ = recover() }()
				startRecoveryOperation(t, WithSourceEffect(t.Context(), func() error { panic(interrupted) }), service, p, "create", id, "")
			}()
			row, found, err := service.Journal.load(t.Context(), id)
			testutil.FailErr(t, "load interrupted create", err)
			if !found {
				t.Fatal("interrupted create left no intent")
			}
			row.memory = testSourceOperationMemory(t)
			tc.arrange(t, service, row, path)
			testutil.FailErr(t, "persist interruption", service.Journal.update(t.Context(), row))
			restarted := NewSourceMutationService(service.Journal.db, service.settlement.recorder.(*sourceledger.Store))
			installTestTrash(t, restarted)
			testutil.FailErr(t, "recover", restarted.Recover(t.Context()))
			row, _, err = restarted.Journal.load(t.Context(), id)
			testutil.FailErr(t, "load settled create", err)
			if _, err := os.Lstat(path); row.Status != tc.status || (err == nil) != tc.present {
				t.Fatalf("status = %s (%v), want %s; entry present = %v, want %v", row.Status, row.Error, tc.status, err == nil, tc.present)
			}
			entries, err := os.ReadDir(root)
			testutil.FailErr(t, "list root", err)
			if len(entries) > 1 || (len(entries) == 1 && entries[0].Name() != "output") {
				t.Fatalf("recovery left temporary entries: %v", entries)
			}
			history, err := restarted.History.State(t.Context(), p.ID)
			testutil.FailErr(t, "read history", err)
			if history.Undo != nil {
				t.Fatalf("unowned entry gained Undo: %+v", history.Undo)
			}
		})
	}
}

// Once the entry has its name, a failed cleanup or sync is reported as an error
// of a change that did take place, with its place in the history.
func TestPublishedEntryIsSettledDespiteALaterFailure(t *testing.T) {
	for _, kind := range []string{"create", "copy", "restore", "restore from Trash"} {
		t.Run(kind, func(t *testing.T) {
			service, p, root, _ := sourceMutationFixture(t)
			testutil.FailErr(t, "seed source", os.WriteFile(filepath.Join(root, "source"), []byte("content"), 0o600))
			output, id := "output", uuid.NewString()
			if kind == "restore" {
				output = "source"
				testutil.FailErr(t, "delete with retained recovery", legacyTrash(t, service, "deleted", p, SourceDeleteRequest{RootID: p.Roots[0].ID, Path: "source"}))
			}
			if kind == "restore from Trash" {
				output = "source"
				testutil.FailErr(t, "delete", service.Delete(t.Context(), "deleted", p, SourceDeleteRequest{RootID: p.Roots[0].ID, Path: "source"}))
				service.Effects.trashRestore = func(ctx context.Context, receipt desktoptrash.Receipt, to fseffect.Location, relocate func(fseffect.Location, fseffect.Location, string) error) error {
					testutil.FailErr(t, "restore file", desktoptrash.RestoreWith(ctx, receipt, to, relocate))
					return &fseffect.PublicationError{Result: fseffect.Result{Publication: fseffect.PublicationReplaced}, Cause: syscall.EIO}
				}
			}
			ctx := WithSourceEffect(t.Context(), func() error {
				if kind == "restore from Trash" {
					return nil
				}
				return os.WriteFile(filepath.Join(root, ".paintedwolf-copy-"+id, "foreign"), nil, 0o600)
			})
			var err error
			switch kind {
			case "create":
				_, err = service.Create(ctx, id, p, SourceEntryCreateRequest{RootID: p.Roots[0].ID, Path: output, Kind: SourceEntryFile, Content: strPtr("content"), Encoding: "utf-8"})
			case "copy":
				_, err = service.Copy(ctx, id, p, SourceCopyRequest{RootID: p.Roots[0].ID, From: "source", To: output})
			default:
				_, err = service.Undo(ctx, id, p, SourceHistoryMutationRequest{ExpectedEntryID: "deleted"})
			}
			var applied *sourceeffect.AppliedError
			if !errors.As(err, &applied) {
				t.Fatalf("%s error = %v, want *sourceeffect.AppliedError", kind, err)
			}
			assertSourceHistoryFile(t, root, output, "content")
			row, _, err := service.Journal.load(t.Context(), id)
			testutil.FailErr(t, "load settled change", err)
			history, err := service.History.State(t.Context(), p.ID)
			testutil.FailErr(t, "read history", err)
			offered := history.Undo
			if output == "source" {
				offered = history.Redo
			}
			if row.Status != SourceMutationCommitted || offered == nil {
				t.Fatalf("published %s settled as %s with history %+v", kind, row.Status, history)
			}
		})
	}
}
