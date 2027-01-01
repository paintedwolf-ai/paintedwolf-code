package transcript

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

func programEffectsFixture(t *testing.T) (*Service, *store.Repositories, string) {
	t.Helper()
	sessionStore := storetest.New(t, testdbseed.DefaultProjectID)
	sess, err := sessionStore.Sessions.Create(t.Context(), api.CreateSessionRequest{ProviderID: "fixture", Model: "large"}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	return New(sessionStore.Sessions, sessionStore.Transcript, sessionStore.Turns, sessionStore.People, nil), sessionStore, sess.ID
}

func commandRow(callID string, edits ...api.FileEditSnapshot) api.Message {
	return api.Message{ID: "row-" + callID, Role: api.MessageRoleTool, Content: "{}", ToolResult: &api.ToolResult{Tool: "command", ToolCallID: callID, FileEdits: edits}}
}

func textEdit(path, before, after string) api.FileEditSnapshot {
	return api.FileEditSnapshot{RootID: "r1", Path: path, Before: &before, After: after}
}

// storedEdits renders a stored row's edits as path:before>after.
func storedEdits(t *testing.T, sessionStore *store.Repositories, sessionID, callID string) (string, int) {
	t.Helper()
	msg, err := sessionStore.Transcript.GetMessage(t.Context(), sessionID, "row-"+callID)
	testutil.FailErr(t, "read stored row", err)
	var parts []string
	for _, edit := range msg.ToolResult.FileEdits {
		before := "-"
		if edit.Before != nil {
			before = *edit.Before
		}
		parts = append(parts, fmt.Sprintf("%s:%s>%s", edit.Path, before, edit.After))
	}
	return strings.Join(parts, " "), msg.ToolResult.FileEditsOmitted
}

func TestProgramEffectsJoinTheStoredResultOfTheirCall(t *testing.T) {
	svc, sessionStore, sessionID := programEffectsFixture(t)
	row := commandRow("c1", textEdit("a.go", "1", "2"))
	row.ToolResult.CardFacts = []api.ActionFact{{Kind: api.ActionFactSourceObservation, SourceWindows: []string{"pending"}}}
	testutil.FailErr(t, "store result", svc.Append(t.Context(), sessionID, row))
	gap := api.CommandFolderCoverage{Folder: "/outside", Coverage: api.SourceWindowCoverageNotObserved, Reason: api.SourceWindowGapIoError}
	svc.AppendProgramEffects(t.Context(), sessionID, "c1", tools.ProgramEffects{
		FileEdits:    []api.FileEditSnapshot{textEdit("a.go", "2", "3"), {RootID: "r1", Path: "b.go", After: "new"}},
		OmittedEdits: tools.OmittedFileEdits{Count: 2},
		Observation:  &api.ActionFact{Kind: api.ActionFactSourceObservation, SourceCoverage: []api.CommandFolderCoverage{gap}},
	})
	if got, omitted := storedEdits(t, sessionStore, sessionID, "c1"); got != "a.go:1>3 b.go:->new" || omitted != 2 {
		t.Fatalf("stored %q with %d omitted, want the composed edit, the new file and 2", got, omitted)
	}
	stored, err := sessionStore.Transcript.GetMessage(t.Context(), sessionID, row.ID)
	testutil.FailErr(t, "read command result", err)
	if facts := stored.ToolResult.CardFacts; len(facts) != 1 || len(facts[0].SourceWindows) != 0 ||
		len(facts[0].SourceCoverage) != 1 || facts[0].SourceCoverage[0].Folder != gap.Folder {
		t.Fatalf("settled result facts = %+v", facts)
	}
}

// A program can end before its call's result is stored; either way of storing
// the row applies the edits that waited for it.
func TestProgramEffectsWaitForTheirResultRow(t *testing.T) {
	for name, appendRow := range map[string]func(*Service, context.Context, string, api.Message) error{
		"stamped append": func(svc *Service, ctx context.Context, id string, msg api.Message) error {
			return svc.Append(ctx, id, msg)
		},
		"plain append": func(svc *Service, ctx context.Context, id string, msg api.Message) error {
			return svc.AppendPlain(ctx, id, msg)
		},
	} {
		t.Run(name, func(t *testing.T) {
			svc, sessionStore, sessionID := programEffectsFixture(t)
			svc.AppendProgramEffects(t.Context(), sessionID, "c1", tools.ProgramEffects{FileEdits: []api.FileEditSnapshot{textEdit("late.go", "1", "2")}})
			testutil.FailErr(t, "store another result", appendRow(svc, t.Context(), sessionID, commandRow("c0")))
			testutil.FailErr(t, "store result", appendRow(svc, t.Context(), sessionID, commandRow("c1")))
			if got, _ := storedEdits(t, sessionStore, sessionID, "c1"); got != "late.go:1>2" {
				t.Fatalf("stored %q, want the edit that waited", got)
			}
			if got, _ := storedEdits(t, sessionStore, sessionID, "c0"); got != "" {
				t.Fatalf("another call's result took %q", got)
			}
			if len(svc.programEffects.held) != 0 {
				t.Fatalf("still holding %+v", svc.programEffects.held)
			}
		})
	}
}

func TestLateProgramLocationsJoinTheirFileEdit(t *testing.T) {
	for _, lateFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("effects first %t", lateFirst), func(t *testing.T) {
			svc, sessionStore, sessionID := programEffectsFixture(t)
			row := commandRow("outside")
			before := api.NavigationTarget{ProjectID: "project", RootID: "attached", Path: "one.txt", EntryKind: api.NavigationEntryKindFile}
			outside := api.NavigationTarget{ProjectID: "project", RootID: "outside", Path: "home/two.txt", FileID: "file-two", EntryKind: api.NavigationEntryKindFile}
			view := &api.ViewContext{}
			row.SourceContext = &api.SourceContext{Locations: []api.NavigationTarget{before}, View: view}
			appendEffects := func() {
				svc.AppendProgramEffects(t.Context(), sessionID, row.ToolResult.ToolCallID, tools.ProgramEffects{
					FileEdits:     []api.FileEditSnapshot{{Path: "/home/two.txt", After: "two"}},
					SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{before, outside}, Truncated: true},
					Observation:   &api.ActionFact{Kind: api.ActionFactSourceObservation, SourceWindows: []string{"settled"}},
				})
			}
			if lateFirst {
				appendEffects()
			}
			testutil.FailErr(t, "store command result", svc.Append(t.Context(), sessionID, row))
			if !lateFirst {
				appendEffects()
			}
			msg, err := sessionStore.Transcript.GetMessage(t.Context(), sessionID, row.ID)
			testutil.FailErr(t, "load command result", err)
			if msg.SourceContext == nil || !slices.Equal(msg.SourceContext.Locations, []api.NavigationTarget{before, outside}) ||
				!msg.SourceContext.Truncated || msg.SourceContext.View == nil {
				t.Fatalf("source context = %+v", msg.SourceContext)
			}
			if len(msg.ToolResult.FileEdits) != 1 || msg.ToolResult.FileEdits[0].Path != "/home/two.txt" {
				t.Fatalf("file edits = %+v", msg.ToolResult.FileEdits)
			}
			facts := msg.ToolResult.CardFacts
			if len(facts) != 1 || facts[0].Kind != api.ActionFactSourceObservation || !slices.Equal(facts[0].SourceWindows, []string{"settled"}) {
				t.Fatalf("observation facts = %+v", facts)
			}
		})
	}
}

func TestProgramEffectsForAResultNeverStoredEndAtThePersonsNextMessage(t *testing.T) {
	svc, sessionStore, sessionID := programEffectsFixture(t)
	svc.AppendProgramEffects(t.Context(), sessionID, "c1", tools.ProgramEffects{FileEdits: []api.FileEditSnapshot{textEdit("late.go", "1", "2")}})
	// A host prompt is not the person's message.
	testutil.FailErr(t, "store host prompt", svc.Append(t.Context(), sessionID, api.Message{Role: api.MessageRoleUser, Content: "wake", Visibility: api.MessageVisibilityInternal}))
	if len(svc.programEffects.held[sessionID]) != 1 {
		t.Fatal("a host prompt dropped the held edits")
	}
	testutil.FailErr(t, "store user message", svc.Append(t.Context(), sessionID, api.Message{Role: api.MessageRoleUser, Content: "next"}))
	testutil.FailErr(t, "store result", svc.Append(t.Context(), sessionID, commandRow("c1")))
	if got, _ := storedEdits(t, sessionStore, sessionID, "c1"); got != "" || len(svc.programEffects.held) != 0 {
		t.Fatalf("stored %q and holding %+v after the person's next message", got, svc.programEffects.held)
	}
}

// A move has no text change to show, before or after its result is stored.
func TestLateChangeWithoutATextEditCounts(t *testing.T) {
	for _, lateFirst := range []bool{true, false} {
		t.Run(fmt.Sprintf("effects first %t", lateFirst), func(t *testing.T) {
			svc, sessionStore, sessionID := programEffectsFixture(t)
			row := commandRow("c1")
			if row.ToolResult.ChangedFiles() {
				t.Fatal("the result counts as a change before its program moved a file")
			}
			if lateFirst {
				svc.AppendProgramEffects(t.Context(), sessionID, "c1", tools.ProgramEffects{FilesChanged: true})
			}
			testutil.FailErr(t, "store result", svc.Append(t.Context(), sessionID, row))
			if !lateFirst {
				svc.AppendProgramEffects(t.Context(), sessionID, "c1", tools.ProgramEffects{FilesChanged: true})
			}
			stored, err := sessionStore.Transcript.GetMessage(t.Context(), sessionID, row.ID)
			testutil.FailErr(t, "read command result", err)
			if !stored.ToolResult.ChangedFiles() {
				t.Fatalf("stored result records no change: %+v", stored.ToolResult)
			}
		})
	}
}

func TestProgramEffectsWithNothingToRecordHoldNothing(t *testing.T) {
	svc, _, sessionID := programEffectsFixture(t)
	svc.AppendProgramEffects(t.Context(), sessionID, "c1", tools.ProgramEffects{})
	if len(svc.programEffects.held) != 0 {
		t.Fatalf("holding %+v for a program that edited nothing", svc.programEffects.held)
	}
}

func TestProgramEffectsAreScreenedLikeTheRowTheyJoin(t *testing.T) {
	svc, sessionStore, sessionID := programEffectsFixture(t)
	svc.SetRedactor(func(_ context.Context, msg api.Message) (api.Message, bool) {
		if msg.ToolResult == nil {
			return msg, false
		}
		result := *msg.ToolResult
		result.FileEdits = append([]api.FileEditSnapshot(nil), result.FileEdits...)
		for i := range result.FileEdits {
			result.FileEdits[i].After = strings.ReplaceAll(result.FileEdits[i].After, "hunter2", "[redacted]")
		}
		msg.ToolResult = &result
		return msg, true
	})
	testutil.FailErr(t, "store result", svc.Append(t.Context(), sessionID, commandRow("c1")))
	svc.AppendProgramEffects(t.Context(), sessionID, "c1", tools.ProgramEffects{FileEdits: []api.FileEditSnapshot{{RootID: "r1", Path: ".env", After: "TOKEN=hunter2"}}})
	if got, _ := storedEdits(t, sessionStore, sessionID, "c1"); got != ".env:->TOKEN=[redacted]" {
		t.Fatalf("stored %q, want the appended text screened", got)
	}
}

// Whichever of the program's end and the row's storing comes first, each edit
// is recorded once.
func TestProgramEffectsAreRecordedOnceWhateverTheOrder(t *testing.T) {
	svc, sessionStore, sessionID := programEffectsFixture(t)
	const calls = 48
	var wg sync.WaitGroup
	for i := range calls {
		callID := fmt.Sprintf("c%d", i)
		wg.Add(2)
		go func() {
			defer wg.Done()
			svc.AppendProgramEffects(context.WithoutCancel(t.Context()), sessionID, callID, tools.ProgramEffects{FileEdits: []api.FileEditSnapshot{textEdit("late.go", "1", "2")}})
		}()
		go func() {
			defer wg.Done()
			if err := svc.Append(context.WithoutCancel(t.Context()), sessionID, commandRow(callID)); err != nil {
				t.Errorf("store %s: %v", callID, err)
			}
		}()
	}
	wg.Wait()
	for i := range calls {
		if got, _ := storedEdits(t, sessionStore, sessionID, fmt.Sprintf("c%d", i)); got != "late.go:1>2" {
			t.Fatalf("call %d stored %q, want its one edit", i, got)
		}
	}
}

// Across the detach boundary (inline TakeCommitted -> stored row, then detached
// TakeCommitted -> AppendProgramEffects), I5 count-once and return-to-original
// invariants hold for every combination of inline and delayed edits to the same path.
func TestProgramEffectsPreservesI5AcrossDetachBoundary(t *testing.T) {
	big1 := strings.Repeat("a", api.MaxFileEditBytes+1)
	big2 := strings.Repeat("b", api.MaxFileEditBytes+1)

	cases := []struct {
		name        string
		inline      []api.FileEditSnapshot
		delayed     []api.FileEditSnapshot
		wantHeld    string
		wantOmitted int
	}{
		{
			name:        "delayed re-omit of already omitted path counts once",
			inline:      []api.FileEditSnapshot{textEdit("x.txt", "0", big1)},
			delayed:     []api.FileEditSnapshot{textEdit("x.txt", big1, big2)},
			wantHeld:    "",
			wantOmitted: 1,
		},
		{
			name:        "delayed small edit of already omitted path is not re-added",
			inline:      []api.FileEditSnapshot{textEdit("x.txt", "0", big1)},
			delayed:     []api.FileEditSnapshot{textEdit("x.txt", big1, "small")},
			wantHeld:    "",
			wantOmitted: 1,
		},
		{
			name:        "delayed return to original clears omission count",
			inline:      []api.FileEditSnapshot{textEdit("x.txt", "0", big1)},
			delayed:     []api.FileEditSnapshot{textEdit("x.txt", big1, "0")},
			wantHeld:    "",
			wantOmitted: 0,
		},
		{
			name:        "inline held path omitted in delayed batch is evicted not double counted",
			inline:      []api.FileEditSnapshot{textEdit("y.txt", "1", "2")},
			delayed:     []api.FileEditSnapshot{textEdit("y.txt", "2", big1)},
			wantHeld:    "",
			wantOmitted: 1,
		},
		{
			name:        "inline held path omitted then reverted to original in delayed batch",
			inline:      []api.FileEditSnapshot{textEdit("y.txt", "1", "2")},
			delayed:     []api.FileEditSnapshot{textEdit("y.txt", "2", big1), textEdit("y.txt", big1, "1")},
			wantHeld:    "",
			wantOmitted: 0,
		},
		{
			name:        "delayed revert then small re-edit holds the path with zero omitted",
			inline:      []api.FileEditSnapshot{textEdit("x.txt", "0", big1)},
			delayed:     []api.FileEditSnapshot{textEdit("x.txt", big1, "0"), textEdit("x.txt", "0", "tiny")},
			wantHeld:    "x.txt:0>tiny",
			wantOmitted: 0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, sessionStore, sessionID := programEffectsFixture(t)
			programOut := &tools.ToolInvocationOut{}
			for _, edit := range tc.inline {
				programOut.RecordFileEdit(edit)
			}
			// Simulate park/background draining inline effects onto the initial transcript row.
			initial := programOut.TakeCommitted()
			row := commandRow("c1", initial.FileEdits...)
			row.ToolResult.FileEditsOmitted = initial.OmittedEdits.Count
			testutil.FailErr(t, "store initial result", svc.Append(t.Context(), sessionID, row))

			// Simulate detached stage continuing on the same programOut, then delivering late effects.
			for _, edit := range tc.delayed {
				programOut.RecordFileEdit(edit)
			}
			late := programOut.TakeCommitted()
			svc.AppendProgramEffects(t.Context(), sessionID, "c1", tools.ProgramEffects{
				FileEdits:    late.FileEdits,
				OmittedEdits: late.OmittedEdits,
			})

			gotHeld, gotOmitted := storedEdits(t, sessionStore, sessionID, "c1")
			if gotHeld != tc.wantHeld || gotOmitted != tc.wantOmitted {
				t.Fatalf("stored held=%q omitted=%d, want held=%q omitted=%d", gotHeld, gotOmitted, tc.wantHeld, tc.wantOmitted)
			}
		})
	}
}

// failingOnce fails the first lookup or update of a call's result.
type failingOnce struct {
	Transcript
	lookup, update bool
}

func (f *failingOnce) ToolResultMessageID(ctx context.Context, sessionID, toolCallID string) (string, error) {
	if f.lookup {
		f.lookup = false
		return "", errors.New("the database is busy")
	}
	return f.Transcript.ToolResultMessageID(ctx, sessionID, toolCallID)
}

func (f *failingOnce) ChangeMessage(ctx context.Context, sessionID, messageID string, change store.MessageChange) (api.Message, bool, error) {
	if f.update {
		f.update = false
		return api.Message{}, false, errors.New("the database is busy")
	}
	return f.Transcript.ChangeMessage(ctx, sessionID, messageID, change)
}

// Edits that could not be stored are stored with whatever the chat stores next, in their order.
func TestProgramEffectsOutlastAFailureToStoreThem(t *testing.T) {
	for _, step := range []string{"lookup", "update"} {
		for _, next := range []string{"a person's message", "a later edit"} {
			t.Run(step+" then "+next, func(t *testing.T) {
				svc, sessionStore, sessionID := programEffectsFixture(t)
				testutil.FailErr(t, "store result", svc.Append(t.Context(), sessionID, commandRow("c1")))
				svc.transcriptStore = &failingOnce{Transcript: svc.transcriptStore, lookup: step == "lookup", update: step == "update"}
				svc.AppendProgramEffects(t.Context(), sessionID, "c1", tools.ProgramEffects{FileEdits: []api.FileEditSnapshot{textEdit("late.go", "1", "2")}})
				want := "late.go:1>2"
				if next == "a later edit" {
					want = "late.go:1>3"
					svc.AppendProgramEffects(t.Context(), sessionID, "c1", tools.ProgramEffects{FileEdits: []api.FileEditSnapshot{textEdit("late.go", "2", "3")}})
				} else {
					testutil.FailErr(t, "store message", svc.Append(t.Context(), sessionID, api.Message{Role: api.MessageRoleUser, Content: "next"}))
				}
				if got, _ := storedEdits(t, sessionStore, sessionID, "c1"); got != want || len(svc.programEffects.held) != 0 {
					t.Fatalf("stored %q and holding %+v, want %q", got, svc.programEffects.held, want)
				}
			})
		}
	}
}
