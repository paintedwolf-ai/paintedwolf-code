package editordoc

import (
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/google/uuid"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/projectsource"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/sourcerewind"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/pkg/api"
)

// rewindFixture holds a chat whose agent changed the first line of a file
// before a person changed and saved the second.
type rewindFixture struct {
	agentFixture
	ledger    *sourceledger.Store
	rewind    *sourcerewind.Service
	document  *Document
	sessionID string
	anchors   []string
}

func (f rewindFixture) prepare(t *testing.T) (*sourcerewind.Operation, error) {
	return f.rewind.Prepare(t.Context(), f.project, f.sessionID, f.anchors)
}

func newRewindFixture(t *testing.T, before string, write func(*AgentEdit), chosen *lineEndings) rewindFixture {
	t.Helper()
	f, ledger := newLedgerAgentFixture(t, map[string]string{"a.txt": before})
	ctx := t.Context()
	sessionID, anchor := "chat-1", uuid.NewString()
	testdbseed.InsertSession(t, f.store.db, sessionID, f.project.ID)
	sessions := sessionstore.NewSQL(f.store.db.(db.ReadHandle))
	testutil.FailErr(t, "append selected ask", sessions.Transcript.AppendMessages(ctx, sessionID, api.Message{ID: anchor, Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "change the first line"}))
	request := agentEdit(f.open(t, "a.txt"), "one agent\ntwo\nthree\n")
	request.Turn = 1
	if write != nil {
		write(&request)
	}
	result, err := f.service.ApplyAgentEdit(ctx, request)
	testutil.FailErr(t, "agent edit", err)
	if !result.Saved {
		t.Fatal("agent change did not reach disk")
	}
	d := result.Document
	if chosen == nil {
		chosen = &lineEndings{eol: d.EOL, mixed: d.MixedEOL}
	}
	d, err = f.service.ReplaceSnapshot(ctx, d.ID, f.project.ID, SnapshotReplacement{DocumentCommand: DocumentCommand{ClientID: "window", OperationID: uuid.NewString(), ExpectedRevision: d.Revision}, Content: "one agent\ntwo human\nthree\n", EOL: chosen.eol, MixedEOL: chosen.mixed})
	testutil.FailErr(t, "human edit", err)
	d, err = f.service.Save(ctx, f.project, d.ID, "window", uuid.NewString(), "", 0, d.Revision)
	testutil.FailErr(t, "save human edit", err)
	return rewindFixture{agentFixture: f, ledger: ledger, document: d, sessionID: sessionID, anchors: []string{anchor},
		rewind: &sourcerewind.Service{Planner: ledger.Comparisons, Mutations: projectsource.NewSourceMutationService(f.store.db, ledger), Documents: f.service}}
}

type lineEndings struct {
	eol   string
	mixed bool
}

func TestSourceRewindSelectivelyUndoesAgentTextAndPreservesSavedHumanText(t *testing.T) {
	for name, untouched := range map[string]string{"one ending": "three\n", "mixed endings": "three\r\n"} {
		t.Run(name, func(t *testing.T) { rewindsAgentTextBetweenHumanEdits(t, untouched) })
	}
}

// Undoing a turn takes back the encoding and line endings it gave the file, and
// leaves those a person chose after it.
func TestSourceRewindUndoesTheFormatOfTheFileWithItsText(t *testing.T) {
	const undone = "one\ntwo human\nthree\n"
	crlf := "one agent\r\ntwo\r\nthree\r\n"
	for name, tc := range map[string]struct {
		before, written, encoding string
		chosen                    *lineEndings
		want                      string
	}{
		"converted":               {"one\ntwo\nthree\n", crlf, textfile.UTF16LEBOM, nil, undone},
		"mixed endings made one":  {"one\ntwo\nthree\r\n", crlf, textfile.UTF8, nil, "one\ntwo human\nthree\r\n"},
		"person chose afterwards": {"one\ntwo\nthree\r\n", crlf, textfile.UTF8, &lineEndings{eol: "lf"}, undone},
	} {
		t.Run(name, func(t *testing.T) {
			f := newRewindFixture(t, tc.before, func(edit *AgentEdit) { edit.Content, edit.Encoding = tc.written, tc.encoding }, tc.chosen)
			plan, err := f.prepare(t)
			testutil.FailErr(t, "preview the undo", err)
			if len(plan.Files) != 1 || string(plan.Files[0].Target.Content) != tc.want {
				t.Fatalf("plan=%+v", plan)
			}
		})
	}
}

// A document that still counts as deleted does not hold the file that came
// back, so nothing is undone in that file until it is read again.
func TestSourceRewindLeavesAFileTheDocumentHasNotReadAgain(t *testing.T) {
	f := newRewindFixture(t, "one\ntwo\nthree\r\n", nil, nil)
	content := f.disk(t, "a.txt")
	testutil.FailErr(t, "delete the file", os.Remove(filepath.Join(f.root, "a.txt")))
	testutil.FailErr(t, "observe the deletion", f.service.ObserveExternal(t.Context(), f.project, nil))
	f.write(t, "a.txt", content)
	var blocked *sourceledger.RewindBlockedError
	if plan, err := f.prepare(t); !errors.As(err, &blocked) {
		t.Fatalf("undone in a file nobody read: %+v, %v", plan, err)
	}
	testutil.FailErr(t, "observe the file", f.service.ObserveExternal(t.Context(), f.project, nil))
	plan, err := f.prepare(t)
	testutil.FailErr(t, "preview the undo", err)
	if len(plan.Files) != 1 || string(plan.Files[0].Target.Content) != "one\ntwo human\nthree\r\n" {
		t.Fatalf("plan=%+v", plan)
	}
}

func rewindsAgentTextBetweenHumanEdits(t *testing.T, untouched string) {
	fixture := newRewindFixture(t, "one\ntwo\n"+untouched, nil, nil)
	f, ledger, service, d := fixture.agentFixture, fixture.ledger, fixture.rewind, fixture.document
	ctx, sessionID, anchor := t.Context(), fixture.sessionID, fixture.anchors[0]
	plan, err := service.Prepare(ctx, f.project, sessionID, []string{anchor})
	testutil.FailErr(t, "preview selective rewind", err)
	if len(plan.Files) != 1 || string(plan.Files[0].Target.Content) != "one\ntwo human\n"+untouched {
		t.Fatalf("plan=%+v", plan)
	}
	if f.disk(t, "a.txt") != "one agent\ntwo human\n"+untouched {
		t.Fatal("preview changed the working file")
	}
	repeated, err := service.Prepare(ctx, f.project, sessionID, []string{anchor})
	testutil.FailErr(t, "repeat semantic preview", err)
	if !reflect.DeepEqual(plan.Files, repeated.Files) {
		t.Fatal("semantic preview changed without a document edit")
	}
	person, err := f.store.people.HostOwner(ctx)
	testutil.FailErr(t, "resolve rewind actor", err)
	plan.PersonID = person.ID
	testutil.FailErr(t, "apply selective rewind", service.Apply(ctx, f.project, plan, func() error { return nil }))
	if got := f.disk(t, "a.txt"); got != "one\ntwo human\n"+untouched {
		t.Fatalf("disk=%q", got)
	}
	document, err := f.store.Get(ctx, d.ID)
	testutil.FailErr(t, "read accepted document", err)
	if document.Draft != "one\ntwo human\nthree\n" || document.Dirty {
		t.Fatalf("document=%+v", document)
	}
	testutil.FailErr(t, "compensate selective rewind", service.RollbackProject(ctx, f.project, plan, func() error { return nil }))
	if got := f.disk(t, "a.txt"); got != "one agent\ntwo human\n"+untouched {
		t.Fatalf("compensated disk=%q", got)
	}
	retry, err := service.Prepare(ctx, f.project, sessionID, []string{anchor})
	testutil.FailErr(t, "preview compensated retry", err)
	if len(retry.Files) != 1 || string(retry.Files[0].Target.Content) != "one\ntwo human\n"+untouched {
		t.Fatalf("retry=%+v", retry)
	}
	retry.PersonID = person.ID
	testutil.FailErr(t, "retry selective rewind", service.Apply(ctx, f.project, retry, func() error { return nil }))
	if got := f.disk(t, "a.txt"); got != "one\ntwo human\n"+untouched {
		t.Fatalf("retry disk=%q", got)
	}
	versions, err := ledger.History.QueryFileVersions(ctx, f.project.ID, d.FileID, 10, 0)
	testutil.FailErr(t, "read rewind versions", err)
	if len(versions.Versions) == 0 || versions.Versions[0].Origin != api.SourceChangeOriginUser || versions.Versions[0].Cause != "session_rewind" {
		t.Fatalf("versions=%+v", versions.Versions)
	}
}
