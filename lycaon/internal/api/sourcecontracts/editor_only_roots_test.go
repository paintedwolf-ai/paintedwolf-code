package sourcecontracts

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/desktoptrash"
	"github.com/lycaon/lycaon/internal/documentcore"
	"github.com/lycaon/lycaon/internal/editordoc"
	"github.com/lycaon/lycaon/internal/editordoc/editordoctest"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/fileops"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/rootfacts"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestEditorOperationsWorkInProtectedAttachedRoots(t *testing.T) {
	facts := rootfacts.Install(t)
	modes := []struct {
		name     string
		force202 bool
	}{
		{name: "inline"},
		{name: "accepted_async", force202: true},
	}
	for _, mode := range modes {
		t.Run(mode.name, func(t *testing.T) {
			hub := events.NewMemoryHub()
			ledger, database, withLedger := contractfixture.TestSourceLedger(t)
			srv := contractfixture.NewTestServer(t, withLedger, contractfixture.WithSessionStore(sessionstore.NewSQL(database)), func(d *hostapi.Dependencies) {
				d.Host.Events = hub
				d.Source.EditorDocuments = editordoc.New(editordoctest.NewStore(database), ledger, ledger.History, d.Core.Projects, documentcore.New)
			})
			if mode.force202 {
				closed := make(chan struct{})
				close(closed)
				srv.Sources.Mutations.SyncWindow = func(context.Context) <-chan struct{} { return closed }
			}
			for _, class := range facts.Protected() {
				t.Run(class.Name, func(t *testing.T) {
					dir := filepath.Join(class.Path, "edit-"+uuid.NewString()[:8])
					testutil.FailErr(t, "create folder", os.MkdirAll(dir, 0o700))
					testutil.FailErr(t, "seed file", os.WriteFile(filepath.Join(dir, "seed.txt"), []byte("seed"), 0o600))
					p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, class.Path)
					testutil.FailErr(t, "create project", err)
					stream, unsubscribe, err := hub.Subscribe(t.Context(), events.Subscription{Project: p.ID, Viewer: testutil.HostOwner()})
					testutil.FailErr(t, "subscribe source operations", err)
					t.Cleanup(unsubscribe)

					root := p.Roots[0].ID
					rel := filepath.Base(dir)
					do := editorClient{t: t, srv: srv, base: "/v1/projects/" + p.ID + "/source", stream: stream}

					assertDirSnapshot(t, dir, map[string]string{"seed.txt": "seed"})
					var listing wire.SourceDirListing
					testutil.FailErr(t, "decode browse", json.Unmarshal(do.callExact(http.MethodGet, "/browse?"+url.Values{"root_id": {root}, "dir": {rel}}.Encode(), nil, http.StatusOK), &listing))
					if listing.RootID != root || listing.Dir != rel || !slices.Contains(listing.Entries, wire.SourceDirEntry{Name: "seed.txt", IsDir: false}) {
						t.Fatalf("browse = %+v, want root=%q dir=%q containing file seed.txt", listing, root, rel)
					}
					var read wire.ProjectSourceReadResponse
					testutil.FailErr(t, "decode read", json.Unmarshal(do.callExact(http.MethodGet, "?"+url.Values{"root_id": {root}, "path": {rel + "/seed.txt"}}.Encode(), nil, http.StatusOK), &read))
					if read.Content != "seed" {
						t.Fatalf("read = %q", read.Content)
					}

					var wrote wire.ProjectSourceWriteResponse
					writeBody := do.callExact(http.MethodPut, "", wire.PutProjectSourceRequest{
						OperationID: uuid.NewString(), RootID: root, Path: rel + "/seed.txt",
						Content: "edited", Encoding: wire.SourceEncodingUTF8, BaseSHA256: read.SHA256,
					}, http.StatusOK)
					testutil.FailErr(t, "decode write", json.Unmarshal(writeBody, &wrote))
					wantDigest := sha256.Sum256([]byte("edited"))
					if wrote.Path != rel+"/seed.txt" || wrote.SHA256 != hex.EncodeToString(wantDigest[:]) {
						t.Fatalf("write outcome = %+v", wrote)
					}
					assertDirSnapshot(t, dir, map[string]string{"seed.txt": "edited"})

					createID := uuid.NewString()
					createReq := wire.CreateProjectSourceEntryRequest{OperationID: createID, RootID: root, Path: rel + "/new.txt", Kind: "file"}
					createBody := do.admitAndSettle(http.MethodPost, "", createReq, createID, http.StatusCreated, "createProjectSourceEntry")
					var created wire.ProjectSourceEntryCreatedResponse
					testutil.FailErr(t, "decode create", json.Unmarshal(createBody, &created))
					if created.Path != rel+"/new.txt" {
						t.Fatalf("create outcome = %+v", created)
					}
					assertDirSnapshot(t, dir, map[string]string{"seed.txt": "edited", "new.txt": ""})
					assertHistoryHead(t, do, createID, "")

					renameID := uuid.NewString()
					renameReq := wire.RenameProjectSourceRequest{OperationID: renameID, RootID: root, From: rel + "/seed.txt", To: rel + "/moved.txt"}
					renameBody := do.admitAndSettle(http.MethodPost, "/rename", renameReq, renameID, http.StatusOK, "renameProjectSource")
					var renamed wire.ProjectSourceLifecycleResponse
					testutil.FailErr(t, "decode rename", json.Unmarshal(renameBody, &renamed))
					if renamed.RootID != root || renamed.Path != rel+"/moved.txt" {
						t.Fatalf("rename outcome = %+v", renamed)
					}
					assertDirSnapshot(t, dir, map[string]string{"moved.txt": "edited", "new.txt": ""})
					assertHistoryHead(t, do, renameID, "")

					copyID := uuid.NewString()
					copyReq := wire.CopyProjectSourceRequest{OperationID: copyID, RootID: root, From: rel + "/moved.txt", To: rel + "/copy.txt"}
					copyBody := do.admitAndSettle(http.MethodPost, "/copy", copyReq, copyID, http.StatusOK, "copyProjectSource")
					var copied wire.ProjectSourceLifecycleResponse
					testutil.FailErr(t, "decode copy", json.Unmarshal(copyBody, &copied))
					if copied.RootID != root || copied.Path != rel+"/copy.txt" {
						t.Fatalf("copy outcome = %+v", copied)
					}
					assertDirSnapshot(t, dir, map[string]string{"moved.txt": "edited", "new.txt": "", "copy.txt": "edited"})
					assertHistoryHead(t, do, copyID, "")

					// Replay of the completed copy preserves both disk and history.
					copyReplayBody := do.admitAndSettle(http.MethodPost, "/copy", copyReq, copyID, http.StatusOK, "copyProjectSource")
					var copiedReplay wire.ProjectSourceLifecycleResponse
					testutil.FailErr(t, "decode copy replay", json.Unmarshal(copyReplayBody, &copiedReplay))
					if copiedReplay != copied {
						t.Fatalf("copy replay = %+v, want %+v", copiedReplay, copied)
					}
					assertDirSnapshot(t, dir, map[string]string{"moved.txt": "edited", "new.txt": "", "copy.txt": "edited"})
					assertHistoryHead(t, do, copyID, "")

					deleteID := uuid.NewString()
					deleteSuffix := "?" + url.Values{"root_id": {root}, "path": {rel + "/copy.txt"}, "operation_id": {deleteID}}.Encode()
					do.admitAndSettle(http.MethodDelete, deleteSuffix, nil, deleteID, http.StatusNoContent, "deleteProjectSource")
					assertDirSnapshot(t, dir, map[string]string{"moved.txt": "edited", "new.txt": ""})
					assertHistoryHead(t, do, deleteID, "")

					// Replay of the completed delete stays idempotent.
					do.admitAndSettle(http.MethodDelete, deleteSuffix, nil, deleteID, http.StatusNoContent, "deleteProjectSource")
					assertDirSnapshot(t, dir, map[string]string{"moved.txt": "edited", "new.txt": ""})
					assertHistoryHead(t, do, deleteID, "")

					undoID := uuid.NewString()
					undoReq := wire.SourceHistoryMutationRequest{OperationID: undoID, ExpectedEntryID: deleteID}
					undoBody := do.admitAndSettle(http.MethodPost, "/history/undo", undoReq, undoID, http.StatusOK, "undoProjectSourceHistory")
					var undone wire.SourceHistoryMutationResponse
					testutil.FailErr(t, "decode undo", json.Unmarshal(undoBody, &undone))
					if undone.EntryID != deleteID || undone.RootID != root || undone.Path != rel+"/copy.txt" {
						t.Fatalf("undo outcome = %+v", undone)
					}
					assertDirSnapshot(t, dir, map[string]string{"moved.txt": "edited", "new.txt": "", "copy.txt": "edited"})
					assertHistoryHead(t, do, copyID, deleteID)

					// Replay of the completed undo preserves restored state and history.
					undoReplayBody := do.admitAndSettle(http.MethodPost, "/history/undo", undoReq, undoID, http.StatusOK, "undoProjectSourceHistory")
					var undoneReplay wire.SourceHistoryMutationResponse
					testutil.FailErr(t, "decode undo replay", json.Unmarshal(undoReplayBody, &undoneReplay))
					if undoneReplay != undone {
						t.Fatalf("undo replay = %+v, want %+v", undoneReplay, undone)
					}
					assertDirSnapshot(t, dir, map[string]string{"moved.txt": "edited", "new.txt": "", "copy.txt": "edited"})
					assertHistoryHead(t, do, copyID, deleteID)

					redoID := uuid.NewString()
					redoReq := wire.SourceHistoryMutationRequest{OperationID: redoID, ExpectedEntryID: deleteID}
					redoBody := do.admitAndSettle(http.MethodPost, "/history/redo", redoReq, redoID, http.StatusOK, "redoProjectSourceHistory")
					var redone wire.SourceHistoryMutationResponse
					testutil.FailErr(t, "decode redo", json.Unmarshal(redoBody, &redone))
					if redone.EntryID != deleteID || redone.RootID != root || redone.Path != rel+"/copy.txt" {
						t.Fatalf("redo outcome = %+v", redone)
					}
					assertDirSnapshot(t, dir, map[string]string{"moved.txt": "edited", "new.txt": ""})
					assertHistoryHead(t, do, deleteID, "")
				})
			}
		})
	}
}

// A pending delete is not reported complete while its file remains on disk, and
// a mover that reports success without moving the file cannot complete a delete.
func TestEditorDeletePendingAndUnappliedStateGuard(t *testing.T) {
	facts := rootfacts.Install(t)
	hub := events.NewMemoryHub()
	ledger, database, withLedger := contractfixture.TestSourceLedger(t)
	srv := contractfixture.NewTestServer(t, withLedger, contractfixture.WithSessionStore(sessionstore.NewSQL(database)), func(d *hostapi.Dependencies) {
		d.Host.Events = hub
		d.Source.EditorDocuments = editordoc.New(editordoctest.NewStore(database), ledger, ledger.History, d.Core.Projects, documentcore.New)
	})
	closed := make(chan struct{})
	close(closed)
	srv.Sources.Mutations.SyncWindow = func(context.Context) <-chan struct{} { return closed }

	for _, class := range facts.Protected() {
		t.Run(class.Name, func(t *testing.T) {
			dir := filepath.Join(class.Path, "guard-"+uuid.NewString()[:8])
			testutil.FailErr(t, "create folder", os.MkdirAll(dir, 0o700))
			testutil.FailErr(t, "seed copy", os.WriteFile(filepath.Join(dir, "copy.txt"), []byte("edited"), 0o600))
			p, err := projecttest.CreateWithRoot(t.Context(), srv.Sources.Workspace.ProjectRegistry, class.Path)
			testutil.FailErr(t, "create project", err)
			stream, unsubscribe, err := hub.Subscribe(t.Context(), events.Subscription{Project: p.ID, Viewer: testutil.HostOwner()})
			testutil.FailErr(t, "subscribe source operations", err)
			t.Cleanup(unsubscribe)

			root := p.Roots[0].ID
			rel := filepath.Base(dir)
			do := editorClient{t: t, srv: srv, base: "/v1/projects/" + p.ID + "/source", stream: stream}

			// Case 1: No-op trash leaves copy.txt in place; outcome must fail, never claim completion.
			srv.Sources.Mutations.SourceMutations.Effects.SetTrashMover(func(_ context.Context, _ string) (desktoptrash.Receipt, error) {
				return desktoptrash.Receipt{}, nil
			})
			noopID := uuid.NewString()
			noopSuffix := "?" + url.Values{"root_id": {root}, "path": {rel + "/copy.txt"}, "operation_id": {noopID}}.Encode()
			resp := do.raw(http.MethodDelete, noopSuffix, nil)
			switch {
			case resp.Code == http.StatusAccepted:
				settled := do.waitTerminalEvent(noopID)
				if settled.State != "failed" || settled.Error == nil {
					t.Fatalf("noop delete terminal status = %+v, want failed with error", settled)
				}
			case resp.Code >= http.StatusBadRequest:
				var op wire.SourceOperationStatus
				testutil.FailErr(t, "decode failed operation", json.Unmarshal(do.callExact(http.MethodGet, "/operations/"+noopID, nil, http.StatusOK), &op))
				if !op.Complete || op.State != "failed" || op.Error == nil {
					t.Fatalf("noop delete operation = %+v, want completed failed with error", op)
				}
			default:
				t.Fatalf("noop delete returned success status %d body=%s while copy.txt remained on disk", resp.Code, resp.Body.String())
			}
			assertDirSnapshot(t, dir, map[string]string{"copy.txt": "edited"})
			assertHistoryHead(t, do, "", "")

			// Case 2: Pending 202 Accepted delete gated before removal stays incomplete until released.
			started, release := make(chan struct{}), make(chan struct{})
			var releaseOnce sync.Once
			unblock := func() { releaseOnce.Do(func() { close(release) }) }
			t.Cleanup(unblock)
			trashDir := t.TempDir()
			srv.Sources.Mutations.SourceMutations.Effects.SetTrashMover(func(_ context.Context, path string) (desktoptrash.Receipt, error) {
				close(started)
				<-release
				trashed := filepath.Join(trashDir, filepath.Base(path))
				return desktoptrash.Receipt{Path: trashed}, os.Rename(path, trashed)
			})
			delID := uuid.NewString()
			settledBeforeStart := make(chan error, 1)
			srv.Sources.Mutations.FileOperations.Observe(func(req fileops.Request) {
				if req.ID == delID && req.Terminal() {
					select {
					case settledBeforeStart <- fmt.Errorf("operation %s terminated (%s, status=%d, body=%s)", req.ID, req.State, req.ResponseStatus, req.ResponseBody):
					default:
					}
				}
			})
			delSuffix := "?" + url.Values{"root_id": {root}, "path": {rel + "/copy.txt"}, "operation_id": {delID}}.Encode()
			acceptedResp := do.raw(http.MethodDelete, delSuffix, nil)
			if acceptedResp.Code != http.StatusAccepted {
				t.Fatalf("gated delete initial status = %d body=%s, want 202", acceptedResp.Code, acceptedResp.Body.String())
			}
			var pending wire.SourceOperationStatus
			testutil.FailErr(t, "decode pending", json.Unmarshal(acceptedResp.Body.Bytes(), &pending))
			if pending.OperationID != delID || pending.Complete {
				t.Fatalf("pending delete = %+v, want incomplete with id %s", pending, delID)
			}
			testutil.FailErr(t, "wait gated trash mover", testutil.WaitForStart(t, "gated trash mover start for "+delID, started, settledBeforeStart))
			// While still gated, copy.txt is still on disk and operation status must not report complete.
			assertDirSnapshot(t, dir, map[string]string{"copy.txt": "edited"})
			var mid wire.SourceOperationStatus
			testutil.FailErr(t, "decode mid status", json.Unmarshal(do.callExact(http.MethodGet, "/operations/"+delID, nil, http.StatusOK), &mid))
			if mid.Complete {
				t.Fatalf("operation reported complete while file still on disk: %+v", mid)
			}

			unblock()
			terminal := do.waitTerminalEvent(delID)
			if terminal.State != "completed" || terminal.Error != nil {
				t.Fatalf("gated delete terminal = %+v, want completed", terminal)
			}
			stored, err := srv.Sources.Mutations.FileOperations.Get(t.Context(), delID)
			testutil.FailErr(t, "read persisted operation", err)
			if stored.ResponseStatus != http.StatusNoContent {
				t.Fatalf("persisted response_status = %d, want 204", stored.ResponseStatus)
			}
			assertDirSnapshot(t, dir, map[string]string{})
			assertHistoryHead(t, do, delID, "")
		})
	}
}

type editorClient struct {
	t      *testing.T
	srv    *hostapi.Server
	base   string
	stream <-chan wire.EventEnvelope
}

func (c editorClient) raw(method, suffix string, body any) *httptest.ResponseRecorder {
	c.t.Helper()
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		testutil.FailErr(c.t, "encode request", err)
		reader = bytes.NewReader(encoded)
	}
	target := c.base + suffix
	if method != http.MethodGet && !strings.Contains(target, "checkout_target=") && !strings.Contains(target, "worktree_id=") && !strings.Contains(target, "/operations/") {
		if strings.Contains(target, "?") {
			target += "&checkout_target=project"
		} else {
			target += "?checkout_target=project"
		}
	}
	request := contractfixture.NewAuthedRequest(method, target, reader)
	response := httptest.NewRecorder()
	c.srv.ServeHTTP(response, request)
	return response
}

func (c editorClient) callExact(method, suffix string, body any, wantStatus int) []byte {
	c.t.Helper()
	response := c.raw(method, suffix, body)
	if response.Code != wantStatus {
		c.t.Fatalf("%s %s: status %d want %d body %s", method, suffix, response.Code, wantStatus, response.Body.String())
	}
	return response.Body.Bytes()
}

func (c editorClient) admitAndSettle(
	method, suffix string,
	body any,
	operationID string,
	wantStatus int,
	wantOperation string,
) []byte {
	c.t.Helper()
	response := c.raw(method, suffix, body)
	switch response.Code {
	case wantStatus:
		c.assertOperationCompleted(operationID, wantStatus, wantOperation)
		return response.Body.Bytes()
	case http.StatusAccepted:
		var accepted wire.SourceOperationStatus
		testutil.FailErr(c.t, "decode accepted operation", json.Unmarshal(response.Body.Bytes(), &accepted))
		if accepted.OperationID != operationID || accepted.Operation != wantOperation {
			c.t.Fatalf("accepted operation = %+v, want id=%s op=%s", accepted, operationID, wantOperation)
		}
		if !accepted.Complete {
			terminal := c.waitTerminalEvent(operationID)
			if terminal.State != "completed" || terminal.Error != nil {
				c.t.Fatalf("settled operation %s = %+v, want completed", operationID, terminal)
			}
		}
		op := c.assertOperationCompleted(operationID, wantStatus, wantOperation)
		if op.Result == nil {
			return nil
		}
		encoded, err := json.Marshal(op.Result)
		testutil.FailErr(c.t, "re-encode settled result", err)
		return encoded
	default:
		c.t.Fatalf("%s %s: status %d want %d or 202 body %s", method, suffix, response.Code, wantStatus, response.Body.String())
		return nil
	}
}

func (c editorClient) waitTerminalEvent(operationID string) wire.SourceOperationStatus {
	c.t.Helper()
	for {
		env := testutil.Receive(c.t, "source operation "+operationID+" terminal event", c.stream)
		if env.Topic != wire.EventTopicSourceOperation {
			continue
		}
		var ev wire.SourceOperationEvent
		testutil.FailErr(c.t, "decode source operation event", json.Unmarshal(env.Data, &ev))
		if ev.Operation.OperationID == operationID && ev.Operation.Complete {
			return ev.Operation
		}
	}
}

func (c editorClient) assertOperationCompleted(operationID string, wantStatus int, wantOperation string) wire.SourceOperationStatus {
	c.t.Helper()
	var op wire.SourceOperationStatus
	testutil.FailErr(c.t, "decode operation status", json.Unmarshal(c.callExact(http.MethodGet, "/operations/"+operationID, nil, http.StatusOK), &op))
	if op.OperationID != operationID || op.Operation != wantOperation || !op.Complete || op.State != "completed" || op.Error != nil {
		c.t.Fatalf("operation status = %+v, want completed id=%s op=%s", op, operationID, wantOperation)
	}
	stored, err := c.srv.Sources.Mutations.FileOperations.Get(c.t.Context(), operationID)
	testutil.FailErr(c.t, "read stored operation", err)
	if stored.ResponseStatus != wantStatus {
		c.t.Fatalf("stored operation %s response_status = %d, want %d", operationID, stored.ResponseStatus, wantStatus)
	}
	return op
}

func assertHistoryHead(t *testing.T, do editorClient, wantUndoID, wantRedoID string) {
	t.Helper()
	var history wire.SourceHistoryState
	testutil.FailErr(t, "decode history", json.Unmarshal(do.callExact(http.MethodGet, "/history", nil, http.StatusOK), &history))
	gotUndo := ""
	if history.Undo != nil {
		gotUndo = history.Undo.ID
	}
	gotRedo := ""
	if history.Redo != nil {
		gotRedo = history.Redo.ID
	}
	if gotUndo != wantUndoID || gotRedo != wantRedoID {
		t.Fatalf("history undo=%q redo=%q, want undo=%q redo=%q", gotUndo, gotRedo, wantUndoID, wantRedoID)
	}
}

func assertDirSnapshot(t *testing.T, dir string, want map[string]string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	testutil.FailErr(t, "read dir "+dir, err)
	got := make(map[string]string, len(entries))
	for _, entry := range entries {
		if entry.IsDir() {
			t.Fatalf("unexpected directory %q in %s", entry.Name(), dir)
		}
		data, readErr := os.ReadFile(filepath.Join(dir, entry.Name()))
		testutil.FailErr(t, "read "+entry.Name(), readErr)
		got[entry.Name()] = string(data)
	}
	if !maps.Equal(got, want) {
		t.Fatalf("dir %s = %v, want %v", dir, got, want)
	}
}

func wantFiles(t *testing.T, dir string, present map[string]string, absent ...string) {
	t.Helper()
	for name, content := range present {
		got, err := os.ReadFile(filepath.Join(dir, name))
		testutil.FailErr(t, "read "+name, err)
		if string(got) != content {
			t.Fatalf("%s = %q, want %q", name, got, content)
		}
	}
	for _, name := range absent {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Fatalf("%s still exists (err %v)", name, err)
		}
	}
}
