package store

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// custodyRootsFixture is a session in the folder app of a project that also has
// the folder vendor.
func custodyRootsFixture(t *testing.T) (sessions *Repositories, sess *api.Session, session, other, otherID string) {
	t.Helper()
	base := t.TempDir()
	session = filepath.Join(base, "app")
	other = filepath.Join(base, "vendor")
	for _, dir := range []string{session, other} {
		testutil.FailErr(t, "mkdir root", os.MkdirAll(dir, 0o755))
	}
	database := testdbfixture.OpenPath(t, filepath.Join(base, "custody-roots.db"))
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, session)
	otherID = testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "vendor", other)
	sessions = NewSQL(database)
	sessions.SetDataDir(base)
	sess, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	return sessions, sess, session, other, otherID
}

// The origins of one command stay apart by folder, and one outside every
// folder of the project is found again too.
func TestEveryOriginOfACommandIsFoundAgain(t *testing.T) {
	sessions, sess, session, other, _ := custodyRootsFixture(t)
	elsewhere := filepath.Join(filepath.Dir(other), "elsewhere", "payload.tar")
	paths := []string{"payload.tar", "@vendor/payload.tar", elsewhere}
	const url = "https://downloads.example/payload.tar"
	for _, urls := range [][]string{{url}, {}} {
		var origins []evidence.FileOrigin
		for _, path := range paths {
			origins = append(origins, evidence.FileOrigin{Path: path, URLs: urls})
		}
		_, err := sessions.Evidence.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{SessionID: sess.ID, ProjectDir: session}, evidence.ProgramHTTPProvenance{ProgramID: "program:custody", Origins: origins})
		testutil.FailErr(t, "record the origins", err)
		for _, path := range paths {
			got, err := externalCustody(t.Context(), sessions, sess.ID, session, path)
			testutil.FailErr(t, "look up "+path, err)
			if !slices.Equal(got, urls) {
				t.Errorf("origin of %s = %q, want %q", path, got, urls)
			}
		}
	}
}

// Command custody written into a folder other than the session folder keeps
// that folder's identity, so every spelling of the path finds the custody.
func TestProgramCustodyKeepsRootIdentityOutsideSessionFolder(t *testing.T) {
	sessions, sess, session, other, otherID := custodyRootsFixture(t)

	const url = "https://downloads.example/payload.tar"
	handle, err := sessions.Evidence.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{SessionID: sess.ID, ProjectDir: session}, evidence.ProgramHTTPProvenance{
		ProgramID: "program:custody",
		Origins:   []evidence.FileOrigin{{Path: "@vendor/payload.tar", URLs: []string{url}}},
	})
	testutil.FailErr(t, "commit program custody", err)

	ledger, err := sessions.Evidence.LoadLedger(t.Context(), sess.ID)
	testutil.FailErr(t, "load ledger", err)
	rec, ok := evidence.ResolveHandle(ledger, handle)
	if !ok {
		t.Fatal("program custody record missing")
	}
	if rec.RootID != otherID || rec.Path != "payload.tar" {
		t.Fatalf("custody identity = root %q path %q, want root %q path payload.tar", rec.RootID, rec.Path, otherID)
	}

	for _, spelling := range []string{"@vendor/payload.tar", filepath.Join(other, "payload.tar")} {
		urls, err := sessions.Evidence.ExternalCustodyForPaths(t.Context(), sess.ID, session, []string{spelling})
		testutil.FailErr(t, "custody lookup", err)
		if len(urls.URLs) != 1 || urls.URLs[0] != url {
			t.Fatalf("custody for %q = %v, want [%s]", spelling, urls.URLs, url)
		}
	}
	// The same relative path in the session folder is a different file.
	for _, spelling := range []string{"payload.tar", filepath.Join(session, "payload.tar")} {
		urls, err := sessions.Evidence.ExternalCustodyForPaths(t.Context(), sess.ID, session, []string{spelling})
		testutil.FailErr(t, "session-folder custody lookup", err)
		if len(urls.URLs) != 0 {
			t.Fatalf("custody for %q = %v, want none", spelling, urls.URLs)
		}
	}

	// Reading each file into model context carries custody only from its own folder.
	read := func(token string) evidence.Record {
		t.Helper()
		body := `{"path":"` + token + `","content":"1|bytes\n","offset":1,"end_line":1}`
		h, _, err := sessions.Evidence.CommitEvidenceToolOutput(t.Context(), sess.ID, session, "read", map[string]any{"path": token}, evidence.ToolOutput{Body: body}, "", nil)
		testutil.FailErr(t, "read "+token, err)
		ledger, err := sessions.Evidence.LoadLedger(t.Context(), sess.ID)
		testutil.FailErr(t, "load ledger after read", err)
		rec, ok := evidence.ResolveHandle(ledger, h)
		if !ok {
			t.Fatalf("read record for %q missing", token)
		}
		return rec
	}
	if rec := read("payload.tar"); rec.UntrustedContent {
		t.Fatal("reading the session folder's payload.tar must not inherit another folder's custody")
	}
	if rec := read("@vendor/payload.tar"); !rec.UntrustedContent {
		t.Fatal("reading @vendor/payload.tar must carry its download custody")
	}
}

type originsWithoutWriter struct{ db.ReadHandle }

func (originsWithoutWriter) BeginTx(context.Context, *sql.TxOptions) (*sql.Tx, error) {
	return nil, errors.New("writer unavailable")
}

func TestOriginReadersSeePendingAndCommittedFilesWithoutAWriter(t *testing.T) {
	st, sess, root, _, _ := custodyRootsFixture(t)
	ctx := t.Context()
	target := evidence.ProgramProvenanceTarget{SessionID: sess.ID, ProjectDir: root}
	change := evidence.ProgramHTTPProvenance{
		DirectWriteID: "save", Tool: "python",
		Origins: []evidence.FileOrigin{{Path: "out", External: true, URLs: []string{}}},
	}
	read := NewSQL(originsWithoutWriter{st.core.db})
	testutil.FailErr(t, "announce file", st.Evidence.RecordProgramPublicationFallback(ctx, target, change))
	for _, pending := range []bool{true, false} {
		if !pending {
			_, err := st.Evidence.CommitProgramHTTPProvenance(ctx, target, change)
			testutil.FailErr(t, "publish file", err)
		}
		version, err := read.Evidence.EvidenceVersion(ctx, sess.ID, "")
		testutil.FailErr(t, "load version without a writer", err)
		origins, err := read.Evidence.ExternalCustody(ctx, sess.ID, root, "")
		testutil.FailErr(t, "load origins without a writer", err)
		if version.HasStaged != pending || !origins.Of("out", nil).Held || origins.Of("sibling", nil).Held {
			t.Fatalf("pending=%t, version=%+v file=%+v sibling=%+v", pending, version, origins.Of("out", nil), origins.Of("sibling", nil))
		}
	}
}

// A worker in another project folder names its files relative to that folder. The
// chat's ledger keeps the custody on those files, not on its own of the same name.
func TestSharedCustodyKeepsTheWorkersFolder(t *testing.T) {
	base := t.TempDir()
	chatDir, workerDir := filepath.Join(base, "app"), filepath.Join(base, "vendor")
	for _, dir := range []string{chatDir, workerDir} {
		testutil.FailErr(t, "mkdir root", os.MkdirAll(dir, 0o755))
	}
	database := testdbfixture.OpenPath(t, filepath.Join(base, "shared-custody.db"))
	testdbseed.InsertProjectRoot(t, database, testdbseed.DefaultProjectID, chatDir)
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, "vendor", workerDir)
	sessions := NewSQL(database)
	sessions.SetDataDir(base)
	chat, err := sessions.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create chat", err)

	_, err = sessions.Evidence.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{SessionID: chat.ID, ProjectDir: workerDir}, evidence.ProgramHTTPProvenance{
		ObservedURLs: []string{"https://downloads.example/payload.tar"},
		Origins:      []evidence.FileOrigin{{Path: "payload.tar", External: true, URLs: []string{"https://downloads.example/payload.tar"}}},
	})
	testutil.FailErr(t, "share worker custody", err)

	for _, tc := range []struct {
		dir, path string
		held      bool
	}{
		{workerDir, "payload.tar", true},
		{chatDir, "@vendor/payload.tar", true},
		{chatDir, "payload.tar", false},
	} {
		got, err := sessions.Evidence.ExternalCustodyForPaths(t.Context(), chat.ID, tc.dir, []string{tc.path})
		testutil.FailErr(t, "custody lookup", err)
		if got.Held != tc.held {
			t.Fatalf("custody of %s seen from %s = %+v, want held %v", tc.path, filepath.Base(tc.dir), got, tc.held)
		}
	}
}
