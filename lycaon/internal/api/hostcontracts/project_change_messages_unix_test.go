//go:build unix

package hostcontracts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/google/uuid"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/testpath"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// send sends a message to the chat as Den does.
func (b *busyProject) send(text string) {
	b.Helper()
	req := contractfixture.NewAuthedRequest(http.MethodPost, "/v1/sessions/"+b.session.ID+"/prompts", strings.NewReader(contractfixture.PromptJSON(text)))
	w := httptest.NewRecorder()
	b.srv.ServeHTTP(w, req)
	if w.Code != http.StatusAccepted {
		b.Errorf("send status = %d body = %s", w.Code, w.Body.String())
	}
}

// messages returns the state of each message sent to the chat, in order.
func (b *busyProject) messages(ctx context.Context) []string {
	b.Helper()
	rows, err := b.store.QueryContext(ctx, `SELECT status FROM prompt_submissions WHERE session_id = ? ORDER BY admission_seq`, b.session.ID)
	testutil.FailErr(b.T, "read messages", err)
	defer func() { _ = rows.Close() }()
	var states []string
	for rows.Next() {
		var state string
		testutil.FailErr(b.T, "read a message", rows.Scan(&state))
		states = append(states, state)
	}
	testutil.FailErr(b.T, "read messages", rows.Err())
	return states
}

func (b *busyProject) requireMessages(want ...string) {
	b.Helper()
	if got := b.messages(b.Context()); !slices.Equal(got, want) {
		b.Fatalf("messages = %v want %v", got, want)
	}
}

// awaitTurn returns once the chat's turn has begun to run or ended again.
func (b *busyProject) awaitTurn() {
	b.Helper()
	testutil.WaitFor(b.T, "the turn", func() bool {
		return b.host.Runner.Execution.Running(b.session.ID) || !slices.ContainsFunc(b.messages(b.Context()), func(state string) bool {
			return state == "queued" || state == "running"
		})
	})
}

func TestSaveWaitsForTheMessagesOfAChat(t *testing.T) {
	b := newBusyProject(t)
	started, answer := make(chan struct{}), make(chan struct{})
	var once sync.Once
	b.host.Coordinator.Model.LLM = chatModel{MockProvider: llm.NewMockProvider(nil), during: func(context.Context) {
		once.Do(func() { close(started) })
		<-answer
	}}
	b.host.Admission.SetPromotion(func(ctx context.Context, id string) {
		// The turn of a message ends before the message closes. What is open after
		// the answer was open during it.
		waits, err := b.host.ProjectControl.PromotionWaitsFor(ctx, id)
		if states := b.messages(ctx); err != nil || waits != project.PromotionWaitChat && slices.ContainsFunc(states, func(state string) bool { return state != "complete" }) {
			t.Errorf("a save waits for %q (err %v) with messages %v", waits, err, states)
		}
		b.srv.Admin.Project.Promotion.TryRunPromotion(ctx, id)
	})
	b.send("first")
	testutil.AwaitClosed(t, "the first turn", started)
	b.send("second")
	b.send("third")
	b.requireAccepted()
	b.requireWaitsFor("chat")
	close(answer)
	b.requireSaved()
	b.requireMessages("complete", "complete", "complete")
}

// A message whose end cannot be stored would run again at the next start, so the
// save says that the store failed and goes on once it can be written.
func TestSaveSaysThatAMessageCannotClose(t *testing.T) {
	b := newBusyProject(t)
	started, answer := make(chan struct{}), make(chan struct{})
	var once sync.Once
	b.host.Coordinator.Model.LLM = chatModel{MockProvider: llm.NewMockProvider(nil), during: func(context.Context) {
		once.Do(func() { close(started) })
		<-answer
	}}
	_, err := b.store.ExecContext(t.Context(), `CREATE TRIGGER full_disk BEFORE UPDATE OF status ON prompt_submissions
		WHEN NEW.status = 'complete' BEGIN SELECT RAISE(ABORT, 'the disk is full'); END`)
	testutil.FailErr(t, "fill the disk", err)
	b.send("hello")
	testutil.AwaitClosed(t, "the turn", started)
	b.requireAccepted()
	b.requireWaitsFor("chat")
	close(answer)
	if got := b.settle(); got.Promotion == nil || got.Promotion.RecoveryCode != "store_failed" {
		t.Fatalf("project with an unclosed message = %#v", got.Promotion)
	}
	b.requireMessages("running")
	_, err = b.store.ExecContext(t.Context(), `DROP TRIGGER full_disk`)
	testutil.FailErr(t, "free the disk", err)
	b.requireSavedAtOnce()
	b.requireMessages("complete")
}

func TestMessageSentDuringASaveRunsAfterIt(t *testing.T) {
	b := newBusyProject(t)
	b.host.Coordinator.Runtime.Kicks().SetPromptEngine(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: testpath.ModuleRoot()}))
	var mu sync.Mutex
	var folders []string
	b.host.Coordinator.Model.LLM = chatModel{MockProvider: llm.NewMockProvider(nil), during: func(ctx context.Context) {
		sess, err := b.host.Chats.Get(ctx, b.session.ID)
		if err != nil {
			t.Errorf("read the chat: %v", err)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		folders = append(folders, sess.WorkspacePath)
	}}
	promotion := b.srv.Admin.Project.Promotion
	promotion.Registry = engineEndRegistry{Registry: promotion.Registry, end: func(context.Context) {
		b.send("hello")
		b.awaitTurn()
	}}
	b.requireSavedAtOnce()
	b.requireMessages("complete")
	mu.Lock()
	defer mu.Unlock()
	if len(folders) == 0 || !project.SamePath(folders[0], b.destination) {
		t.Fatalf("the turn worked in %v want %s", folders, b.destination)
	}
}

func TestStopEndsTheWaitOfATurn(t *testing.T) {
	b := newBusyProject(t)
	gate := b.srv.Admin.Project.Promotion.MutationGate
	testutil.FailErr(t, "change the project", gate.BeginMutation(b.project.ID))
	defer gate.EndMutation(b.project.ID)
	b.send("hello")
	b.awaitTurn()
	testutil.FailErr(t, "stop the chat", b.host.Stops.Abort(t.Context(), b.session.ID, "stopped by the person"))
	testutil.FailErr(t, "wait for the background", b.srv.WaitForBackground(t.Context()))
	// The turn had not opened yet, so the human stop ends its wait and returns
	// the prompt to queued as a preserved draft.
	b.requireMessages("queued")
}

// A turn that waits for the project holds the lock of its chat, which the removal
// of the project takes.
func TestRemovalOfAProjectEndsTheWaitOfATurn(t *testing.T) {
	b := newBusyProject(t, contractfixture.WithExtensionOwner(t))
	path := "/v1/projects/" + b.project.ID
	assessed := httptest.NewRecorder()
	b.srv.ServeHTTP(assessed, contractfixture.NewAuthedRequest(http.MethodGet, path+"/removal-assessment", nil))
	var assessment wire.ProjectRemovalAssessment
	testutil.FailErr(t, "read the assessment", json.Unmarshal(assessed.Body.Bytes(), &assessment))

	removal := b.srv.Admin.Project.Removal
	reg := removal.Registry
	var once sync.Once
	removal.Registry = readHookRegistry{Registry: reg, after: func() error {
		once.Do(func() {
			b.send("hello")
			b.awaitTurn()
		})
		return nil
	}}
	body, err := json.Marshal(wire.ProjectRemovalRequest{OperationID: uuid.NewString(), AssessmentToken: assessment.AssessmentToken})
	testutil.FailErr(t, "encode the removal", err)
	removed := httptest.NewRecorder()
	b.srv.ServeHTTP(removed, contractfixture.NewAuthedRequest(http.MethodPost, path+"/removals", bytes.NewReader(body)))
	if removed.Code != http.StatusAccepted {
		t.Fatalf("removal status = %d body = %s", removed.Code, removed.Body.String())
	}
	testutil.FailErr(t, "wait for the background", b.srv.WaitForBackground(t.Context()))
	if _, err := reg.Get(t.Context(), b.project.ID); !errors.Is(err, project.ErrNotFound) {
		t.Fatalf("project after its removal: err = %v", err)
	}
}

func TestUnsavedTextOutlivesTheSaveOfItsProject(t *testing.T) {
	b := newBusyProject(t)
	documents := "/v1/projects/" + b.project.ID + "/editor-documents"
	call := func(method, target string, body any, status int) wire.EditorDocument {
		t.Helper()
		w := contractfixture.SourceJSONRequest(t, b.srv, method, target, body)
		if w.Code != status {
			t.Fatalf("%s %s = %d body = %s", method, target, w.Code, w.Body.String())
		}
		var got wire.EditorDocument
		testutil.FailErr(t, "read the document", json.Unmarshal(w.Body.Bytes(), &got))
		return got
	}
	opened := call(http.MethodPost, documents+"?checkout_target=project", wire.OpenEditorDocumentRequest{
		Path: "idea.txt", RootID: b.project.Roots[0].ID, ClientID: "window",
	}, http.StatusCreated)
	document := documents + "/" + opened.ID
	call(http.MethodPut, document, wire.ReplaceEditorDocumentRequest{
		OperationID: uuid.NewString(), ClientID: "window", ExpectedRevision: opened.Revision, Content: "unsaved", EOL: "lf",
	}, http.StatusOK)

	b.requireSavedAtOnce()
	file := filepath.Join(b.destination, "idea.txt")
	if got, err := os.ReadFile(file); err != nil || string(got) != "idea" {
		t.Fatalf("the file after the save of the project = %q, %v", got, err)
	}
	kept := call(http.MethodPost, document+"/observe", wire.ObserveEditorDocumentRequest{ClientID: "window"}, http.StatusOK)
	if !kept.Dirty || kept.Diverged {
		t.Fatalf("the text after the save of the project: dirty = %v diverged = %v", kept.Dirty, kept.Diverged)
	}
	call(http.MethodPost, document+"/save", wire.SaveEditorDocumentRequest{
		OperationID: uuid.NewString(), ClientID: "window", ExpectedRevision: kept.Revision,
	}, http.StatusOK)
	if got, err := os.ReadFile(file); err != nil || string(got) != "unsaved" {
		t.Fatalf("the file after its text was written = %q, %v", got, err)
	}
	if got := readProject(t, b.srv, b.project.ID).LeftoverDraftPath; got != "" {
		t.Fatalf("the text was written to the old draft folder %q", got)
	}
}
