package editordoc

import (
	"archive/zip"
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectsource"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestEditorRecoveryBackupLifecycle(t *testing.T) {
	ctx := t.Context()
	dir, root := t.TempDir(), t.TempDir()
	path := filepath.Join(dir, "store.db")
	database := testdbfixture.OpenPath(t, path)
	projectID, rootID := testdbseed.DefaultProjectID, uuid.NewString()
	testdbseed.InsertProjectRootWithID(t, database, projectID, rootID, root)
	p := &project.Project{ID: projectID, Roots: []project.Root{{ID: rootID, ProjectID: projectID, Path: root, IsPrimary: true}}}
	newService := func(database *db.Store) *Service {
		history := sourceledger.New(database, filepath.Join(dir, enginepaths.SourceContentDirName), sourceledger.Timing{})
		service := New(NewStore(database), history, history.History, fixedRoots{p: p}, documentcore.New)
		closeServiceAtCleanup(t, service)
		return service
	}
	service := newService(database)
	testutil.FailErr(t, "init migration", db.MigrateRecoveryStorage(ctx, database, "editor-v1", service.store.SealLegacyRecovery))
	const text = "Ordinary editor recovery document, spring edition."
	const capability = "Separate harmless settings fixture."
	_, err := credentialstore.LoadOrInit(t.Context(), credentialstore.Slot{Path: credentialstore.DefaultVaultPath(dir), Namespace: credentialstore.NamespaceManagedSecrets, Context: "fixture"}, "fixture", func(string) error { return nil }, func() (string, error) { return capability, nil }, nil)
	testutil.FailErr(t, "seed separate capability", err)
	file := filepath.Join(root, "example.txt")
	testutil.FailErr(t, "write working file", os.WriteFile(file, []byte(text), 0600))
	doc, err := service.Open(ctx, p, "example.txt", rootID, "", "", nil)
	testutil.FailErr(t, "open working file", err)
	if doc.Draft != text {
		t.Fatal("initial draft differs")
	}
	checkOwners := func(database *db.Store) {
		t.Helper()
		var columns [4][]byte
		err := database.QueryRowContext(ctx, "SELECT draft,base_content,published_checkpoint,checkpoint FROM editor_documents d JOIN editor_replica_heads h ON h.document_id=d.id WHERE d.id=?", doc.ID).Scan(&columns[0], &columns[1], &columns[2], &columns[3])
		testutil.FailErr(t, "read four initial editor owners", err)
		for i, value := range columns {
			if !bytes.HasPrefix(value, []byte(sealedEditor)) || bytes.Contains(value, []byte(text)) || bytes.Contains(value, []byte(capability)) {
				t.Fatalf("owner %d lacks expected protection", i)
			}
		}
	}
	checkOwners(database)
	archive := filepath.Join(t.TempDir(), "editor.zip")
	_, err = backup.Create(ctx, backup.CreateOpts{ConfigDir: dir, SQLDB: database, DBPath: path, AppVersion: "test", SchemaUserVersion: db.SchemaVersion}, archive)
	testutil.FailErr(t, "create backup", err)
	z, err := zip.OpenReader(archive)
	testutil.FailErr(t, "read backup", err)
	found := false
	for _, entry := range z.File {
		if entry.Name != "store.db" {
			continue
		}
		r, err := entry.Open()
		testutil.FailErr(t, "open archived database", err)
		body, err := io.ReadAll(r)
		testutil.FailErr(t, "read archived database", err)
		testutil.FailErr(t, "close database entry", r.Close())
		if bytes.Contains(body, []byte(text)) || bytes.Contains(body, []byte(capability)) {
			t.Fatal("archived database contains fixture bytes")
		}
		found = true
	}
	testutil.FailErr(t, "close archive", z.Close())
	if !found {
		t.Fatal("missing archived database")
	}
	_, err = database.ExecContext(ctx, "DELETE FROM projects WHERE id=?", projectID)
	testutil.FailErr(t, "remove project", err)
	if _, err = service.store.Get(ctx, doc.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removed document returned %v", err)
	}
	_, err = backup.Stage(ctx, backup.StageOpts{ConfigDir: dir, SQLDB: database, DBPath: path, ArchivePath: archive, SchemaVersion: db.SchemaVersion})
	testutil.FailErr(t, "stage restore", err)
	testutil.FailErr(t, "close original editor", service.Close(ctx))
	testutil.FailErr(t, "close pre-restore database", database.Close())
	testutil.FailErr(t, "apply restore", backup.ApplyPending(ctx, dir))
	restored := testdbfixture.OpenPath(t, path)
	checkOwners(restored)
	if _, err := NewStoreAt(restored, t.TempDir()).Get(ctx, doc.ID); !errors.Is(err, ErrRecoveryUnavailable) {
		t.Fatalf("foreign vault returned %v", err)
	}
	body, err := os.ReadFile(file)
	testutil.FailErr(t, "independent working file", err)
	if string(body) != text {
		t.Fatal("working file changed")
	}
	service = newService(restored)
	reopened, err := service.Open(ctx, p, "example.txt", rootID, "", "", nil)
	testutil.FailErr(t, "reopen restored document", err)
	if reopened.ID != doc.ID || reopened.Draft != text {
		t.Fatal("restored draft differs")
	}
	testutil.FailErr(t, "remove test working file", os.Remove(file))
	reopened, err = service.Open(ctx, p, "example.txt", rootID, "", "", nil)
	testutil.FailErr(t, "reopen absent source", err)
	if !reopened.Absent || reopened.Draft != text {
		t.Fatal("absent working file lost draft")
	}
}

func TestEditorRecoveryMigratesLegacyRows(t *testing.T) {
	ctx := t.Context()
	f := newExternalFixture(t, map[string]string{"example.txt": "Initial ordinary document."})
	d := f.open(t, "example.txt")
	database := f.store.db.(*db.Store)
	// Populate the released row representations without running an older executable.
	rawHead, err := f.store.replicaHead(ctx, d.ID)
	testutil.FailErr(t, "read fixture head", err)
	const legacy = "pw-editor-v1:ordinary legacy text with a marker-like prefix"
	_, err = database.ExecContext(ctx, "UPDATE editor_documents SET draft=?,base_content=? WHERE id=?", legacy, legacy, d.ID)
	testutil.FailErr(t, "seed legacy document", err)
	_, err = database.ExecContext(ctx, "UPDATE editor_replica_heads SET checkpoint=?,published_checkpoint=? WHERE document_id=?", rawHead.Checkpoint, rawHead.PublishedCheckpoint, d.ID)
	testutil.FailErr(t, "seed legacy checkpoints", err)
	for i := 0; i < 2; i++ {
		testutil.FailErr(t, "migrate legacy rows", db.MigrateRecoveryStorage(ctx, database, "editor-v1", f.store.SealLegacyRecovery))
		doc, err := f.store.Get(ctx, d.ID)
		testutil.FailErr(t, "recover migrated draft", err)
		if doc.Draft != legacy || doc.BaseContent != legacy {
			t.Fatal("migration changed draft or base")
		}
		head, err := f.store.replicaHead(ctx, d.ID)
		testutil.FailErr(t, "recover migrated replica", err)
		if !bytes.Equal(head.Checkpoint, rawHead.Checkpoint) || !bytes.Equal(head.PublishedCheckpoint, rawHead.PublishedCheckpoint) {
			t.Fatal("migration changed replica")
		}
	}
	for _, name := range []string{"store.db", "store.db-wal"} {
		raw, err := os.ReadFile(filepath.Join(database.DataDir(), name))
		if os.IsNotExist(err) && name == "store.db-wal" {
			continue
		}
		testutil.FailErr(t, "read migrated database", err)
		if bytes.Contains(raw, []byte(legacy)) {
			t.Fatalf("%s retained legacy fixture text", name)
		}
	}
}

func TestEditorRecoveryForeignVaultSettlesRenameMetadata(t *testing.T) {
	ctx := t.Context()
	f := newExternalFixture(t, map[string]string{"before.txt": "Ordinary working file."})
	doc := f.open(t, "before.txt")
	op := uuid.NewString()
	_, err := f.service.PrepareRetarget(ctx, f.project, projectsource.SourceRenamePlan{OperationID: op, RootID: f.rootID, From: "before.txt", To: "after.txt"})
	testutil.FailErr(t, "prepare rename", err)
	mutations := projectsource.NewSourceMutationService(f.store.db, nil)
	_, err = mutations.Rename(ctx, op, f.project, projectsource.SourceRenameRequest{RootID: f.rootID, From: "before.txt", To: "after.txt"})
	testutil.FailErr(t, "rename", err)
	store := NewStoreAt(f.store.db, t.TempDir())
	history := sourceledger.New(store.db, t.TempDir(), sourceledger.Timing{})
	service := New(store, history, history.History, fixedRoots{p: f.project}, documentcore.New)
	closeServiceAtCleanup(t, service)
	testutil.FailErr(t, "recover rename with foreign vault", service.Recover(ctx))
	if _, err = store.Get(ctx, doc.ID); !errors.Is(err, ErrRecoveryUnavailable) {
		t.Fatalf("foreign-vault read returned %v", err)
	}
	same, err := f.store.Get(ctx, doc.ID)
	testutil.FailErr(t, "read with original vault", err)
	if same.Path != "after.txt" || same.Draft != doc.Draft {
		t.Fatal("rename changed the recovered editor content or lost its metadata")
	}
	var pending int
	testutil.FailErr(t, "check pending retargets", store.db.QueryRowContext(ctx, "SELECT count(*) FROM editor_retargets").Scan(&pending))
	if pending != 0 {
		t.Fatal("completed rename still pending")
	}
}

func TestRecoveryFormatRescansMixedEditorRows(t *testing.T) {
	ctx := t.Context()
	f := newExternalFixture(t, map[string]string{"one.txt": "initial one", "two.txt": "initial two"})
	one, two := f.open(t, "one.txt"), f.open(t, "two.txt")
	database := f.store.db.(*db.Store)
	_, err := database.ExecContext(ctx, "INSERT INTO store_meta(key,value) VALUES('recovery-storage/editor-v1','complete')")
	testutil.FailErr(t, "seed pre-fence progress", err)
	const pending = "ordinary text from a prior editor"
	_, err = database.ExecContext(ctx, "UPDATE editor_documents SET draft=? WHERE id=?", pending, two.ID)
	testutil.FailErr(t, "seed mixed writer row", err)
	testutil.FailErr(t, "adopt RC recovery rows", db.MigrateRecoveryStorage(ctx, database, "editor-v1", f.store.SealLegacyRecovery))
	first, err := f.store.Get(ctx, one.ID)
	testutil.FailErr(t, "read preserved envelope", err)
	second, err := f.store.Get(ctx, two.ID)
	testutil.FailErr(t, "read sealed legacy draft", err)
	if first.Draft != one.Draft || second.BaseContent != two.BaseContent || second.Draft != pending {
		t.Fatal("mixed writer content changed")
	}
	var raw string
	testutil.FailErr(t, "inspect persisted mixed draft", database.QueryRowContext(ctx, "SELECT draft FROM editor_documents WHERE id=?", two.ID).Scan(&raw))
	if raw == pending {
		t.Fatal("legacy writer bypassed sealing")
	}
}

func TestRecoveryFormatProtectsUnconfirmedPriorEnvelope(t *testing.T) {
	ctx := t.Context()
	f := newExternalFixture(t, map[string]string{"example.txt": "fixture editor text"})
	doc := f.open(t, "example.txt")
	database := f.store.db.(*db.Store)
	_, err := database.ExecContext(ctx, "INSERT INTO store_meta(key,value) VALUES('recovery-storage/editor-v1','complete')")
	testutil.FailErr(t, "seed prior progress", err)
	var prior string
	testutil.FailErr(t, "read prior envelope", database.QueryRowContext(ctx, "SELECT draft FROM editor_documents WHERE id=?", doc.ID).Scan(&prior))
	foreign := NewStoreAt(database, t.TempDir())
	testutil.FailErr(t, "adopt mixed source without the original vault", db.MigrateRecoveryStorage(ctx, database, "editor-v1", foreign.SealLegacyRecovery))
	if _, err := foreign.Get(ctx, doc.ID); !errors.Is(err, ErrRecoveryUnavailable) {
		t.Fatalf("expected unavailable editor data, got %v", err)
	}
	var after string
	testutil.FailErr(t, "read protected outcome", database.QueryRowContext(ctx, "SELECT draft FROM editor_documents WHERE id=?", doc.ID).Scan(&after))
	if after == prior {
		t.Fatal("unverified prior bytes persisted without protection")
	}
}

func TestRetargetRecoveryPreservesRecordedNames(t *testing.T) {
	ctx := t.Context()
	f := newExternalFixture(t, map[string]string{"z": "other\n", " z": "moved\n"})
	moved := f.open(t, " z")
	other := f.open(t, "z")
	op := uuid.NewString()
	_, err := f.service.PrepareRetarget(ctx, f.project, projectsource.SourceRenamePlan{OperationID: op, RootID: f.rootID, From: " z", To: " "})
	testutil.FailErr(t, "prepare exact rename", err)
	mutations := projectsource.NewSourceMutationService(f.store.db, nil)
	_, err = mutations.Rename(ctx, op, f.project, projectsource.SourceRenameRequest{RootID: f.rootID, From: " z", To: " "})
	testutil.FailErr(t, "rename", err)
	testutil.FailErr(t, "resolve pending rename", f.service.ReconcilePendingRetargets(ctx))
	for id, want := range map[string]string{moved.ID: " ", other.ID: "z"} {
		got, err := f.store.Get(ctx, id)
		testutil.FailErr(t, "read recovered document", err)
		if got.Path != want {
			t.Fatalf("recovered path %q, want %q", got.Path, want)
		}
	}
}

func TestRenameKeepsDestinationDraft(t *testing.T) {
	for _, timing := range []string{"missing", "after"} {
		t.Run(timing, func(t *testing.T) {
			ctx := t.Context()
			f := newExternalFixture(t, map[string]string{"src": "before\n"})
			f.open(t, "src")
			edit := func() string {
				doc := f.open(t, "dest")
				_, err := f.service.ReplaceSnapshot(ctx, doc.ID, f.project.ID, SnapshotReplacement{
					DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: doc.Revision},
					Content:         "unique unsaved draft\n",
					EOL:             "lf",
				})
				testutil.FailErr(t, "edit destination", err)
				return doc.ID
			}
			var dest string
			if timing == "missing" {
				f.write(t, "dest", "old contents\n")
				dest = edit()
				testutil.FailErr(t, "remove old destination externally", os.Remove(filepath.Join(f.root, "dest")))
			}
			mutations := projectsource.NewSourceMutationService(f.store.db, nil)
			_, err := mutations.Rename(ctx, uuid.NewString(), f.project, projectsource.SourceRenameRequest{
				RootID: f.rootID, From: "src", To: "dest",
				Prepare: func(ctx context.Context, plan projectsource.SourceRenamePlan) error {
					_, err := f.service.PrepareRetarget(ctx, f.project, plan)
					return err
				},
			})
			testutil.FailErr(t, "rename", err)
			if timing == "after" {
				dest = edit()
			}
			testutil.FailErr(t, "recover rename", f.service.Recover(ctx))
			got, err := f.store.Get(ctx, dest)
			testutil.FailErr(t, "read destination after rename", err)
			if got.Draft != "unique unsaved draft\n" {
				t.Fatalf("lost draft: %q", got.Draft)
			}
		})
	}
}
