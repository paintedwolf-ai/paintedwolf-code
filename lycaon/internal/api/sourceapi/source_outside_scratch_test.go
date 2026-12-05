//go:build darwin || linux

package sourceapi

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/pagedview"
	"github.com/lycaon/lycaon/internal/project"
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
	if !server.Workspace.isProgramTempPath(ctx, tmpDir) || !server.Workspace.isProgramTempPath(ctx, filepath.Join(tmpDir, "junk1")) {
		t.Fatalf("isProgramTempPath missed %s", tmpDir)
	}
	if server.Workspace.isProgramTempPath(ctx, scratch) || server.Workspace.isProgramTempPath(ctx, state) {
		t.Fatalf("isProgramTempPath falsely matched non-temp path")
	}
	_, err = server.Trees.SourceLedger.TrackChatLocationFile(ctx, sourceledger.TrackInput{
		ProjectID: p.ID, BranchID: p.BranchForRoot(p.Outside.ID), RootID: p.Outside.ID,
		Path: strings.TrimPrefix(filepath.Join(tmpDir, "junk1"), "/"), EntryKind: sourceledger.EntryKindFile,
		Content: []byte("junk"), Size: 4,
	}, sourceledger.ChatLocation{SessionID: chat, Anchor: strings.TrimPrefix(tmpDir, "/"), Kind: sourceledger.ChatLocationFolder})
	testutil.FailErr(t, "track program temp location", err)
	proj, err := server.Trees.chatLocations(ctx, pagedview.Scope{Person: parent.OwnerPersonID, Project: p.ID}, p, chat)
	testutil.FailErr(t, "project chat locations", err)
	for _, loc := range proj.details {
		if loc.Path == tmpDir {
			t.Fatalf("program temp dir %s surfaced in chat locations: %+v", tmpDir, proj.details)
		}
	}
}
