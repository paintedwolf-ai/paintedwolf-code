package app

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/bgprocess"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/confine"
	lycexec "github.com/lycaon/lycaon/internal/exec"
	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/outputviews"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// Build creates the process registry after wait recovery. Exercise that exact
// ordering and use the coordinator's output manager after restarting.
func TestBuildPublishesLiveProcessesAndRepairsEndedViews(t *testing.T) {
	testutil.SkipIfShort(t, "builds the application twice against one store")
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	ctx := t.Context()
	app, err := Build(ctx, cfg)
	testutil.FailErr(t, "build", err)
	closed := false
	defer func() {
		if !closed {
			_ = app.Close()
		}
	}()
	root := t.TempDir()
	testdbseed.InsertProjectRoot(t, app.DB, testdbseed.DefaultProjectID, root)
	sess, err := app.Sessions.Manager.Chats.CreateForProject(ctx, testdbseed.DefaultProjectID, api.SessionPostureBuild)
	testutil.FailErr(t, "create process owner", err)
	dirs, err := app.Sessions.Manager.Runner.Execution.SessionDirectories(ctx, sess)
	testutil.FailErr(t, "resolve output", err)
	bg := app.Sessions.Manager.Processes.Background
	retained := map[string]string{}
	exerciseJobPublication(t, bg, sess, dirs.Output, retained)
	if runtime.GOOS != "windows" {
		exerciseTerminalPublication(t, bg, sess, root, dirs.Output, retained)
	}

	closed = true
	testutil.FailErr(t, "stop host", app.Close())
	for rel := range retained {
		testutil.FailErr(t, "simulate removed derived file", os.Remove(filepath.Join(dirs.Output, rel)))
	}
	restarted, err := Build(ctx, cfg)
	testutil.FailErr(t, "restart", err)
	defer func() { _ = restarted.Close() }()
	views := restarted.Sessions.Manager.Coordinator.Tools.OutputViews.(*outputviews.Manager)
	for rel, want := range retained {
		testutil.FailErr(t, "restore retained "+rel, views.VerifyAndRepairView(ctx, sess.ID, dirs.Output, rel))
		got, err := os.ReadFile(filepath.Join(dirs.Output, rel))
		testutil.FailErr(t, "read repaired "+rel, err)
		if string(got) != want {
			t.Fatalf("restored %s = %q, want %q", rel, got, want)
		}
	}
}

func exerciseJobPublication(t *testing.T, bg *bgprocess.Registry, sess *api.Session, dir string, retained map[string]string) {
	t.Helper()
	ctx := t.Context()
	release := make(chan struct{})
	handle, err := bg.StartProgram(ctx, bgprocess.ProgramJobSpec{
		SessionID: sess.ID, ProjectID: sess.ProjectID, OriginTool: "command", ToolCallID: "call-job", CommandLine: "emit",
		Run: func(ctx context.Context, stdout, stderr io.Writer) (bgprocess.ProgramJobResult, error) {
			_, _ = io.WriteString(stdout, "amber\n")
			select {
			case <-ctx.Done():
				return bgprocess.ProgramJobResult{}, ctx.Err()
			case <-release:
			}
			_, err := io.WriteString(stderr, "teal\n")
			return bgprocess.ProgramJobResult{}, err
		},
	})
	testutil.FailErr(t, "start job", err)
	rel := checkPublishedOutput(t, bg, sess.ID, handle, dir, "jobs", "output.txt", "amber", true)
	first, err := bg.Output.ReadCommandOutput(ctx, sess.ID, handle, 0)
	testutil.FailErr(t, "read initial job cursor", err)
	if first.Output.From != 0 || len(first.Output.Chunks) != 1 || first.Output.Chunks[0].Text != "amber\n" {
		t.Fatalf("initial cursor: %+v", first.Output)
	}
	checkPublishedOutput(t, bg, sess.ID, handle, dir, "jobs", "output.txt", "amber", true)
	close(release)
	_, _, err = bg.Lifecycle.Wait(ctx, sess.ID, handle)
	testutil.FailErr(t, "wait job", err)
	last, err := bg.Output.ReadCommandOutput(ctx, sess.ID, handle, first.Output.Next)
	testutil.FailErr(t, "resume job cursor", err)
	if len(last.Output.Chunks) != 1 || last.Output.Chunks[0].Stream != "stderr" || last.Output.Chunks[0].Text != "teal\n" {
		t.Fatalf("resumed cursor: %+v", last.Output)
	}
	checkPublishedOutput(t, bg, sess.ID, handle, dir, "jobs", "output.txt", "amber\nteal\n", false)
	retained[rel] = "amber\nteal\n"
}

func exerciseTerminalPublication(t *testing.T, bg *bgprocess.Registry, sess *api.Session, root, dir string, retained map[string]string) {
	t.Helper()
	ctx := t.Context()
	script := filepath.Join(root, "drive.sh")
	testutil.FailErr(t, "write PTY fixture", os.WriteFile(script, []byte("#!/bin/sh\nprintf 'READY\\n'\nread -r line\nprintf 'DONE:%s\\n' \"$line\"\n"), 0o755))
	handle, err := bg.Terminal.StartPTY(ctx, sess.ID, "", sess.ProjectID, hostcmd.Request{
		Launch: lycexec.HostLaunch("live PTY output test"), ProjectDir: root, Stages: []lycexec.Stage{{Name: script}},
	}, hostcmd.NewRunner(), lycexec.WinSize{}, confine.SpawnFacts{})
	testutil.FailErr(t, "start PTY", err)
	defer func() { _, _ = bg.Terminal.ClosePTY(sess.ID, handle) }()
	rel := checkPublishedOutput(t, bg, sess.ID, handle, dir, "terminals", "terminal.txt", "READY", true)
	read, err := bg.Terminal.ReadPTY(ctx, sess.ID, handle, bgprocess.PTYReadOpts{Idle: time.Millisecond, Timeout: time.Second})
	testutil.FailErr(t, "read PTY", err)
	if read.StartCursor != 0 || !strings.Contains(read.Text, "READY") {
		t.Fatalf("PTY cursor after file read: %+v", read)
	}
	checkPublishedOutput(t, bg, sess.ID, handle, dir, "terminals", "terminal.txt", "READY", true)
	testutil.FailErr(t, "finish PTY", bg.Terminal.WritePTY(sess.ID, handle, []byte("done\r")))
	checkPublishedOutput(t, bg, sess.ID, handle, dir, "terminals", "terminal.txt", "DONE:done", false)
	data, err := os.ReadFile(filepath.Join(dir, rel))
	testutil.FailErr(t, "final PTY", err)
	retained[rel] = string(data)
}

func checkPublishedOutput(t *testing.T, bg *bgprocess.Registry, session, handle, dir, kind, leaf, marker string, running bool) string {
	t.Helper()
	prefix := kind + "/" + handle + "/"
	if path, ok := bg.OutputPathForHandle(session, handle); !ok || path != "@output/"+prefix {
		t.Fatalf("%s path = %q, available = %v", kind, path, ok)
	}
	if path, ok := bg.OutputPathForHandle("other", handle); ok || path != "" {
		t.Fatalf("foreign path = %q", path)
	}
	rel := prefix + leaf
	testutil.WaitFor(t, "published "+rel+" containing "+marker, func() bool {
		body, err := os.ReadFile(filepath.Join(dir, rel))
		if err != nil || !strings.Contains(string(body), marker) {
			return false
		}
		raw, err := os.ReadFile(filepath.Join(dir, prefix, "status.json"))
		var status bgprocess.LiveOutputStatus
		return err == nil && json.Unmarshal(raw, &status) == nil && status.Handle == handle && status.Running == running && status.Files[leaf].Path == "@output/"+rel && !status.FinalizationIncomplete
	})
	return rel
}
