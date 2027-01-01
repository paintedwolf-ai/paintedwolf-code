package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	gittestsetup "github.com/lycaon/lycaon/internal/testsetup/git"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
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
	testdbseed.InsertProjectRootWithID(t, database, testdbseed.DefaultProjectID, testFolder, session)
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
	sessions, sess, _, other, _ := custodyRootsFixture(t)
	elsewhere := filepath.Join(filepath.Dir(other), "elsewhere", "payload.tar")
	paths := []string{"payload.tar", "@vendor/payload.tar", elsewhere}
	const url = "https://downloads.example/payload.tar"
	for _, urls := range [][]string{{url}, {}} {
		var origins []evidence.FileOrigin
		for _, file := range []evidence.OriginFile{inFolder("payload.tar"), evidence.FileInRoot("vendor", "payload.tar"), evidence.FileOutside(elsewhere)} {
			origins = append(origins, evidence.FileOrigin{File: file, URLs: urls})
		}
		_, err := sessions.Evidence.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{SessionID: sess.ID}, evidence.ProgramHTTPProvenance{ProgramID: "program:custody", Origins: origins})
		testutil.FailErr(t, "record the origins", err)
		for _, path := range paths {
			got, err := externalCustody(t.Context(), sessions, sess.ID, path)
			testutil.FailErr(t, "look up "+path, err)
			if !slices.Equal(got.URLs, urls) {
				t.Errorf("origin of %s = %q, want %q", path, got.URLs, urls)
			}
		}
	}
}

// Command custody written into a folder other than the session folder keeps
// that folder's identity, so every spelling of the path finds the custody.
func TestProgramCustodyKeepsRootIdentityOutsideSessionFolder(t *testing.T) {
	sessions, sess, session, other, otherID := custodyRootsFixture(t)

	const url = "https://downloads.example/payload.tar"
	handle, err := sessions.Evidence.CommitProgramHTTPProvenance(t.Context(), evidence.ProgramProvenanceTarget{SessionID: sess.ID}, evidence.ProgramHTTPProvenance{
		ProgramID: "program:custody",
		Origins:   []evidence.FileOrigin{{File: evidence.FileInRoot(otherID, "payload.tar"), URLs: []string{url}}},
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
		urls, err := externalCustody(t.Context(), sessions, sess.ID, spelling)
		testutil.FailErr(t, "custody lookup", err)
		if len(urls.URLs) != 1 || urls.URLs[0] != url {
			t.Fatalf("custody for %q = %v, want [%s]", spelling, urls.URLs, url)
		}
	}
	// The same relative path in the session folder is a different file.
	for _, spelling := range []string{"payload.tar", filepath.Join(session, "payload.tar")} {
		urls, err := externalCustody(t.Context(), sessions, sess.ID, spelling)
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
	st, sess, _, _, _ := custodyRootsFixture(t)
	ctx := t.Context()
	target := evidence.ProgramProvenanceTarget{SessionID: sess.ID}
	change := evidence.ProgramHTTPProvenance{
		DirectWriteID: "save", Tool: "python",
		Origins: []evidence.FileOrigin{{File: inFolder("out"), External: true, URLs: []string{}}},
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
		origins, err := read.Evidence.ExternalCustody(ctx, sess.ID, "")
		testutil.FailErr(t, "load origins without a writer", err)
		if version.HasStaged != pending || !origins.Of(inFolder("out"), nil).Held || origins.Of(inFolder("sibling"), nil).Held {
			t.Fatalf("pending=%t, version=%+v file=%+v sibling=%+v", pending, version, origins.Of(inFolder("out"), nil), origins.Of(inFolder("sibling"), nil))
		}
	}
}

// A path of which nothing says in which folder it is would be another file for a
// session that works elsewhere.
func TestAnOriginThatNamesNoFolderIsRefused(t *testing.T) {
	sessions, sess, _, _, _ := custodyRootsFixture(t)
	target := evidence.ProgramProvenanceTarget{SessionID: sess.ID}
	prov := evidence.ProgramHTTPProvenance{DirectWriteID: "save", Tool: "python", Origins: []evidence.FileOrigin{{File: evidence.FileInRoot("", "page.txt"), External: true, URLs: []string{}}}}
	if err := sessions.Evidence.RecordProgramPublicationFallback(t.Context(), target, prov); err == nil {
		t.Error("announced a file that names no folder")
	}
	if _, err := sessions.Evidence.CommitProgramHTTPProvenance(t.Context(), target, prov); err == nil {
		t.Error("recorded a file that names no folder")
	}
}

// A worker in another folder than its chat announces a file and stops. Both find it
// where it is before and after recovery, also from a row that names no folder, which
// was written from the worker's. A file in the worker's own scratch folder is not in
// the chat's.
func TestAnUnfinishedWriteKeepsItsFolderInEverySession(t *testing.T) {
	for _, rooted := range []bool{true, false} {
		t.Run(fmt.Sprintf("names its folder %t", rooted), func(t *testing.T) {
			ctx := t.Context()
			sessions, chat, _, _, otherID := custodyRootsFixture(t)
			worker, err := sessions.Sessions.CreateChild(ctx, chat, api.SpawnChildRequest{AgentType: "implementer"})
			testutil.FailErr(t, "create worker", err)
			_, err = sessions.DB().ExecContext(ctx, `UPDATE sessions SET workspace_root_id = ? WHERE id = ?`, otherID, worker.ID)
			testutil.FailErr(t, "move the worker to its folder", err)
			page := evidence.FileInRoot(otherID, "page.txt")
			scratch := evidence.FileInSession(worker.ID, "@scratch/page.txt", "/scratch/worker/page.txt")
			intent := programPublicationIntent{
				Target: evidence.ProgramProvenanceTarget{SessionID: worker.ID, ChatSessionID: chat.ID},
				Provenance: evidence.ProgramHTTPProvenance{DirectWriteID: "save", Tool: "python", Origins: []evidence.FileOrigin{
					{File: page, External: true, URLs: []string{}}, {File: scratch, External: true, URLs: []string{}},
				}},
			}
			if !rooted {
				intent.Provenance.Origins[0].File = evidence.FileInRoot("", "page.txt")
			}
			header, pages, digest, err := intent.encode()
			testutil.FailErr(t, "encode", err)
			for i, data := range pages {
				part, err := json.Marshal(journalPage{Header: json.RawMessage(header), Index: i, Data: json.RawMessage(data)})
				testutil.FailErr(t, "encode page", err)
				testutil.FailErr(t, "store page", sessions.core.queries.AppendProgramPublicationFallback(ctx, db.AppendProgramPublicationFallbackParams{
					WriteID: "save", SessionID: worker.ID, ChatSessionID: chat.ID, FallbackJson: string(part), FallbackDigest: digest,
				}))
			}
			for _, phase := range []string{"unfinished", "recovered"} {
				if phase == "recovered" {
					testutil.FailErr(t, "recover", sessions.Evidence.RecoverDirectWrites(ctx))
				}
				for _, session := range []string{worker.ID, chat.ID} {
					origins, err := sessions.Evidence.ExternalCustody(ctx, session, "")
					testutil.FailErr(t, "read origins", err)
					for file, want := range map[evidence.OriginFile]bool{
						page: true, inFolder("page.txt"): false, scratch: true,
						evidence.FileInSession(chat.ID, "@scratch/page.txt", "/scratch/chat/page.txt"): false,
					} {
						if got := origins.Of(file, nil).Held; got != want {
							t.Errorf("%s, worker's record %t: %+v external %v, want %v", phase, session == worker.ID, file, got, want)
						}
					}
				}
			}
		})
	}
}

// readHoldsOutsideContent reads token as the session does and reports whether the
// record of it holds content from outside.
func readHoldsOutsideContent(t *testing.T, sessions *Repositories, sessionID, projectDir, token string) bool {
	t.Helper()
	body, err := json.Marshal(map[string]any{"path": token, "content": "1|bytes\n", "offset": 1, "end_line": 1})
	testutil.FailErr(t, "encode read", err)
	handle, _, err := sessions.Evidence.CommitEvidenceToolOutput(t.Context(), sessionID, projectDir, "read", map[string]any{"path": token}, evidence.ToolOutput{Body: string(body)}, "", nil)
	testutil.FailErr(t, "read "+token, err)
	ledger, err := sessions.Evidence.LoadLedger(t.Context(), sessionID)
	testutil.FailErr(t, "load ledger", err)
	rec, ok := evidence.ResolveHandle(ledger, handle)
	if !ok {
		t.Fatalf("read record for %q missing", token)
	}
	return rec.UntrustedContent
}

// In a linked checkout every spelling of a file means the file of the checkout, for
// the chat and for its worker. The file of the main checkout is another one.
func TestALinkedCheckoutFindsItsFilesByAbsolutePath(t *testing.T) {
	ctx := t.Context()
	sessions, chat, main, _, _ := custodyRootsFixture(t)
	gittestsetup.Enable()
	gittest.Init(t, main)
	checkout := filepath.Join(t.TempDir(), "checkout")
	testutil.FailErr(t, "create checkout", os.MkdirAll(checkout, 0o755))
	testutil.FailErr(t, "bind checkout", sessions.Sessions.PutWorktreeBinding(ctx, WorktreeBinding{
		SessionID: chat.ID, ProjectID: testdbseed.DefaultProjectID, RepoID: "repo", Toplevel: fspath.CanonicalPath(main),
		WorktreePath: checkout, Branch: "session/linked", BaseBranch: "main",
	}))
	worker, err := sessions.Sessions.CreateChild(ctx, chat, api.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create worker", err)
	for _, session := range []string{chat.ID, worker.ID} {
		_, err := sessions.Evidence.CommitProgramHTTPProvenance(ctx, evidence.ProgramProvenanceTarget{SessionID: session}, evidence.ProgramHTTPProvenance{
			ProgramID: "program:" + session, Origins: []evidence.FileOrigin{{File: inFolder("page.txt"), External: true, URLs: []string{}}},
		})
		testutil.FailErr(t, "record the origin", err)
		for token, want := range map[string]bool{
			"page.txt": true, filepath.Join(checkout, "page.txt"): true,
			filepath.Join(main, "page.txt"): false, filepath.Join(checkout, "own.txt"): false,
		} {
			if got := readHoldsOutsideContent(t, sessions, session, checkout, token); got != want {
				t.Errorf("chat %t, %s: outside content %t, want %t", session == chat.ID, token, got, want)
			}
		}
	}
}

// A worker that writes into a folder of its chat names it by absolute path. The chat
// finds the file by its address too, and its own later replacement counts.
func TestAChatFindsWhatItsWorkerWroteIntoItsFolders(t *testing.T) {
	for area, under := range map[string]func(string, string) string{
		"@scratch": enginepaths.SessionScratchUnder, "@output": enginepaths.SessionOutputUnder,
	} {
		t.Run(area, func(t *testing.T) {
			ctx := t.Context()
			sessions, chat, folder, _, _ := custodyRootsFixture(t)
			worker, err := sessions.Sessions.CreateChild(ctx, chat, api.SpawnChildRequest{AgentType: "implementer"})
			testutil.FailErr(t, "create worker", err)
			name, found, err := sessions.Sessions.NameFor(ctx, chat.ID)
			if err != nil || !found || name == "" {
				t.Fatalf("folder name of the chat = %q, %t, %v", name, found, err)
			}
			abs := filepath.Join(under(fspath.CanonicalPath(filepath.Dir(folder)), name), "page.txt")
			target := evidence.ProgramProvenanceTarget{SessionID: worker.ID, ChatSessionID: chat.ID}
			change := evidence.ProgramHTTPProvenance{DirectWriteID: "save", Tool: "python", Origins: []evidence.FileOrigin{
				{File: evidence.FileOutside(abs), External: true, URLs: []string{}},
			}}
			own := evidence.FileInSession(chat.ID, area+"/page.txt", abs)
			check := func(phase string, want bool) {
				t.Helper()
				origins, err := sessions.Evidence.ExternalCustody(ctx, chat.ID, "")
				testutil.FailErr(t, "read origins", err)
				for _, file := range []evidence.OriginFile{own, evidence.FileOutside(abs)} {
					if got := origins.Of(file, nil).Held; got != want {
						t.Errorf("%s: %+v outside content %t, want %t", phase, file, got, want)
					}
				}
				if origins.Of(evidence.FileInSession(chat.ID, area+"/other.txt", ""), nil).Held {
					t.Errorf("%s: another file holds outside content", phase)
				}
				for _, token := range []string{area + "/page.txt", abs} {
					if got := readHoldsOutsideContent(t, sessions, chat.ID, folder, token); got != want {
						t.Errorf("%s: reading %s gives outside content %t, want %t", phase, token, got, want)
					}
				}
			}
			testutil.FailErr(t, "announce", sessions.Evidence.RecordProgramPublicationFallback(ctx, target, change))
			check("announced", true)
			_, err = sessions.Evidence.CommitProgramHTTPProvenance(ctx, target, change)
			testutil.FailErr(t, "record", err)
			check("recorded", true)
			_, err = sessions.Evidence.CommitProgramHTTPProvenance(ctx, evidence.ProgramProvenanceTarget{SessionID: chat.ID}, evidence.ProgramHTTPProvenance{
				DirectWriteID: "replace", Tool: "python", Origins: []evidence.FileOrigin{{File: own, URLs: []string{}}},
			})
			testutil.FailErr(t, "replace", err)
			check("replaced", false)
		})
	}
}
