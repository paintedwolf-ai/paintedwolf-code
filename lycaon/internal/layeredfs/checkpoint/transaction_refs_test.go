package checkpoint

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
)

func TestTransactionRefUndoPreservesExternalRefs(t *testing.T) {
	for _, state := range []string{"new", "preexisting", "diverged"} {
		t.Run(state, func(t *testing.T) {
			primary := t.TempDir()
			testutil.FailErr(t, "target repository", os.MkdirAll(filepath.Join(primary, ".git/objects"), 0750))
			store, err := NewStore(t.TempDir())
			testutil.FailErr(t, "store", err)
			oid, err := gittest.WriteLooseObject(CheckpointGitObjectsDir(store.RootDir(), "checkpoint", ""), "blob", []byte("checkpoint object"))
			testutil.FailErr(t, "retained object", err)
			core, err := layeredfs.New(layeredfs.Config{ViewID: "refs", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}}})
			testutil.FailErr(t, "view", err)
			defer func() { _ = core.ReleaseView() }()
			publisher, err := NewPublisher(PublisherConfig{Core: core, Store: store, WorkerID: "worker", TaskID: "task", ProjectID: "project"})
			testutil.FailErr(t, "publisher", err)
			snapshot := PrivateGitSnapshot{Refs: map[string]string{"refs/heads/feature": oid}}
			_, err = publisher.Publish(t.Context(), PublishRequest{CheckpointID: "checkpoint", Trigger: TriggerWorkerCompletion, PrivateGit: snapshot})
			testutil.FailErr(t, "publish", err)
			roots := map[string]string{"primary": primary}
			if state == "preexisting" {
				_, err := ImportAndValidateCheckpointGitRefs(t.Context(), GitObjectSources{StoreDir: store.RootDir()}, "checkpoint", "worker", snapshot, roots, "primary")
				testutil.FailErr(t, "existing refs", err)
			}
			promoter, err := NewPromoter(PromoterConfig{Store: store, TargetRoots: roots, PrimaryRoot: "primary"})
			testutil.FailErr(t, "promoter", err)
			preview, err := promoter.Preview(t.Context(), PreviewRequest{CheckpointID: "checkpoint"})
			testutil.FailErr(t, "preview", err)
			dir := filepath.Join(t.TempDir(), "tx")
			txn, err := BeginTransaction(TransactionConfig{Dir: dir, ID: "refs"})
			testutil.FailErr(t, "begin", err)
			_, err = txn.ApplyCheckpoint(t.Context(), promoter, ApplyRequest{Preview: preview, ImportGitRefs: true})
			testutil.FailErr(t, "host apply", err)
			workerRef := "refs/lycaon/workers/worker/heads/feature"
			checkpointRef := "refs/lycaon/checkpoints/checkpoint/heads/feature"
			externalOID := ""
			if state == "diverged" {
				externalOID, err = gittest.WriteLooseObject(filepath.Join(primary, ".git/objects"), "blob", []byte("external object"))
				testutil.FailErr(t, "external object", err)
				testutil.FailErr(t, "external ref change", os.WriteFile(filepath.Join(primary, ".git", workerRef), []byte(externalOID+"\n"), 0600))
			}
			_, err = RecoverTransaction(t.Context(), TransactionConfig{Dir: dir})
			if state == "diverged" {
				if !errors.Is(err, ErrCheckpointRefConflict) {
					t.Fatalf("diverged ref recovery=%v", err)
				}
			} else {
				testutil.FailErr(t, "rollback refs", err)
			}
			for _, ref := range []string{workerRef, checkpointRef} {
				body, err := os.ReadFile(filepath.Join(primary, ".git", ref))
				if state == "new" {
					if !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("new ref retained %s: %v", ref, err)
					}
					continue
				}
				testutil.FailErr(t, "read preserved ref", err)
				want := oid
				if state == "diverged" && ref == workerRef {
					want = externalOID
				}
				if strings.TrimSpace(string(body)) != want {
					t.Fatalf("ref %s=%q want %s", ref, body, want)
				}
			}
		})
	}
}

// A non-primary root's refs import into that root's own repository and roll back from it.
func TestTransactionImportsAndRestoresRefsPerRoot(t *testing.T) {
	parent := t.TempDir()
	neighbor := filepath.Join(parent, "repo")
	testutil.FailErr(t, "neighbor", os.MkdirAll(filepath.Join(neighbor, ".git/objects"), 0o755))
	roots := map[string]string{"primary": t.TempDir(), "second": neighbor + " ", "plain": t.TempDir()}
	for _, id := range []string{"primary", "second"} {
		testutil.FailErr(t, "objects", os.MkdirAll(filepath.Join(roots[id], ".git/objects"), 0o755))
	}
	store, err := NewStore(t.TempDir())
	testutil.FailErr(t, "store", err)
	secondOID, err := gittest.WriteLooseObject(CheckpointGitObjectsDir(store.RootDir(), "checkpoint", "second"), "blob", []byte("second root object"))
	testutil.FailErr(t, "second object", err)
	plainOID, err := gittest.WriteLooseObject(CheckpointGitObjectsDir(store.RootDir(), "checkpoint", "plain"), "blob", []byte("no repository here"))
	testutil.FailErr(t, "plain object", err)
	core, err := layeredfs.New(layeredfs.Config{ViewID: "refs", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: roots["primary"], IsPrimary: true}}})
	testutil.FailErr(t, "view", err)
	defer func() { _ = core.ReleaseView() }()
	publisher, err := NewPublisher(PublisherConfig{Core: core, Store: store, WorkerID: "worker", TaskID: "task", ProjectID: "project"})
	testutil.FailErr(t, "publisher", err)
	snapshot := PrivateGitSnapshot{Roots: map[string]RootGitRefs{
		"second": {HeadRef: "refs/heads/feature", Refs: map[string]string{"refs/heads/feature": secondOID}},
		"unused": {HeadRef: "refs/heads/initial"},
		"plain":  {Refs: map[string]string{"refs/heads/feature": plainOID}},
	}}
	_, err = publisher.Publish(t.Context(), PublishRequest{CheckpointID: "checkpoint", Trigger: TriggerWorkerCompletion, PrivateGit: snapshot})
	testutil.FailErr(t, "publish", err)
	promoter, err := NewPromoter(PromoterConfig{Store: store, TargetRoots: roots, PrimaryRoot: "primary"})
	testutil.FailErr(t, "promoter", err)
	preview, err := promoter.Preview(t.Context(), PreviewRequest{CheckpointID: "checkpoint"})
	testutil.FailErr(t, "preview", err)
	dir := filepath.Join(t.TempDir(), "tx")
	txn, err := BeginTransaction(TransactionConfig{Dir: dir, ID: "refs"})
	testutil.FailErr(t, "begin", err)
	rec, err := txn.ApplyCheckpoint(t.Context(), promoter, ApplyRequest{Preview: preview, ImportGitRefs: true})
	testutil.FailErr(t, "apply", err)
	ref := filepath.Join(roots["second"], ".git/refs/lycaon/workers/worker/heads/feature")
	body, err := os.ReadFile(ref)
	testutil.FailErr(t, "read imported ref", err)
	if strings.TrimSpace(string(body)) != secondOID {
		t.Fatalf("second root ref = %q", body)
	}
	if _, err := os.Lstat(filepath.Join(neighbor, ".git/refs/lycaon")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ref reached a neighboring repository: %v", err)
	}
	if rec.TargetRoots["second"] != roots["second"] {
		t.Fatalf("recorded target = %q, want %q", rec.TargetRoots["second"], roots["second"])
	}
	if rec.ImportedRefs["second:refs/lycaon/workers/worker/heads/feature"] != secondOID {
		t.Fatalf("imported refs = %v", rec.ImportedRefs)
	}
	if _, err := os.Lstat(filepath.Join(roots["primary"], ".git/refs/lycaon")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("a non-primary ref reached the primary root: %v", err)
	}
	if _, err := RecoverTransaction(t.Context(), TransactionConfig{Dir: dir}); err != nil {
		t.Fatalf("recover: %v", err)
	}
	if _, err := os.Lstat(ref); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("rollback kept the second root's ref: %v", err)
	}
}

func TestMissingRefTargetLeavesOtherRepositoriesUntouched(t *testing.T) {
	primary := t.TempDir()
	testutil.FailErr(t, "objects", os.MkdirAll(filepath.Join(primary, ".git/objects"), 0o755))
	store, err := NewStore(t.TempDir())
	testutil.FailErr(t, "store", err)
	oid, err := gittest.WriteLooseObject(CheckpointGitObjectsDir(store.RootDir(), "checkpoint", ""), "blob", []byte("primary object"))
	testutil.FailErr(t, "retained object", err)
	snapshot := PrivateGitSnapshot{
		Refs: map[string]string{"refs/heads/feature": oid},
		Roots: map[string]RootGitRefs{
			"second": {Refs: map[string]string{"refs/heads/feature": oid}},
		},
	}
	roots := map[string]string{"primary": primary, "second": filepath.Join(t.TempDir(), "missing")}
	_, err = ImportAndValidateCheckpointGitRefs(t.Context(), GitObjectSources{StoreDir: store.RootDir()}, "checkpoint", "worker", snapshot, roots, "primary")
	if !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected a missing target, got %v", err)
	}
	if _, err := os.Lstat(filepath.Join(primary, ".git/refs/lycaon")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("import reached the primary repository: %v", err)
	}
}

func TestSecondaryRootRefImportDistinguishesMissingFolderFromNonGitDir(t *testing.T) {
	t.Run("missing_second_folder_fails_apply", func(t *testing.T) {
		primary := t.TempDir()
		missingSecond := filepath.Join(t.TempDir(), "missing-second")
		roots := map[string]string{"primary": primary, "second": missingSecond}
		store, err := NewStore(filepath.Join(t.TempDir(), "store"))
		testutil.FailErr(t, "store", err)
		secondOID, err := gittest.WriteLooseObject(CheckpointGitObjectsDir(store.RootDir(), "checkpoint", "second"), "blob", []byte("second root object"))
		testutil.FailErr(t, "second object", err)
		core, err := layeredfs.New(layeredfs.Config{ViewID: "refs-missing", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}}})
		testutil.FailErr(t, "view", err)
		defer func() { _ = core.ReleaseView() }()
		publisher, err := NewPublisher(PublisherConfig{Core: core, Store: store, WorkerID: "worker", TaskID: "task", ProjectID: "project"})
		testutil.FailErr(t, "publisher", err)
		snapshot := PrivateGitSnapshot{Roots: map[string]RootGitRefs{
			"second": {HeadRef: "refs/heads/feature", Refs: map[string]string{"refs/heads/feature": secondOID}},
		}}
		_, err = publisher.Publish(t.Context(), PublishRequest{CheckpointID: "checkpoint", Trigger: TriggerWorkerCompletion, PrivateGit: snapshot})
		testutil.FailErr(t, "publish", err)
		promoter, err := NewPromoter(PromoterConfig{Store: store, TargetRoots: roots, PrimaryRoot: "primary"})
		testutil.FailErr(t, "promoter", err)
		preview, err := promoter.Preview(t.Context(), PreviewRequest{CheckpointID: "checkpoint"})
		testutil.FailErr(t, "preview", err)
		txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "refs-missing"})
		testutil.FailErr(t, "begin", err)
		if _, err := txn.ApplyCheckpoint(t.Context(), promoter, ApplyRequest{Preview: preview, ImportGitRefs: true}); err == nil {
			t.Fatal("ApplyCheckpoint succeeded when a second root receiving Git refs was missing")
		}
	})

	t.Run("existing_non_git_folder_reports_refs_skipped", func(t *testing.T) {
		primary := t.TempDir()
		plain := t.TempDir()
		roots := map[string]string{"primary": primary, "plain": plain}
		store, err := NewStore(filepath.Join(t.TempDir(), "store"))
		testutil.FailErr(t, "store", err)
		plainOID, err := gittest.WriteLooseObject(CheckpointGitObjectsDir(store.RootDir(), "checkpoint", "plain"), "blob", []byte("no repository here"))
		testutil.FailErr(t, "plain object", err)
		core, err := layeredfs.New(layeredfs.Config{ViewID: "refs-plain", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{{ID: "primary", Label: "primary", TrunkPath: primary, IsPrimary: true}}})
		testutil.FailErr(t, "view", err)
		defer func() { _ = core.ReleaseView() }()
		publisher, err := NewPublisher(PublisherConfig{Core: core, Store: store, WorkerID: "worker", TaskID: "task", ProjectID: "project"})
		testutil.FailErr(t, "publisher", err)
		snapshot := PrivateGitSnapshot{Roots: map[string]RootGitRefs{
			"plain": {Refs: map[string]string{"refs/heads/feature": plainOID}},
		}}
		_, err = publisher.Publish(t.Context(), PublishRequest{CheckpointID: "checkpoint", Trigger: TriggerWorkerCompletion, PrivateGit: snapshot})
		testutil.FailErr(t, "publish", err)
		promoter, err := NewPromoter(PromoterConfig{Store: store, TargetRoots: roots, PrimaryRoot: "primary"})
		testutil.FailErr(t, "promoter", err)
		preview, err := promoter.Preview(t.Context(), PreviewRequest{CheckpointID: "checkpoint"})
		testutil.FailErr(t, "preview", err)
		txn, err := BeginTransaction(TransactionConfig{Dir: filepath.Join(t.TempDir(), "tx"), ID: "refs-plain"})
		testutil.FailErr(t, "begin", err)
		rec, err := txn.ApplyCheckpoint(t.Context(), promoter, ApplyRequest{Preview: preview, ImportGitRefs: true})
		testutil.FailErr(t, "apply", err)
		if rec.RefImportStatus != EffectSkipped || len(rec.ImportedRefs) != 0 {
			t.Fatalf("RefImportStatus = %q, ImportedRefs = %v, want skipped and empty", rec.RefImportStatus, rec.ImportedRefs)
		}
	})
}
func TestNextLandingAdvancesOnlyRecordedWorkerRefs(t *testing.T) {
	for _, end := range []string{"commit", "restart", "external", "removed"} {
		t.Run(end, func(t *testing.T) {
			roots := map[string]string{"main": t.TempDir(), "other": t.TempDir()}
			for _, dir := range roots {
				testutil.FailErr(t, "repository", os.MkdirAll(filepath.Join(dir, ".git/objects"), 0750))
			}
			store, err := NewStore(t.TempDir())
			testutil.FailErr(t, "store", err)
			core, err := layeredfs.New(layeredfs.Config{ViewID: "refs", BackingDir: t.TempDir(), Roots: []layeredfs.RootSpec{
				{ID: "main", Label: "main", TrunkPath: roots["main"], IsPrimary: true},
				{ID: "other", Label: "other", TrunkPath: roots["other"]},
			}})
			testutil.FailErr(t, "view", err)
			defer func() { _ = core.ReleaseView() }()
			promoter, err := NewPromoter(PromoterConfig{Store: store, TargetRoots: roots, PrimaryRoot: "main"})
			testutil.FailErr(t, "promoter", err)
			const workerRef = "refs/lycaon/workers/worker/heads/feature"
			const source = "refs/heads/feature"
			tips := make(map[string]string)
			for _, id := range []string{"first", "second"} {
				var parents []string
				if id == "second" {
					parents = []string{"first"}
				}
				publisher, err := NewPublisher(PublisherConfig{
					Core: core, Store: store, WorkerID: "worker", TaskID: id, ProjectID: "project", ParentCheckpoints: parents,
				})
				testutil.FailErr(t, "publisher", err)
				object := func(root string) string {
					oid, err := gittest.WriteLooseObject(CheckpointGitObjectsDir(store.RootDir(), id, root), "blob", []byte(id+root))
					testutil.FailErr(t, "object", err)
					return oid
				}
				next := map[string]string{"main": object(""), "other": object("other")}
				_, err = publisher.Publish(t.Context(), PublishRequest{CheckpointID: id, Trigger: TriggerWorkerCompletion, PrivateGit: PrivateGitSnapshot{
					Refs:  map[string]string{source: next["main"]},
					Roots: map[string]RootGitRefs{"other": {Refs: map[string]string{source: next["other"]}}},
				}})
				testutil.FailErr(t, "publish", err)
				preview, err := promoter.Preview(t.Context(), PreviewRequest{CheckpointID: id})
				testutil.FailErr(t, "preview", err)
				dir := filepath.Join(t.TempDir(), "tx")
				txn, err := BeginTransaction(TransactionConfig{Dir: dir, ID: id})
				testutil.FailErr(t, "begin", err)
				if id == "second" && end == "external" {
					tips["other"], err = gittest.WriteLooseObject(filepath.Join(roots["other"], ".git/objects"), "blob", []byte("external"))
					testutil.FailErr(t, "outside object", err)
					testutil.FailErr(t, "outside change", os.WriteFile(filepath.Join(roots["other"], ".git", workerRef), []byte(tips["other"]+"\n"), 0600))
				}
				if id == "second" && end == "removed" {
					testutil.FailErr(t, "remove landed ref", os.Remove(filepath.Join(roots["other"], ".git", workerRef)))
					delete(tips, "other")
				}
				_, err = txn.ApplyCheckpoint(t.Context(), promoter, ApplyRequest{Preview: preview, ImportGitRefs: true})
				switch {
				case id == "second" && (end == "external" || end == "removed"):
					if !errors.Is(err, ErrCheckpointRefConflict) {
						t.Fatalf("outside change: %v", err)
					}
				case id == "second" && end == "restart":
					testutil.FailErr(t, "advance", err)
					bad := txn.journal
					bad.Refs = append([]refUndo(nil), bad.Refs...)
					bad.Refs[0].Before = tips["other"]
					if !errors.Is(validateJournalRefs(bad), ErrInvalidManifest) {
						t.Fatal("accepted the previous tip of a different root")
					}
					bad.Refs[0].Before = ""
					if !errors.Is(validateJournalRefs(bad), ErrInvalidManifest) {
						t.Fatal("accepted creation over a previously landed ref")
					}
					_, err = RecoverTransaction(t.Context(), TransactionConfig{Dir: dir})
					testutil.FailErr(t, "recover", err)
				default:
					testutil.FailErr(t, "apply", err)
					testutil.FailErr(t, "commit", txn.Commit())
					tips = next
				}
				for root, path := range roots {
					got, err := os.ReadFile(filepath.Join(path, ".git", workerRef))
					if tips[root] == "" && errors.Is(err, os.ErrNotExist) {
						err = nil
					}
					testutil.FailErr(t, "worker ref", err)
					if strings.TrimSpace(string(got)) != tips[root] {
						t.Fatalf("%s after %s = %q, want %s", root, id, got, tips[root])
					}
					if id == "second" && end != "commit" {
						if _, err := os.Stat(filepath.Join(path, ".git/refs/lycaon/checkpoints/second/heads/feature")); !errors.Is(err, os.ErrNotExist) {
							t.Fatalf("second checkpoint ref in %s: %v", root, err)
						}
					}
				}
			}
		})
	}
}
