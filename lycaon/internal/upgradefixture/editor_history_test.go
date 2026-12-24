package upgradefixture

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/people/peoplestore"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRetainedEditorHistoryWithAndWithoutItsRecoveryCredential(t *testing.T) {
	ctx := t.Context()
	dataDir, root := t.TempDir(), t.TempDir()
	database := testdbfixture.OpenPath(t, filepath.Join(dataDir, "store.db"))
	projectID, rootID := testdbseed.DefaultProjectID, uuid.NewString()
	testdbseed.InsertProjectRootWithID(t, database, projectID, rootID, root)
	projects := project.NewSQLRegistry(database)
	p, err := projects.Get(ctx, projectID)
	testutil.FailErr(t, "load editor project", err)
	store := editordoc.NewStoreAt(database, dataDir)
	testutil.FailErr(t, "initialize editor recovery", db.MigrateRecoveryStorage(ctx, database, "editor-v1", store.SealLegacyRecovery))
	ledger := sourceledger.New(database, filepath.Join(dataDir, "source"), sourceledger.Timing{})
	service := editordoc.New(store, ledger, ledger.History, projects, documentcore.New)
	t.Cleanup(func() { testutil.FailErr(t, "close editor service", service.Close(context.WithoutCancel(ctx))) })

	const path = "note.txt"
	const saved = "Saved text.\n"
	const accepted = "Accepted draft.\n"
	testutil.FailErr(t, "write editor fixture", os.WriteFile(filepath.Join(root, path), []byte(saved), 0o600))
	document, err := service.Open(ctx, p, path, rootID, "", "", nil)
	testutil.FailErr(t, "open editor fixture", err)
	client := "fixture-client"
	document, err = service.ReplaceSnapshot(ctx, document.ID, projectID, editordoc.SnapshotReplacement{
		DocumentCommand: editordoc.DocumentCommand{ClientID: client, OperationID: uuid.NewString(), ExpectedRevision: document.Revision},
		Content:         accepted, EOL: "lf",
	})
	testutil.FailErr(t, "accept editor draft", err)
	owner, err := peoplestore.New(database).HostOwner(ctx)
	testutil.FailErr(t, "load the editor fixture author", err)
	mutation := editordoc.Mutation{
		ID: uuid.NewString(), DocumentID: document.ID, ProjectID: projectID, FileID: document.FileID, RootID: rootID, Path: path,
		InputDigest: digest([]byte("save request")), ExpectedSHA256: digest([]byte(saved)), AfterSHA256: digest([]byte(accepted)),
		Encoding: "utf-8", Content: accepted, BeforeBytes: []byte(saved), AfterBytes: []byte(accepted),
		Status: "complete", CreatedAt: document.CreatedAt, UpdatedAt: document.UpdatedAt,
		DraftRevision: document.Revision, EOL: "lf", Origin: api.SourceChangeOriginUser, ClientID: client, PersonID: owner.ID,
	}
	testutil.FailErr(t, "write retained save fixture", store.InsertMutation(ctx, &mutation))

	head, updates, err := store.RecoveryReplica(ctx, document.ID)
	testutil.FailErr(t, "load accepted replica", err)
	engine, err := documentcore.New(ctx)
	testutil.FailErr(t, "open local codec", err)
	t.Cleanup(func() { testutil.FailErr(t, "close local codec", engine.Close(context.WithoutCancel(ctx))) })
	_, err = engine.Call(ctx, documentcore.Request{Action: "open", Handle: 1, Client: 7, Update: head.Checkpoint})
	testutil.FailErr(t, "open accepted local replica", err)
	for _, update := range updates {
		_, err = engine.Call(ctx, documentcore.Request{Action: "apply", Handle: 1, Update: update})
		testutil.FailErr(t, "apply accepted edits to local replica", err)
	}
	local, err := engine.Call(ctx, documentcore.Request{
		Action: "edit", Handle: 1, Edits: []documentcore.Edit{{Index: uint32(len(accepted)), Insert: "Local pending update.\n"}}, Checkpoint: true,
	})
	testutil.FailErr(t, "make pending local edit", err)
	pendingID := uuid.NewString()
	log, outboxPath := writeEditorEvidenceOutbox(t, dataDir,
		outboxRecord{Kind: "checkpoint", State: local.Checkpoint},
		outboxRecord{Kind: "update", OperationID: pendingID, Update: local.Update},
	)
	evidence := EditorEvidence{
		DocumentID: document.ID, ClientID: client, Epoch: head.Epoch,
		AcceptedText: accepted, SavedText: saved, LocalText: local.Text,
		SaveOperationID: mutation.ID, SaveRevision: mutation.DraftRevision,
		PendingOperationID: pendingID, OutboxPath: outboxPath, OutboxSHA256: digest(log),
	}
	testutil.FailErr(t, "verify editor rows with original credential", verifyEditorRows(ctx, database, store, projectID, evidence))
	testutil.FailErr(t, "verify replica and pending update", verifyEditorCore(ctx, store, dataDir, evidence))

	evidence.CredentialFreeRestore = true
	unbound := editordoc.NewStoreAt(database, t.TempDir())
	testutil.FailErr(t, "verify metadata with no recovery credential", verifyEditorRows(ctx, database, unbound, projectID, evidence))
	testutil.FailErr(t, "verify preserved local checkpoint without host credential", verifyEditorCore(ctx, unbound, dataDir, evidence))
	if err := verifyEditorRows(ctx, database, store, projectID, evidence); err == nil {
		t.Fatal("credential-free verification accepted a decryptable draft")
	}
	if err := verifyEditorRows(ctx, database, unbound, uuid.NewString(), evidence); err == nil {
		t.Fatal("credential-free verification accepted a different project")
	}
	evidence.SaveRevision++
	if err := verifyEditorRows(ctx, database, unbound, projectID, evidence); err == nil {
		t.Fatal("credential-free verification accepted a different save revision")
	}
}

func writeEditorEvidenceOutbox(t *testing.T, dataDir string, records ...outboxRecord) ([]byte, string) {
	t.Helper()
	dir := filepath.Join(dataDir, "outbox")
	testutil.FailErr(t, "create outbox fixture", os.Mkdir(dir, 0o700))
	type frame struct {
		Offset int `json:"offset"`
		Length int `json:"length"`
	}
	var data []byte
	var frames []frame
	for _, record := range records {
		payload, err := json.Marshal(record)
		testutil.FailErr(t, "encode outbox record", err)
		frames = append(frames, frame{Offset: len(data), Length: len(payload)})
		data = append(data, payload...)
	}
	header, err := json.Marshal(struct {
		LogBytes int     `json:"logBytes"`
		Frames   []frame `json:"frames"`
	}{len(data), frames})
	testutil.FailErr(t, "encode outbox index", err)
	path := filepath.Join("outbox", "records.log")
	testutil.FailErr(t, "write outbox records", os.WriteFile(filepath.Join(dataDir, path), data, 0o600))
	testutil.FailErr(t, "write outbox index", os.WriteFile(filepath.Join(dir, "header.json"), header, 0o600))
	return data, path
}
