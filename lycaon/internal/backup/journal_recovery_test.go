package backup_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/backup"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestBackupRecoveryInputsRespectDestinationVault(t *testing.T) {
	ctx := t.Context()
	origin := t.TempDir()
	dbPath := filepath.Join(origin, "store.db")
	handle := testdbfixture.OpenPath(t, dbPath)
	testdbseed.InsertProjectRoot(t, handle, testdbseed.DefaultProjectID, t.TempDir())
	st := store.NewSQL(handle)
	st.SetDataDir(origin)
	session, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	const fixture = "archive-fixture-private-value"
	const ordinary = "public message"
	stop := store.SetMessageRedactor(func(_ context.Context, msg api.Message) (api.Message, bool) {
		if !strings.Contains(msg.Content, fixture) {
			return msg, false
		}
		msg.Content = strings.ReplaceAll(msg.Content, fixture, "[redacted]")
		return msg, true
	}, nil)
	t.Cleanup(stop)
	for id, text := range map[string]string{"private": fixture, "ordinary": ordinary} {
		raw, err := json.Marshal(promptinput.Input{TurnKind: turnkind.User, Text: text})
		testutil.FailErr(t, "encode fixture", err)
		_, _, err = st.Submissions.PutPromptSubmission(ctx, store.PromptSubmission{ID: id, InputJSON: string(raw), InputDigest: id, Origin: store.PromptSubmissionOriginUser, SubmittedBy: session.OwnerPersonID, ProjectID: session.ProjectID, SessionID: session.ID})
		testutil.FailErr(t, "persist fixture", err)
	}
	raw, _, err := createArchive(t, ctx, backup.CreateOpts{ConfigDir: origin, DBPath: dbPath, SQLDB: handle, SchemaUserVersion: db.SchemaVersion, AppVersion: "test"})
	testutil.FailErr(t, "create archive", err)
	for _, body := range zipNames(t, raw) {
		if bytes.Contains(body, []byte(fixture)) || bytes.Contains(body, []byte(ordinary)) {
			t.Fatal("plaintext recovery input in archive")
		}
	}
	testutil.FailErr(t, "close source", handle.Close())
	path := archivePath(t, raw)
	for _, destination := range []string{origin, t.TempDir()} {
		targetPath := filepath.Join(destination, "store.db")
		target := testdbfixture.OpenPath(t, targetPath)
		_, err := backup.Stage(ctx, backup.StageOpts{ConfigDir: destination, ArchivePath: path, SQLDB: target, SchemaVersion: db.SchemaVersion})
		testutil.FailErr(t, "stage destination", err)
		testutil.FailErr(t, "close before applying", target.Close())
		testutil.FailErr(t, "apply restore", backup.ApplyPending(ctx, destination))
		restoredDB := testdbfixture.OpenPath(t, targetPath)
		restored := store.NewSQL(restoredDB)
		restored.SetDataDir(destination)
		for _, id := range []string{"ordinary", "private"} {
			row, err := restored.Submissions.GetPromptSubmission(ctx, id)
			testutil.FailErr(t, "get restored receipt", err)
			var in promptinput.Input
			err = in.ReadJournal(row.InputJSON)
			if destination != origin {
				if !errors.Is(err, store.ErrRecoveryInputUnavailable) {
					t.Fatalf("%s input on a new device should require re-entry, got %v", id, err)
				}
				continue
			}
			testutil.FailErr(t, "decode restored input", err)
			want := ordinary
			if id == "private" {
				want = fixture
			}
			if in.Text != want {
				t.Fatal("restored input changed")
			}
		}
	}
}
