//go:build darwin || linux

package sourceapi

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/configdir"
	dbquery "github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/projectroot"
	scratchfs "github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// A person may open files in the chat's own scratch, never other engine state
// or another chat's scratch, and program temp has no history to open.
func TestOpenedOutsideFileStaysOutOfEngineState(t *testing.T) {
	state := fspath.CanonicalPath(t.TempDir())
	t.Setenv(configdir.EnvConfigDir, state)
	db := testdbfixture.Open(t, "store.db")
	sessions := store.NewSQL(db)
	folders := scratchfs.New(state)
	folders.BindNames(sessions.Sessions)
	server := newSourceHandlerFixture(t, func(deps *Deps) {
		deps.SessionStore, deps.ProjectRegistry = sessions, project.NewSQLRegistry(db)
		deps.ScratchFolders = folders
		deps.SourceLedger = sourceledger.New(db, t.TempDir(), sourceledger.Timing{})
	})
	p := sourceViewFixtureProject(t, server)
	ctx := testdbseed.OwnerCaller(t, t.Context(), db)
	openChat := func() string {
		chat, err := sessions.Sessions.Create(ctx, wire.CreateSessionRequest{Posture: wire.SessionPostureBuild}, p.ID)
		testutil.FailErr(t, "create chat", err)
		return chat.ID
	}
	chat, other := openChat(), openChat()
	nameFor := func(id string) string {
		t.Helper()
		name, found, err := sessions.Sessions.NameFor(ctx, id)
		testutil.FailErr(t, "find scratch name", err)
		if !found || name == "" {
			t.Fatal("session did not receive a scratch name")
		}
		return name
	}
	write := func(path string) string {
		testutil.FailErr(t, "make folder", os.MkdirAll(filepath.Dir(path), 0o700))
		testutil.FailErr(t, "write file", os.WriteFile(path, []byte("bytes\n"), 0o600))
		return path
	}
	scratch := enginepaths.SessionScratchUnder(state, nameFor(chat))
	open := func(path string) *httptest.ResponseRecorder {
		return callSourceViewHandlerAs(t, ctx, server.Workspace.HandleOpenOutsideFile, p.ID, "", wire.OpenOutsideFileRequest{SessionID: chat, Path: path})
	}

	opened := readOpenedFile(t, open(write(filepath.Join(scratch, "notes.md"))))
	location := opened.Location
	if location.Label != "@scratch" || location.Path != scratch || location.Access == nil || location.Access.Mode != "write" {
		t.Fatalf("scratch location = %+v", location)
	}
	parent, err := sessions.Sessions.Get(ctx, chat)
	testutil.FailErr(t, "load chat for worker", err)
	worker, err := sessions.Sessions.CreateChild(ctx, parent, wire.SpawnChildRequest{AgentType: "implementer"})
	testutil.FailErr(t, "create chat worker", err)
	testutil.FailErr(t, "name chat worker", sessions.Sessions.UpdateSession(ctx, worker.ID, func(s *wire.Session) {
		s.Title = "Builder"
	}))
	workerScratch := enginepaths.SessionScratchUnder(state, nameFor(worker.ID))
	workerLocation := readOpenedFile(t, open(write(filepath.Join(workerScratch, "worker.txt")))).Location
	if workerLocation.Label != "@scratch (Builder)" || workerLocation.Path != workerScratch || workerLocation.Access == nil || workerLocation.Access.Mode != "write" {
		t.Fatalf("worker scratch location = %+v", workerLocation)
	}
	for name, path := range map[string]string{
		"engine state":       write(filepath.Join(state, "store.db")),
		"another scratch":    write(filepath.Join(enginepaths.SessionScratchUnder(state, nameFor(other)), "secret.txt")),
		"program temp":       write(filepath.Join(enginepaths.ProgramTempUnder(scratch), "a.o")),
		"another session id": write(filepath.Join(enginepaths.ScratchRootUnder(state), "not-a-session", "x.txt")),
	} {
		if got := open(path); got.Code != http.StatusBadRequest {
			t.Errorf("%s opened with %d: %s", name, got.Code, got.Body.String())
		}
	}

	// Program temp paths recorded in the ledger must never surface as outside locations.
	tmpDir := enginepaths.ProgramTempUnder(scratch)
	if !server.Workspace.isProgramTempPath(tmpDir) || !server.Workspace.isProgramTempPath(filepath.Join(tmpDir, "junk1")) {
		t.Fatalf("isProgramTempPath missed %s", tmpDir)
	}
	if server.Workspace.isProgramTempPath(scratch) || server.Workspace.isProgramTempPath(state) {
		t.Fatalf("isProgramTempPath falsely matched non-temp path")
	}
	otherTemp := enginepaths.ProgramTempUnder(enginepaths.SessionScratchUnder(state, nameFor(other)))
	write(filepath.Join(otherTemp, "legacy.txt"))
	anchor, ok := projectroot.OutsideRel(otherTemp)
	if !ok {
		t.Fatalf("resolve program temp path %s", otherTemp)
	}
	identity, err := projectroot.OutsideDirectoryIdentity(otherTemp)
	testutil.FailErr(t, "read program temp directory identity", err)
	testutil.FailErr(t, "seed legacy program temp location", dbquery.New(db).InsertSourceChatLocation(ctx, dbquery.InsertSourceChatLocationParams{
		ID: uuid.NewString(), SessionID: other, Anchor: anchor, AnchorIdentity: identity,
		Kind: string(sourceledger.ChatLocationFolder), CreatedTs: "2026-01-01T00:00:00Z",
	}))
	recorded, err := server.Trees.SourceLedger.ChatLocations(ctx, other)
	testutil.FailErr(t, "read recorded program temp location", err)
	if len(recorded) != 1 || recorded[0].Anchor != anchor {
		t.Fatalf("expected an uncovered program temp location, got %+v", recorded)
	}
	proj, err := server.Trees.chatLocations(ctx, pagedview.Scope{Person: parent.OwnerPersonID, Project: p.ID}, p, other)
	testutil.FailErr(t, "project chat locations", err)
	if len(proj.details) != 0 || len(proj.roots) != 0 {
		t.Fatalf("program temp surfaced in chat locations: %+v", proj)
	}
	// A location whose session cannot be read stays among the others.
	folders.BindNames(unreadSessionRecords{err: errors.New("session names unread")})
	unnamed, err := server.Trees.chatLocations(ctx, pagedview.Scope{Person: parent.OwnerPersonID, Project: p.ID}, p, chat)
	testutil.FailErr(t, "project unnamed chat locations", err)
	if len(unnamed.details) != 2 {
		t.Fatalf("locations = %+v", unnamed.details)
	}
	for i, detail := range unnamed.details {
		if detail.Label != filepath.Base(detail.Path) || detail.Access != nil || unnamed.roots[i].Hide != enginepaths.ProgramTempDirName {
			t.Errorf("unnamed location = %+v, root = %+v", detail, unnamed.roots[i])
		}
	}
	// Hiding it is stored, so it is not reported as failed.
	hidden := true
	hide := callSourceViewHandlerAs(t, ctx, func(w http.ResponseWriter, r *http.Request) {
		chi.RouteContext(r.Context()).URLParams.Add("location_id", workerLocation.ID)
		server.Workspace.HandleUpdateSourceChatLocation(w, r)
	}, p.ID, "", wire.UpdateSourceChatLocationRequest{Hidden: &hidden})
	var updated wire.SourceChatLocation
	testutil.FailErr(t, "decode hidden location", json.Unmarshal(hide.Body.Bytes(), &updated))
	if hide.Code != http.StatusOK || !updated.Hidden || updated.Label != filepath.Base(workerScratch) {
		t.Errorf("hide an unnamed location: %d %s", hide.Code, hide.Body.String())
	}
}
