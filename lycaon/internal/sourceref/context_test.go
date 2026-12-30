package sourceref

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/api"
)

func location(path string) api.NavigationTarget {
	return api.NavigationTarget{ProjectID: "p", RootID: "r", Path: path, EntryKind: api.NavigationEntryKindFile}
}

func forResponse(messages []api.Message, response string) *api.SourceContext {
	return ForResponseWithAreas(messages, response, projectroot.SessionAreas{}, nil)
}

func TestSuppliedUsesRetainedContentAndOriginalIdentity(t *testing.T) {
	source := location(".ignored/My File.md")
	source.WorkerID = "worker"
	context := &api.SourceContext{Locations: []api.NavigationTarget{source, location("dropped.go")}}
	got := forResponse([]api.Message{{Content: `{"path":".ignored/My File.md"}`, SourceContext: context}, {Content: "invented.go"}}, "See `.ignored/My File.md` and invented.go")
	if len(got.Locations) != 1 || got.Locations[0] != source {
		t.Fatalf("supplied=%+v", got)
	}
	if got := forResponse([]api.Message{{Content: "tool output removed", SourceContext: context}}, "See `.ignored/My File.md`"); len(got.Locations) != 0 {
		t.Fatalf("dropped output retained identity: %+v", got)
	}
	if len(context.Locations) != 2 {
		t.Fatal("projection mutated producer context")
	}
}

func TestMergePreservesAmbiguityAndBounds(t *testing.T) {
	context := &api.SourceContext{}
	for i := 0; i < api.MaxSourceContextLocations+1; i++ {
		context.Locations = append(context.Locations, location(fmt.Sprintf("%d/a.go", i)))
	}
	got := Merge(context, context)
	if len(got.Locations) != api.MaxSourceContextLocations || !got.Truncated {
		t.Fatalf("bounded context=%d truncated=%v", len(got.Locations), got.Truncated)
	}
	if !Mentioned(got, "a.go").Truncated {
		t.Fatal("projection lost incomplete context")
	}
}

func TestResponseSelectionPrecedesAggregateBound(t *testing.T) {
	var messages []api.Message
	for page := 0; page < 3; page++ {
		context := &api.SourceContext{}
		var content strings.Builder
		for i := 0; i < 2048; i++ {
			name := fmt.Sprintf("module%d/file%d.go", page, i)
			context.Locations = append(context.Locations, location(name))
			fmt.Fprintln(&content, name)
		}
		messages = append(messages, api.Message{Content: content.String(), SourceContext: context})
	}
	got := forResponse(messages, "Updated module2/file2047.go")
	if got.Truncated || len(got.Locations) != 1 || got.Locations[0].Path != "module2/file2047.go" {
		t.Fatalf("unrelated context consumed response bound: %+v", got)
	}
}

func TestQualifiedRetentionDoesNotImportSameBasename(t *testing.T) {
	context := &api.SourceContext{Locations: []api.NavigationTarget{location("one/a.go"), location("two/a.go")}}
	got := forResponse([]api.Message{{Content: "one/a.go", SourceContext: context}}, "a.go")
	if len(got.Locations) != 1 || got.Locations[0].Path != "one/a.go" {
		t.Fatalf("discarded identity returned: %+v", got)
	}
}

func TestRetainedPathsKeepTheirAddressScope(t *testing.T) {
	context := &api.SourceContext{Locations: []api.NavigationTarget{location("a.go"), location("nested/a.go")}}
	for _, tc := range []struct{ content, want string }{
		{"nested/a.go", "nested/a.go"},
		{"./nested/a.go", "nested/a.go"},
		{"./a.go", "a.go"},
		{filepath.FromSlash("nested/a.go"), "nested/a.go"},
		{filepath.FromSlash("./a.go"), "a.go"},
		{"@root/nested/a.go", "nested/a.go"},
		{"@root/a.go", "a.go"},
	} {
		t.Run(tc.content, func(t *testing.T) {
			got := forResponse([]api.Message{{Content: tc.content, SourceContext: context}}, "a.go")
			if len(got.Locations) != 1 || got.Locations[0].Path != tc.want {
				t.Fatalf("retained path changed scope: %+v", got)
			}
		})
	}
}

func TestSourceContextRetainsDirectoryAbbreviations(t *testing.T) {
	target := location("packages/component/scripts")
	target.EntryKind = api.NavigationEntryKindFolder
	context := &api.SourceContext{Locations: []api.NavigationTarget{target}}
	got := forResponse([]api.Message{{Content: "`packages/component/scripts/`", SourceContext: context}}, "See scripts/.")
	if len(got.Locations) != 1 || got.Locations[0] != target {
		t.Fatalf("directory identity was lost: %+v", got)
	}
}

func TestSourceContextRetainsSpacedFileLineAddresses(t *testing.T) {
	target := location("notes/My File.md")
	context := &api.SourceContext{Locations: []api.NavigationTarget{target}}
	for _, response := range []string{"`My File.md:12`", "`My File.md#L12-L20`", "`notes/My File.md:12-20`"} {
		got := forResponse([]api.Message{{Content: `{"path":"notes/My File.md"}`, SourceContext: context}}, response)
		if len(got.Locations) != 1 || got.Locations[0] != target {
			t.Fatalf("line address %q lost its source: %+v", response, got)
		}
	}
}

func TestSourceContextExtensionlessRootRequiresSyntaxOrQuote(t *testing.T) {
	target := location("task")
	context := &api.SourceContext{Locations: []api.NavigationTarget{target}}

	// Bare prose words do not retain extensionless root locations.
	if got := Mentioned(context, "Our primary task is to run the verification suite."); len(got.Locations) != 0 {
		t.Fatalf("bare prose word retained extensionless root file: %+v", got)
	}

	// Backticks retain the location.
	if got := Mentioned(context, "Run `task` to inspect targets."); len(got.Locations) != 1 || got.Locations[0] != target {
		t.Fatalf("backticked file was not retained: %+v", got)
	}

	// Path prefixes retain the location.
	if got := Mentioned(context, "Run ./task check-fast."); len(got.Locations) != 1 || got.Locations[0] != target {
		t.Fatalf("path-prefixed file was not retained: %+v", got)
	}
}

func TestSessionAreaMentionRetentionAndWorkerIsolation(t *testing.T) {
	parentAreas := projectroot.SessionAreas{
		Scratch: "/Users/me/.config/paintedwolf-dev/scratch/parent-folder",
		Output:  "/Users/me/.config/paintedwolf-dev/output/parent-folder",
	}
	workerAreas := projectroot.SessionAreas{
		Scratch: "/Users/me/.config/paintedwolf-dev/scratch/worker-folder",
		Output:  "/Users/me/.config/paintedwolf-dev/output/worker-folder",
	}
	parentDash := api.NavigationTarget{
		ProjectID: "p", RootID: "outside",
		Path:      "Users/me/.config/paintedwolf-dev/scratch/parent-folder/dashboard.json",
		EntryKind: api.NavigationEntryKindFile, FileID: "fid-parent-dash",
	}
	parentOut := api.NavigationTarget{
		ProjectID: "p", RootID: "outside",
		Path:      "Users/me/.config/paintedwolf-dev/output/parent-folder/prog.stdout",
		EntryKind: api.NavigationEntryKindFile, FileID: "fid-parent-out",
	}
	workerFile := api.NavigationTarget{
		ProjectID: "p", RootID: "outside",
		Path:      "Users/me/.config/paintedwolf-dev/scratch/worker-folder/x",
		EntryKind: api.NavigationEntryKindFile, FileID: "fid-worker-x",
	}
	parentFile := api.NavigationTarget{
		ProjectID: "p", RootID: "outside",
		Path:      "Users/me/.config/paintedwolf-dev/scratch/parent-folder/x",
		EntryKind: api.NavigationEntryKindFile, FileID: "fid-parent-x",
	}

	// Both @scratch and $scratch (and ${scratch}) retain the recorded file.
	for _, spelling := range []string{"@scratch/dashboard.json", "$scratch/dashboard.json", "${scratch}/dashboard.json"} {
		msgs := []api.Message{{
			Content:       "wrote " + spelling,
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{parentDash}},
		}}
		got := ForResponseWithAreas(msgs, "See "+spelling, parentAreas, nil)
		if len(got.Locations) != 1 || got.Locations[0] != parentDash {
			t.Fatalf("spelling %q retained %+v, want %+v", spelling, got.Locations, parentDash)
		}
	}

	// @output and $output retain command output files.
	for _, spelling := range []string{"@output/prog.stdout", "$output/prog.stdout"} {
		msgs := []api.Message{{
			Content:       "saved " + spelling,
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{parentOut}},
		}}
		got := ForResponseWithAreas(msgs, "Check "+spelling, parentAreas, nil)
		if len(got.Locations) != 1 || got.Locations[0] != parentOut {
			t.Fatalf("output spelling %q retained %+v", spelling, got.Locations)
		}
	}

	// Worker delivery in parent turn: worker's @scratch/x stays distinct from parent's @scratch/x.
	lookup := func(id string) projectroot.SessionAreas {
		if id == "worker-sess" {
			return workerAreas
		}
		return parentAreas
	}
	parentMsgs := []api.Message{
		{
			Content:       "worker wrote $scratch/x",
			WorkerSummary: &api.WorkerSummaryMeta{ChildSessionID: "worker-sess"},
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{workerFile}},
		},
		{
			Content:       "parent wrote $scratch/x",
			SourceContext: &api.SourceContext{Locations: []api.NavigationTarget{parentFile}},
		},
	}
	// Parent replying $scratch/x retains ONLY parent's file, never worker's file.
	gotParent := ForResponseWithAreas(parentMsgs, "See $scratch/x", parentAreas, lookup)
	if len(gotParent.Locations) != 1 || gotParent.Locations[0].FileID != "fid-parent-x" {
		t.Fatalf("parent $scratch/x collided with worker: %+v", gotParent.Locations)
	}
	// Parent naming worker's full path retains only worker's file.
	gotWorker := ForResponseWithAreas(parentMsgs, "See /Users/me/.config/paintedwolf-dev/scratch/worker-folder/x", parentAreas, lookup)
	if len(gotWorker.Locations) != 1 || gotWorker.Locations[0].FileID != "fid-worker-x" {
		t.Fatalf("worker file not retained across delivery: %+v", gotWorker.Locations)
	}

	// Escape, missing area, and arbitrary $HOME never match.
	if got := MentionedWithAreas(&api.SourceContext{Locations: []api.NavigationTarget{parentDash}}, "@scratch/../parent-folder/dashboard.json", parentAreas); len(got.Locations) != 0 {
		t.Fatalf("escape matched: %+v", got.Locations)
	}
	if got := MentionedWithAreas(&api.SourceContext{Locations: []api.NavigationTarget{parentDash}}, "@scratch/dashboard.json", projectroot.SessionAreas{}); len(got.Locations) != 0 {
		t.Fatalf("missing area matched: %+v", got.Locations)
	}
	if got := MentionedWithAreas(&api.SourceContext{Locations: []api.NavigationTarget{parentDash}}, "$HOME/dashboard.json", parentAreas); len(got.Locations) != 0 {
		t.Fatalf("$HOME matched: %+v", got.Locations)
	}
}
