package survey

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/sourcegraph/graph"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/internal/testfixture"
)

func TestDatabaseInventoryScopeAcrossOrigins(t *testing.T) {
	for _, state := range []string{"unwatched", "outdated", "indexed"} {
		t.Run(state, func(t *testing.T) {
			root := t.TempDir()
			ctx := t.Context()
			write := func(path, text string) {
				t.Helper()
				full := filepath.Join(root, path)
				testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Dir(full), 0700))
				testutil.FailErr(t, "write", os.WriteFile(full, []byte(text), 0600))
			}
			write(".gitignore", "ignored/\n")
			write("pkg/.gitignore", "local*.py\n")
			for _, name := range []string{"pkg/dirty.py", "ignored/hidden.py", "pkg/private/hidden.py", "pkg/local.py", "pkg/off.py", "pkg/.secret.py"} {
				write(name, "disk")
			}
			tc := testfixture.Context(root)
			tc.Identity.ProjectID = "p"
			docs := &databaseDrafts{drafts: map[string]tools.EditorDocumentText{}}
			tc.Source.EditorDocuments = docs
			for _, name := range []string{"pkg/dirty.py", "pkg/new.py", "ignored/new.py", "pkg/local-new.py", "pkg/private/new.py", "pkg/.secret.py"} {
				docs.drafts[name] = tools.EditorDocumentText{ID: name, Path: name, RootID: "r1", Revision: 2, Text: "draft", Dirty: true, Absent: name != "pkg/dirty.py" && name != "pkg/.secret.py"}
			}
			v, _, _ := scopedSource(t, root, tc)
			catalog := sourcecatalog.New()
			v.Catalog = catalog
			roots := []sourcecatalog.Root{{ID: v.Root.ID, Path: root}}
			if state == "outdated" {
				write("removed.py", "obsolete")
				_, _, err := catalog.ObserveWithin(ctx, "p", roots, time.Minute)
				testutil.FailErr(t, "prior snapshot", err)
				testutil.FailErr(t, "remove obsolete", os.Remove(filepath.Join(root, "removed.py")))
			}
			write("pkg/current.py", "current")
			if state == "indexed" {
				repochangetest.Watch(t, root)
				_, _, err := catalog.ObserveWithin(ctx, "p", roots, time.Minute)
				testutil.FailErr(t, "indexed snapshot", err)
			}
			v.Scope.Filter = func(path string, dir bool) bool {
				if dir {
					return path != "pkg/private"
				}
				return path != "pkg/off.py"
			}
			var disk []string
			capture := v.Capture
			v.Capture = func(ctx context.Context, path string) (string, func(), error) {
				disk = append(disk, filepath.Base(path))
				return capture(ctx, path)
			}
			v.ensureScope()
			v.watched = repochange.Coverage(root).Complete
			indexed, found := false, false
			err := v.walkSources(ctx, func(e sourcecatalog.Entry) sourcecatalog.WalkStep {
				if e.Path == "pkg/current.py" {
					found = true
					indexed = e.RootID == v.Root.ID
				}
				return sourcecatalog.WalkContinue
			})
			testutil.FailErr(t, "inventory origin", err)
			if !found || indexed != (state == "indexed") || indexed != v.watched {
				t.Fatalf("expected %s, found=%v indexed=%v watched=%v", state, found, indexed, v.watched)
			}
			// A selected path can arrive without an earlier full walk.
			// Excluded parents must prevent both editor opens and disk
			// captures, even when the filename itself passes the filter.
			for _, denied := range []string{"pkg/private/hidden.py", "pkg/private/new.py", "ignored/new.py", "pkg/local-new.py", "pkg/.secret.py", "pkg/off.py"} {
				probe, _, _ := scopedSource(t, root, tc)
				probe.Scope.Filter, probe.Catalog, probe.Capture = v.Scope.Filter, catalog, v.Capture
				selected, err := probe.FilesAt(ctx, denied)
				testutil.FailErr(t, "check excluded selection", err)
				if len(selected) != 0 || len(disk) != 0 || len(docs.opened) != 0 {
					t.Fatalf("excluded selection %s reached a source owner: files=%v disk=%v editor=%v", denied, selected, disk, docs.opened)
				}
			}
			for pass := range 2 {
				diskBefore := len(disk)
				editorBefore := len(docs.opened)
				files, err := v.Files(ctx)
				testutil.FailErr(t, "authorized inventory", err)
				var paths []string
				for _, f := range files {
					paths = append(paths, f.Path)
				}
				slices.Sort(paths)
				if !slices.Equal(paths, []string{"pkg/current.py", "pkg/dirty.py", "pkg/new.py"}) {
					t.Fatalf("pass %d paths=%v", pass, paths)
				}
				if pass == 0 {
					slices.Sort(docs.opened)
					wantDisk := []string{"current.py", "current.py"}
					if state == "indexed" && repochange.PlatformBarrierOrdered {
						wantDisk = []string{"current.py"}
					}
					if !slices.Equal(docs.opened, []string{"pkg/dirty.py", "pkg/new.py"}) || !slices.Equal(disk, wantDisk) {
						t.Fatalf("pass 0 listing: editor=%v disk=%v wantDisk=%v", docs.opened, disk, wantDisk)
					}
				} else if len(disk) != diskBefore || len(docs.opened) != editorBefore {
					t.Fatalf("repeat Files opened extra sources: disk=%v editor=%v", disk[diskBefore:], docs.opened[editorBefore:])
				}
				for _, f := range files {
					text, err := v.Read(ctx, f)
					testutil.FailErr(t, "read", err)
					want := "draft"
					if f.Path == "pkg/current.py" {
						want = "current"
					}
					if string(text) != want {
						t.Fatalf("wrong origin %s=%q", f.Path, text)
					}
				}
				for _, name := range disk {
					if name != "current.py" {
						t.Fatalf("unexpected disk capture %q (disk=%v)", name, disk)
					}
				}
				for _, name := range docs.opened {
					if name != "pkg/dirty.py" && name != "pkg/new.py" {
						t.Fatalf("unexpected editor open %q (editor=%v)", name, docs.opened)
					}
				}
			}
		})
	}
}

func notifyWatcherChange(ctx context.Context, root string, paths ...string) {
	repochange.Notify(ctx, repochange.Event{
		ProjectDir: root,
		Kind:       repochange.WorktreeChanged,
		Source:     repochange.SourceWatcher,
		Paths:      paths,
	})
}

func TestDatabaseInventoryConfirmReadVerifiesDisk(t *testing.T) {
	t.Run("late notices without disk change succeed without retrying", func(t *testing.T) {
		for _, watched := range []bool{false, true} {
			name := "unwatched"
			if watched {
				name = "watched"
			}
			t.Run(name, func(t *testing.T) {
				root := t.TempDir()
				ctx := t.Context()
				testutil.FailErr(t, "write", os.WriteFile(filepath.Join(root, "a.go"), []byte("package p\n"), 0o600))
				if watched {
					repochangetest.Watch(t, root)
				}
				tc := testfixture.Context(root)
				tc.Identity.ProjectID = "p"
				v, _, _ := scopedSource(t, root, tc)
				defer v.Close()
				v.Catalog = sourcecatalog.New()
				baseCapture := v.Capture
				var notifications int
				v.Capture = func(c context.Context, p string) (string, func(), error) {
					// Repeated late notices — including during verification — must
					// not cause a retry or revoke an unchanged snapshot.
					for range 3 {
						notifications++
						notifyWatcherChange(c, root)
					}
					return baseCapture(c, p)
				}
				files, err := v.Files(ctx)
				testutil.FailErr(t, "late notices should not revoke unchanged scan", err)
				if len(files) != 1 || files[0].Path != "a.go" {
					t.Fatalf("files=%+v, want [a.go]", files)
				}
				if notifications == 0 {
					t.Fatal("expected late notices to fire during scan")
				}
			})
		}
	})

	t.Run("modified file already read revokes", func(t *testing.T) {
		root := t.TempDir()
		ctx := t.Context()
		target := filepath.Join(root, "a.go")
		testutil.FailErr(t, "write", os.WriteFile(target, []byte("package p\n"), 0o600))
		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"
		v, _, _ := scopedSource(t, root, tc)
		defer v.Close()
		v.Catalog = sourcecatalog.New()
		baseCapture := v.Capture
		changed := false
		v.Capture = func(c context.Context, p string) (string, func(), error) {
			text, release, err := baseCapture(c, p)
			if err == nil && !changed {
				changed = true
				testutil.FailErr(t, "modify", os.WriteFile(target, []byte("package p // changed\n"), 0o600))
				notifyWatcherChange(c, root, "a.go")
			}
			return text, release, err
		}
		if _, err := v.Files(ctx); !errors.Is(err, graph.ErrRevoked) {
			t.Fatalf("Files() after modifying read file = %v, want ErrRevoked", err)
		}
	})

	t.Run("watched folder edit with held-back report revokes", func(t *testing.T) {
		for _, tcCase := range []struct {
			name    string
			status  repochange.SettleStatus
			useReal bool
		}{
			{name: "real-watcher-unnotified-edit", useReal: true},
			{name: "barrier-unsettled", status: repochange.SettleUnsettled},
			{name: "barrier-unproven", status: repochange.SettleUnproven},
		} {
			t.Run(tcCase.name, func(t *testing.T) {
				root := t.TempDir()
				ctx := t.Context()
				target := filepath.Join(root, "a.go")
				testutil.FailErr(t, "write", os.WriteFile(target, []byte("package p\n"), 0o600))
				repochangetest.Watch(t, root)
				tc := testfixture.Context(root)
				tc.Identity.ProjectID = "p"
				v, _, _ := scopedSource(t, root, tc)
				defer v.Close()
				v.Catalog = sourcecatalog.New()
				if !tcCase.useReal {
					v.settleRoot = func(context.Context, string, time.Duration) repochange.SettleStatus {
						return tcCase.status
					}
				}
				baseCapture := v.Capture
				changed := false
				v.Capture = func(c context.Context, p string) (string, func(), error) {
					text, release, err := baseCapture(c, p)
					if err == nil && !changed {
						changed = true
						// Edit on disk without waiting for or delivering a watcher report.
						testutil.FailErr(t, "modify", os.WriteFile(target, []byte("package p // held\n"), 0o600))
					}
					return text, release, err
				}
				if _, err := v.Files(ctx); !errors.Is(err, graph.ErrRevoked) {
					t.Fatalf("Files() with held-back report = %v, want ErrRevoked", err)
				}
			})
		}
	})
}

func TestDatabaseInventoryConfirmReadVerifiesFolderMembership(t *testing.T) {
	t.Run("new file in listed folder revokes", func(t *testing.T) {
		root := t.TempDir()
		ctx := t.Context()
		sub := filepath.Join(root, "sub")
		testutil.FailErr(t, "mkdir", os.MkdirAll(sub, 0o700))
		testutil.FailErr(t, "write", os.WriteFile(filepath.Join(sub, "a.go"), []byte("package sub\n"), 0o600))
		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"
		v, _, _ := scopedSource(t, root, tc)
		defer v.Close()
		v.Catalog = sourcecatalog.New()
		baseCapture := v.Capture
		created := false
		v.Capture = func(c context.Context, p string) (string, func(), error) {
			text, release, err := baseCapture(c, p)
			if err == nil && !created {
				created = true
				testutil.FailErr(t, "create new file", os.WriteFile(filepath.Join(sub, "new.go"), []byte("package sub\n"), 0o600))
				notifyWatcherChange(c, root, "sub/new.go")
			}
			return text, release, err
		}
		if _, err := v.Files(ctx); !errors.Is(err, graph.ErrRevoked) {
			t.Fatalf("Files() after creating file in listed folder = %v, want ErrRevoked", err)
		}
	})

	t.Run("removed file in listed folder revokes", func(t *testing.T) {
		for _, target := range []string{"a.go", "b.go"} {
			t.Run("remove-"+target, func(t *testing.T) {
				root := t.TempDir()
				ctx := t.Context()
				sub := filepath.Join(root, "sub")
				testutil.FailErr(t, "mkdir", os.MkdirAll(sub, 0o700))
				testutil.FailErr(t, "write a", os.WriteFile(filepath.Join(sub, "a.go"), []byte("package sub\n"), 0o600))
				testutil.FailErr(t, "write b", os.WriteFile(filepath.Join(sub, "b.go"), []byte("package sub\n"), 0o600))
				tc := testfixture.Context(root)
				tc.Identity.ProjectID = "p"
				v, _, _ := scopedSource(t, root, tc)
				defer v.Close()
				v.Catalog = sourcecatalog.New()
				baseCapture := v.Capture
				removed := false
				v.Capture = func(c context.Context, p string) (string, func(), error) {
					text, release, err := baseCapture(c, p)
					if err == nil && !removed && filepath.Base(p) == "a.go" {
						removed = true
						testutil.FailErr(t, "remove", os.Remove(filepath.Join(sub, target)))
						notifyWatcherChange(c, root, "sub/"+target)
					}
					return text, release, err
				}
				if _, err := v.Files(ctx); !errors.Is(err, graph.ErrRevoked) {
					t.Fatalf("Files() after removing %s = %v, want ErrRevoked", target, err)
				}
			})
		}
	})
}

func TestDatabaseInventoryFirstScanRevokesMidScanEditsWithoutManualReport(t *testing.T) {
	for _, watched := range []bool{false, true} {
		name := "unwatched"
		if watched {
			name = "watched"
		}
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			ctx := t.Context()
			fileA := filepath.Join(root, "a.go")
			fileB := filepath.Join(root, "b.go")
			testutil.FailErr(t, "write a", os.WriteFile(fileA, []byte("package p\nconst A = 1\n"), 0o600))
			testutil.FailErr(t, "write b", os.WriteFile(fileB, []byte("package p\nconst B = 1\n"), 0o600))
			if watched {
				repochangetest.Watch(t, root)
			}
			tc := testfixture.Context(root)
			tc.Identity.ProjectID = "p"
			v, _, _ := scopedSource(t, root, tc)
			defer v.Close()
			v.Catalog = sourcecatalog.New()
			startEpoch := repochange.CurrentEpoch(root)
			baseCapture := v.Capture
			edited := false
			v.Capture = func(c context.Context, p string) (string, func(), error) {
				text, release, err := baseCapture(c, p)
				if err == nil && !edited {
					edited = true
					testutil.FailErr(t, "edit a", os.WriteFile(fileA, []byte("package p\nconst A = 2\n"), 0o600))
					testutil.FailErr(t, "edit b", os.WriteFile(fileB, []byte("package p\nconst B = 2\n"), 0o600))
					if watched {
						testutil.WaitFor(t, "watcher observes mid-scan edits", func() bool {
							return repochange.CurrentEpoch(root) != startEpoch
						})
					}
				}
				return text, release, err
			}
			if _, err := v.Files(ctx); !errors.Is(err, graph.ErrRevoked) {
				t.Fatalf("Files() after editing two files mid-scan (%s) = %v, want ErrRevoked", name, err)
			}
			if !edited {
				t.Fatal("expected mid-scan edit hook to fire")
			}
			if !watched && repochange.CurrentEpoch(root) != startEpoch {
				t.Fatalf("unwatched epoch moved unexpectedly: %v -> %v", startEpoch, repochange.CurrentEpoch(root))
			}
		})
	}
}

func TestDatabaseInventoryContinuationVerifiesPriorReads(t *testing.T) {
	root := t.TempDir()
	ctx := t.Context()
	testutil.FailErr(t, "write a", os.WriteFile(filepath.Join(root, "a.go"), []byte("package p\n"), 0o600))
	testutil.FailErr(t, "write b", os.WriteFile(filepath.Join(root, "b.go"), []byte("package p\n"), 0o600))
	tc := testfixture.Context(root)
	tc.Identity.ProjectID = "p"
	v, _, _ := scopedSource(t, root, tc)
	defer v.Close()
	v.Catalog = sourcecatalog.New()

	got, err := v.FilesAt(ctx, "sub/missing.go")
	testutil.FailErr(t, "absent narrow path", err)
	if len(got) != 0 {
		t.Fatalf("expected absent path, got %+v", got)
	}
	notifyWatcherChange(ctx, root)
	got, err = v.FilesAt(ctx, "a.go")
	testutil.FailErr(t, "continuation after late notice", err)
	if len(got) != 1 || got[0].Path != "a.go" {
		t.Fatalf("FilesAt(a.go) = %+v", got)
	}
	testutil.FailErr(t, "mkdir sub", os.MkdirAll(filepath.Join(root, "sub"), 0o700))
	testutil.FailErr(t, "create missing", os.WriteFile(filepath.Join(root, "sub", "missing.go"), []byte("package sub\n"), 0o600))
	notifyWatcherChange(ctx, root, "sub/missing.go")
	if _, err := v.Files(ctx); !errors.Is(err, graph.ErrRevoked) {
		t.Fatalf("Files() after creating absent narrow path = %v, want ErrRevoked", err)
	}
}

func TestDatabaseInventoryConfirmReadVerifiesModuleManifests(t *testing.T) {
	t.Run("modified go.mod mid-scan revokes", func(t *testing.T) {
		root := t.TempDir()
		ctx := t.Context()
		goMod := filepath.Join(root, "go.mod")
		testutil.FailErr(t, "write go", os.WriteFile(filepath.Join(root, "a.go"), []byte("package p\n"), 0o600))
		testutil.FailErr(t, "write go.mod", os.WriteFile(goMod, []byte("module example.com/p\n\ngo 1.24\n"), 0o600))
		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"
		v, _, _ := scopedSource(t, root, tc)
		defer v.Close()
		v.Catalog = sourcecatalog.New()
		baseCapture := v.Capture
		changed := false
		v.Capture = func(c context.Context, p string) (string, func(), error) {
			text, release, err := baseCapture(c, p)
			if err == nil && !changed && filepath.Base(p) == "go.mod" {
				changed = true
				testutil.FailErr(t, "modify go.mod", os.WriteFile(goMod, []byte("module example.com/p\n\ngo 1.24\n\nrequire example.com/dep v1.0.0\n"), 0o600))
				notifyWatcherChange(c, root, "go.mod")
			}
			return text, release, err
		}
		if _, err := v.Files(ctx); !errors.Is(err, graph.ErrRevoked) {
			t.Fatalf("Files() after modifying go.mod = %v, want ErrRevoked", err)
		}
	})

	for _, manifest := range []struct {
		name    string
		content string
	}{
		{name: "go.mod", content: "module example.com/p\n\ngo 1.24\n"},
		{name: "go.work", content: "go 1.24\n\nuse .\n"},
	} {
		t.Run("new "+manifest.name+" mid-scan revokes", func(t *testing.T) {
			root := t.TempDir()
			ctx := t.Context()
			testutil.FailErr(t, "write go", os.WriteFile(filepath.Join(root, "a.go"), []byte("package p\n"), 0o600))
			tc := testfixture.Context(root)
			tc.Identity.ProjectID = "p"
			v, _, _ := scopedSource(t, root, tc)
			defer v.Close()
			v.Catalog = sourcecatalog.New()
			baseCapture := v.Capture
			created := false
			v.Capture = func(c context.Context, p string) (string, func(), error) {
				text, release, err := baseCapture(c, p)
				if err == nil && !created {
					created = true
					testutil.FailErr(t, "create "+manifest.name, os.WriteFile(filepath.Join(root, manifest.name), []byte(manifest.content), 0o600))
					notifyWatcherChange(c, root, manifest.name)
				}
				return text, release, err
			}
			if _, err := v.Files(ctx); !errors.Is(err, graph.ErrRevoked) {
				t.Fatalf("Files() after creating %s = %v, want ErrRevoked", manifest.name, err)
			}
		})
	}
}

func TestDatabaseInventoryPartialScanConfirmsReadFiles(t *testing.T) {
	t.Run("late notices with unreadable file keep partial result", func(t *testing.T) {
		root := t.TempDir()
		ctx := t.Context()
		testutil.FailErr(t, "write small", os.WriteFile(filepath.Join(root, "a.go"), []byte("package p\n"), 0o600))
		testutil.FailErr(t, "write unread", os.WriteFile(filepath.Join(root, "unread.go"), []byte("package p\n"), 0o600))
		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"
		v, _, _ := scopedSource(t, root, tc)
		defer v.Close()
		v.Catalog = sourcecatalog.New()
		baseCapture := v.Capture
		v.Capture = func(c context.Context, p string) (string, func(), error) {
			if filepath.Base(p) == "unread.go" {
				return "", nil, errors.New("simulated unreadable file")
			}
			for range 3 {
				notifyWatcherChange(c, root)
			}
			return baseCapture(c, p)
		}
		files, err := v.Files(ctx)
		if !errors.Is(err, graph.ErrInventoryPartial) {
			t.Fatalf("Files() = %v, want ErrInventoryPartial", err)
		}
		if len(files) != 1 || files[0].Path != "a.go" {
			t.Fatalf("files=%+v, want [a.go]", files)
		}
	})

	t.Run("modified read file in partial project revokes", func(t *testing.T) {
		root := t.TempDir()
		ctx := t.Context()
		target := filepath.Join(root, "a.go")
		testutil.FailErr(t, "write small", os.WriteFile(target, []byte("package p\n"), 0o600))
		testutil.FailErr(t, "write unread", os.WriteFile(filepath.Join(root, "unread.go"), []byte("package p\n"), 0o600))
		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"
		v, _, _ := scopedSource(t, root, tc)
		defer v.Close()
		v.Catalog = sourcecatalog.New()
		baseCapture := v.Capture
		changed := false
		v.Capture = func(c context.Context, p string) (string, func(), error) {
			if filepath.Base(p) == "unread.go" {
				return "", nil, errors.New("simulated unreadable file")
			}
			text, release, err := baseCapture(c, p)
			if err == nil && !changed {
				changed = true
				testutil.FailErr(t, "modify", os.WriteFile(target, []byte("package p // changed\n"), 0o600))
				notifyWatcherChange(c, root, "a.go")
			}
			return text, release, err
		}
		if _, err := v.Files(ctx); !errors.Is(err, graph.ErrRevoked) {
			t.Fatalf("Files() after modifying read file in partial project = %v, want ErrRevoked", err)
		}
	})

	t.Run("FilesAt unreadable file with late notice returns partial", func(t *testing.T) {
		root := t.TempDir()
		ctx := t.Context()
		testutil.FailErr(t, "write unread", os.WriteFile(filepath.Join(root, "unread.go"), []byte("package p\n"), 0o600))
		tc := testfixture.Context(root)
		tc.Identity.ProjectID = "p"
		v, _, _ := scopedSource(t, root, tc)
		defer v.Close()
		v.Catalog = sourcecatalog.New()
		baseCapture := v.Capture
		v.Capture = func(c context.Context, p string) (string, func(), error) {
			if filepath.Base(p) == "unread.go" {
				return "", nil, errors.New("simulated unreadable file")
			}
			return baseCapture(c, p)
		}
		baseFilter := v.Scope.Filter
		notified := false
		v.Scope.Filter = func(rel string, dir bool) bool {
			if !notified && rel == "unread.go" {
				notified = true
				notifyWatcherChange(ctx, root)
			}
			if baseFilter == nil {
				return true
			}
			return baseFilter(rel, dir)
		}
		files, err := v.FilesAt(ctx, "unread.go")
		if !errors.Is(err, graph.ErrInventoryPartial) {
			t.Fatalf("FilesAt(unread.go) = %v, want ErrInventoryPartial", err)
		}
		if len(files) != 0 || !notified {
			t.Fatalf("files=%+v notified=%v, want empty and notified", files, notified)
		}
	})
}

func TestDatabaseInventoryExpansionUsesOnlyEstablishedAbsence(t *testing.T) {
	const name = "pkg/a.go"
	for _, tc := range []struct {
		label    string
		create   bool
		selected string
		wantErr  error
	}{
		{"unreadable", false, name, graph.ErrInventoryPartial},
		{"absent", true, name, nil},
		{"leaf alias", false, "pkg/A.go", nil},
		{"ancestor alias", false, "Pkg/a.go", nil},
	} {
		t.Run(tc.label, func(t *testing.T) {
			root := t.TempDir()
			ctx := t.Context()
			testutil.FailErr(t, "create package", os.Mkdir(filepath.Join(root, "pkg"), 0o700))
			write := func() {
				t.Helper()
				testutil.FailErr(t, "write source", os.WriteFile(filepath.Join(root, name), []byte("package pkg\n"), 0o600))
			}
			if !tc.create {
				write()
			}
			toolCtx := testfixture.Context(root)
			toolCtx.Identity.ProjectID = "p"
			v, _, _ := scopedSource(t, root, toolCtx)
			capture := v.Capture
			v.Capture = func(context.Context, string) (string, func(), error) {
				return "", nil, os.ErrPermission
			}
			got, err := v.FilesAt(ctx, tc.selected)
			if !errors.Is(err, tc.wantErr) || len(got) != 0 {
				t.Fatalf("FilesAt(%q) = %v, %v, want no files and %v", tc.selected, got, err, tc.wantErr)
			}
			v.Capture = capture
			if tc.create {
				write()
			}
			notifyWatcherChange(ctx, root, name)
			files, err := v.Files(ctx)
			if tc.create {
				if !errors.Is(err, graph.ErrRevoked) {
					t.Fatalf("Files after creation = %v, %v, want revocation", files, err)
				}
				return
			}
			testutil.FailErr(t, "expand unchanged inventory", err)
			if len(files) != 1 || files[0].Path != name {
				t.Fatalf("expanded inventory = %v, want only %q", files, name)
			}
		})
	}
}
