package sourceledger

import (
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A job's changes and a call's changes are what history holds for them,
// whatever the tool was called and however it wrote.
func TestRecordedChangesFollowTheRecords(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	writeRootFile(t, root, "gen.go", "before")
	window, err := store.Commands.OpenCommandWindow(ctx, CommandWindowInput{
		ProjectID: "p1", Roots: onDiskRoots(root), SessionID: "s1", JobID: "job-1", Turn: 1,
		ToolCallID: "call-program", ToolName: "command", CommandLine: "generate",
	})
	testutil.FailErr(t, "open command window", err)
	writeRootFile(t, root, "gen.go", "after")
	testutil.FailErr(t, "close command window", window.Close(ctx))

	for _, record := range []RecordInput{
		{SessionID: "s1", JobID: "job-1", ToolCallID: "call-write", ToolName: "a_tool_nobody_listed"},
		{SessionID: "s2", JobID: "job-2", ToolCallID: "call-landing", ToolName: "promote_overlay", Cause: CauseOverlayPromote},
		{SessionID: "s2", ToolCallID: "call-program", ToolName: "command"},
	} {
		record.RecordLocation = RecordLocation{RootID: "r1", Path: record.ToolCallID + record.SessionID + ".txt", EntryKind: EntryKindFile}
		record.ProjectID, record.Turn = "p1", 1
		record.Op, record.Origin, record.After = api.SourceChangeOpCreate, api.SourceChangeOriginAgent, []byte("x")
		testutil.FailErr(t, "record", store.Record(ctx, record))
	}

	for job, want := range map[string][]string{"job-1": {"a_tool_nobody_listed", "command"}, "job-2": nil, "job-3": nil} {
		got, err := store.JobChangeTools(ctx, "p1", "s1", job)
		testutil.FailErr(t, "job change tools", err)
		if !slices.Equal(got, want) {
			t.Errorf("%s changed files with %v, want %v", job, got, want)
		}
	}
	got, err := store.CallChangedFiles(ctx, "p1", "s1", []string{"call-program", "call-write", "call-landing", "call-none"})
	testutil.FailErr(t, "call changed files", err)
	want := []CallChangedFile{{"call-program", "r1", "gen.go"}, {"call-write", "r1", "call-writes1.txt"}}
	if !slices.Equal(got, want) {
		t.Errorf("calls changed %v, want %v", got, want)
	}
}

// A finished command whose changes could not all be recorded leaves a floor,
// and the reader is told so.
func TestRecordedChangesReportAnUnsettledCommand(t *testing.T) {
	store, ctx, root := openLedgerOnDisk(t)
	window := openTestWindow(t, store, ctx, root, "generate")
	store.Commands.windowsMu.Lock()
	window.window.incomplete = true
	store.Commands.windowsMu.Unlock()
	if _, err := store.JobChangeTools(ctx, "p1", "s1", "job-1"); !errors.Is(err, ErrChangesUnsettled) {
		t.Fatalf("job changes err = %v, want %v", err, ErrChangesUnsettled)
	}
	if _, err := store.CallChangedFiles(ctx, "p1", "s1", []string{"call-1"}); !errors.Is(err, ErrChangesUnsettled) {
		t.Fatalf("call changes err = %v, want %v", err, ErrChangesUnsettled)
	}
	if _, err := store.JobChangeTools(ctx, "p1", "another", "job-1"); err != nil {
		t.Fatalf("another session's command left this one unsettled: %v", err)
	}
}
