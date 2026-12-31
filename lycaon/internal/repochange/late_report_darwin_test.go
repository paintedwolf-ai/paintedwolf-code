//go:build darwin && cgo

package repochange_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/fsnotify/fsevents"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/prompts/promptstest"
	"github.com/lycaon/lycaon/internal/repochange"
	"github.com/lycaon/lycaon/internal/repochange/repochangetest"
	anchortestsetup "github.com/lycaon/lycaon/internal/testsetup/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A check that passes on unchanged source ends the reminder about its earlier
// failure, also when macOS reports an old change between the two runs.
func TestLateReportDoesNotKeepAPassedCheckReminder(t *testing.T) {
	anchortestsetup.Install()
	t.Cleanup(func() { anchor.SetDefaultRegistry(nil) })
	root, err := filepath.EvalSymlinks(t.TempDir())
	testutil.FailErr(t, "resolve root", err)
	source := filepath.Join(root, "main.go")
	testutil.FailErr(t, "write source", os.WriteFile(source, []byte("package main\n"), 0o600))
	repochangetest.Settle(t, root)
	repochangetest.Watch(t, root)

	check := func(call, verdict string) api.Message {
		revision, rootDigest := invocation.SourceRevisionForRoot(root)
		return api.Message{Role: api.MessageRoleTool, ToolResult: &api.ToolResult{
			Tool: "verify", ToolCallID: call, AssistantMessageID: "batch-" + call,
			ToolArgs: map[string]any{"command": "project-check", "cwd": "."},
			Invocation: &api.InvocationReceipt{
				ID: "receipt-" + call, Tool: "verify", ToolCallID: call, ArgsDigest: "digest-" + call,
				Status: api.InvocationStatusCompleted, Invoked: true,
				SourceVerdict: verdict, SourceRevision: revision, SourceRootDigest: rootDigest,
			},
		}}
	}
	reminder := func(history ...api.Message) string {
		return inject.RenderExecutionStateMessage(t.Context(), promptstest.InjectRenderer(t), "session", history, "project-check").Content
	}
	failed := check("failed", api.SourceVerdictFailed)
	if reminder(failed) == "" {
		t.Fatal("the failed check left no reminder")
	}
	repochange.DeliverNativeForTest(t, root, fsevents.Event{Path: source, Flags: fsevents.ItemIsFile | fsevents.ItemCreated})
	if reminder(failed, check("passed", api.SourceVerdictPassed)) != "" {
		t.Fatal("the reminder stayed after the check passed")
	}
}
