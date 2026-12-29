package literal

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/commandsurface"
	"github.com/lycaon/lycaon/internal/commandsurface/commandsurfacetest"
	"github.com/lycaon/lycaon/internal/sourcecatalog"
	"github.com/lycaon/lycaon/internal/summarize"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools/native/survey"
)

func TestSummaryBuiltinProjectsFollowupsAndContinuesCoverage(t *testing.T) {
	h := domainHarness(t)
	owner := h.owners.Domain.Summarize
	for i := range 93 {
		testutil.FailErr(t, "write summary source", os.WriteFile(filepath.Join(h.root, fmt.Sprintf("item-%03d.go", i)), []byte("package sample\nfunc Useful() {}\n"), 0600))
	}
	owner.Catalog = sourcecatalog.New()
	owner.Caps.Gather.MetadataNodes = 32
	owner.Caps.Gather.MaxFilesRead = 3
	owner.Caps.Gather.MaxBytes = 1024
	owner.Caps.Pack.SubtreeFanoutMax = 8
	var observed summarize.Result
	owner.Observe = func(result summarize.Result) { observed = result }
	first := h.exec("", "summarize", "--path", ".", "--focus", "project structure")
	testutil.FailErr(t, "summarize first page", first.err)
	var response survey.SummarizeResponse
	testutil.FailErr(t, "decode first page", json.Unmarshal([]byte(first.stdout), &response))
	if len(response.NextActions) == 0 || response.Coverage.NextCursor == "" {
		t.Fatalf("missing follow-up or cursor: %s", first.stdout)
	}
	for _, action := range response.NextActions {
		if action.Tool != "command" || action.Command == "" {
			t.Fatalf("uncallable follow-up: %+v", action)
		}
	}
	for _, action := range observed.NextActions {
		if action.Tool == "command" {
			t.Fatal("command presentation changed internal routing")
		}
	}
	cursor := response.Coverage.NextCursor
	next := h.exec("", "summarize", "--path", ".", "--focus", "project structure", "--cursor", cursor)
	testutil.FailErr(t, "continue summary", next.err)
	testutil.FailErr(t, "decode continuation", json.Unmarshal([]byte(next.stdout), &response))
	if response.Coverage.Cursor != cursor {
		t.Fatalf("continuation ignored: %+v", response.Coverage)
	}
}

func TestSummaryPatternFollowupCommandExecutesForOneAndTwoPaths(t *testing.T) {
	parseCommandArgv := func(t *testing.T, command string) []string {
		t.Helper()
		program, err := commandsurfacetest.Admit(t, []byte(command), commandsurface.ParseOptions{})
		testutil.FailErr(t, "parse follow-up command", err)
		view := program.View(t)
		if len(view.Statements) != 1 || len(view.Statements[0].Pipelines) != 1 || len(view.Statements[0].Pipelines[0].Commands) != 1 {
			t.Fatalf("expected single simple command, got %q", command)
		}
		words := view.Statements[0].Pipelines[0].Commands[0].Words
		argv := make([]string, 0, len(words))
		for _, w := range words {
			val, ok := w.StaticLiteral()
			if !ok {
				t.Fatalf("non-literal word in follow-up %q", command)
			}
			argv = append(argv, val)
		}
		return argv
	}

	for _, tc := range []struct {
		name string
		args []string
	}{
		{name: "one path", args: []string{"summarize", "--path", "alpha", "--pattern", "NeedleToken", "--focus", "trace needle"}},
		{name: "two paths", args: []string{"summarize", "--path", "alpha", "--path", "beta", "--pattern", "NeedleToken", "--focus", "trace needle"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := domainHarness(t)
			for _, dir := range []string{"alpha", "beta"} {
				testutil.FailErr(t, "mkdir", os.MkdirAll(filepath.Join(h.root, dir), 0700))
				for i := range 10 {
					body := fmt.Sprintf("package %s\n// NeedleToken match %d\nfunc NeedleToken%d() {}\n", dir, i, i)
					testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(h.root, dir, fmt.Sprintf("f-%02d.go", i)), []byte(body), 0600))
				}
			}
			owner := h.owners.Domain.Summarize
			owner.Catalog = sourcecatalog.New()
			owner.Caps.Gather.MaxFilesRead = 2
			owner.Caps.Gather.MaxBytes = 512

			first := h.exec("", tc.args...)
			testutil.FailErr(t, "first page", first.err)
			var page1 survey.SummarizeResponse
			testutil.FailErr(t, "decode page1", json.Unmarshal([]byte(first.stdout), &page1))
			if page1.Coverage.NextCursor == "" {
				t.Fatalf("expected next cursor for %s: %s", tc.name, first.stdout)
			}
			var followup string
			for _, act := range page1.NextActions {
				if act.Continue && act.Command != "" {
					followup = act.Command
					break
				}
			}
			if followup == "" {
				t.Fatalf("missing continuation command for %s: %+v", tc.name, page1.NextActions)
			}

			argv := parseCommandArgv(t, followup)
			second := h.exec("", argv...)
			testutil.FailErr(t, "execute follow-up command "+followup, second.err)
			var page2 survey.SummarizeResponse
			testutil.FailErr(t, "decode page2", json.Unmarshal([]byte(second.stdout), &page2))
			if page2.Coverage.Cursor != page1.Coverage.NextCursor {
				t.Fatalf("page2 cursor = %q, want %q", page2.Coverage.Cursor, page1.Coverage.NextCursor)
			}
		})
	}
}
