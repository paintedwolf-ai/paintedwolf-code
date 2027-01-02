package app

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/owedresults/owedtest"
	"github.com/lycaon/lycaon/internal/session/loopguard"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

// A refused call stays stopped while only reads stand between, and goes through again
// once anything that it may depend on is different.
func TestARefusedCallGoesThroughAgainOnceSomethingChanged(t *testing.T) {
	a := newWatchAppWithRoots(t, "one", "two")
	store, ok := a.DB.(*db.Store)
	if !ok {
		t.Fatalf("app.DB = %T, want *db.Store", a.DB)
	}
	guard := a.Sessions.Manager.Coordinator.Nudging.DoomLoop
	responses := 0
	response := func() string { responses++; return fmt.Sprintf("response-%d", responses) }
	exec := func(statement string, args ...any) {
		t.Helper()
		_, err := a.DB.ExecContext(t.Context(), statement, args...)
		testutil.FailErr(t, statement, err)
	}
	command := func(program string) func() {
		return func() {
			t.Helper()
			a.context.Effects.Out = &tools.ToolInvocationOut{}
			_, _, raw := a.execute(t, program)
			args := map[string]any{"command": program}
			t.Logf("%s: changed nothing=%t %s", program, a.context.Effects.Out.Command.ChangedNothing, raw)
			if a.context.Effects.Out.Command.ChangedNothing {
				testutil.FailErr(t, "record", guard.RecordUnchanged(t.Context(), a.session.ID, response(), "command", args))
			} else {
				testutil.FailErr(t, "record", guard.RecordAttempt(t.Context(), a.session.ID, response(), "command", args, nil, true))
			}
		}
	}
	answer := func(status string) func() {
		return func() {
			t.Helper()
			exec(`INSERT INTO checkpoints (id, session_id, project_id, kind, status, created_at, resolved_at, resolved_by, resolved_by_person_id)
				SELECT ?, ?, ?, 'tool_approval', ?, '2026-05-01T10:00:00Z', '2026-05-01T10:00:01Z', 'human', id FROM people LIMIT 1`, "answer-"+status, a.session.ID, a.session.ProjectID, status)
		}
	}
	scratch := a.context.Host.SessionScratchDir
	testutil.FailErr(t, "scratch folder", os.MkdirAll(scratch, 0o700))
	command(`while [ ! -e $scratch/end ]; do sleep 0.1; done &`)()
	second := a.context.Source.Roots[1].Path
	outsideDir := t.TempDir()

	for _, tc := range []struct {
		name    string
		code    string
		between func()
		passes  bool
	}{
		{name: "nothing", between: func() {}},
		{name: "reading tool", between: func() {
			testutil.FailErr(t, "record", guard.RecordAttempt(t.Context(), a.session.ID, response(), "terminal_read", nil, nil, false))
		}},
		{name: "reading command", between: command("ls && cat a.go | grep package")},
		{name: "command with uncertain effect", between: command("git --version"), passes: true},
		{name: "reading loop", between: command("for f in *.go; do [ -f $f ] && wc -l $f; done; find . -name '*.go' -exec cat {} +")},
		{name: "failed reading command", between: command("grep nothing a.go")},
		{name: "changing command", between: command("echo x > $scratch/x"), passes: true},
		{name: "failed command that changed something", between: command("echo y > $scratch/y; cat missing"), passes: true},
		{name: "command with a changing child", between: command("find . -name '*.go' -exec cp {} $scratch/copy.go ';'"), passes: true},
		{name: "person's message", between: func() {
			testutil.FailErr(t, "message", sessionstore.NewSQL(a.DB).Transcript.AppendMessages(t.Context(), a.session.ID, api.Message{
				ID: "said", Role: api.MessageRoleUser, Origin: api.MessageOriginUser, Content: "go on", CreatedAt: time.Now().UTC(),
			}))
		}, passes: true},
		{name: "person's approval", between: answer("approved"), passes: true},
		{name: "person's refusal", between: answer("rejected")},
		{name: "ask mode", between: func() { exec(`UPDATE sessions SET mode = 'ask' WHERE id = ?`, a.session.ID) }, passes: true},
		{name: "finished job", between: func() {
			testutil.FailErr(t, "end the job", os.WriteFile(filepath.Join(scratch, "end"), nil, 0o600))
			testutil.WaitFor(t, "the job to end", func() bool {
				var ended int
				testutil.FailErr(t, "read the job", a.DB.QueryRowContext(t.Context(), `SELECT count(*) FROM process_runs WHERE session_id = ? AND outcome IS NOT NULL`, a.session.ID).Scan(&ended))
				return ended > 0
			})
		}, passes: true},
		{name: "worker's result", between: func() { owedtest.Finish(t, store, a.session.ID, "reader", "job-1") }, passes: true},
		{name: "file changed outside", between: func() {
			testutil.FailErr(t, "change", os.WriteFile(filepath.Join(a.dir, "a.go"), []byte("package theirs\n"), 0o644))
		}, passes: true},
		{name: "file changed in another folder", between: func() {
			testutil.FailErr(t, "change", os.WriteFile(filepath.Join(second, "a.go"), []byte("package theirs\n"), 0o644))
		}, passes: true},
		// An outside-dependent refusal passes again after another call in between,
		// because the host cannot observe changes outside attached folders.
		{
			name: "file changed outside attached folders",
			code: "CAPTURE_URL_UNREACHABLE",
			between: func() {
				testutil.FailErr(t, "change", os.WriteFile(filepath.Join(outsideDir, "wait.txt"), []byte("ready\n"), 0o644))
				command("ls")()
			},
			passes: true,
		},
		// A pure rule refusal depends only on host-visible facts, so a change outside
		// attached folders with a reading call in between leaves it stopped.
		{
			name: "file changed outside attached folders, pure rule refusal",
			code: "SANDBOX_TRY_WRITE_ROOT",
			between: func() {
				testutil.FailErr(t, "change", os.WriteFile(filepath.Join(outsideDir, "wait.txt"), []byte("ready\n"), 0o644))
				command("ls")()
			},
			passes: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code := tc.code
			if code == "" {
				code = "SANDBOX_TRY_WRITE_ROOT"
			}
			args := map[string]any{"command": "refused " + tc.name}
			passes := func() bool {
				allowed, _, _, err := guard.Check(t.Context(), a.session.ID, response(), "command", args, true, nil)
				testutil.FailErr(t, "check", err)
				return allowed
			}
			for range loopguard.DoomLoopMaxSameCodeRejects {
				testutil.FailErr(t, "record refusal", guard.RecordAttempt(t.Context(), a.session.ID, response(), "command", args, &api.InvocationFailure{Code: code}, false))
			}
			if passes() {
				t.Fatal("the repeated refusal was not stopped")
			}
			tc.between()
			if got := passes(); got != tc.passes {
				t.Fatalf("goes through again: %t, want %t", got, tc.passes)
			}
		})
	}
}
