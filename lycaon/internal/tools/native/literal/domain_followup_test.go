package literal

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/argv"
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

func TestSummaryBuiltinExecutesPrintedMultiPathPatternFollowup(t *testing.T) {
	h := domainHarness(t)
	owner := h.owners.Domain.Summarize
	for _, dir := range []string{"alpha", "beta"} {
		full := filepath.Join(h.root, dir)
		testutil.FailErr(t, "mkdir "+dir, os.MkdirAll(full, 0o755))
		for i := range 20 {
			content := fmt.Sprintf("package %s\n// TargetNeedle in %s %02d\nfunc F%02d() {}\n", dir, dir, i, i)
			testutil.FailErr(t, "write file", os.WriteFile(filepath.Join(full, fmt.Sprintf("file-%02d.go", i)), []byte(content), 0o600))
		}
	}
	owner.Catalog = sourcecatalog.New()
	owner.Caps.Gather.MetadataNodes = 32
	owner.Caps.Gather.MaxFilesRead = 3
	owner.Caps.Gather.MaxBytes = 512
	owner.Caps.Pack.SubtreeFanoutMax = 4

	first := h.exec("", "summarize", "--path", "alpha", "--path", "beta", "--pattern", "TargetNeedle")
	testutil.FailErr(t, "summarize multi-path pattern first page", first.err)
	var response survey.SummarizeResponse
	testutil.FailErr(t, "decode first page", json.Unmarshal([]byte(first.stdout), &response))
	var followup string
	for _, action := range response.NextActions {
		if action.Tool == "command" && action.Continue && action.Command != "" {
			followup = action.Command
			break
		}
	}
	if followup == "" {
		t.Fatalf("missing continuation command in first page: %s", first.stdout)
	}
	env, cmd, args, err := argv.SplitCommandLine(followup)
	testutil.FailErr(t, "split printed follow-up command", err)
	if len(env) != 0 || cmd != "summarize" {
		t.Fatalf("unexpected follow-up command %q (env=%v cmd=%q)", followup, env, cmd)
	}
	next := h.exec("", append([]string{cmd}, args...)...)
	testutil.FailErr(t, "execute printed follow-up command", next.err)
	var nextResp survey.SummarizeResponse
	testutil.FailErr(t, "decode next page", json.Unmarshal([]byte(next.stdout), &nextResp))
	if nextResp.Coverage.Cursor == "" {
		t.Fatalf("next page lost cursor: %s", next.stdout)
	}
}
