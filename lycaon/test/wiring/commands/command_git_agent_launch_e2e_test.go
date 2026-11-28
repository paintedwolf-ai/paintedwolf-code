package commands

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/hostmarker"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/gittest"
	"github.com/lycaon/lycaon/internal/tools/native/command"
)

// Agent Git runs through the real command program under the agent's own
// confined launch: local reads, a commit, and a push to and fetch from a local
// remote all complete, and the remote receives exactly what was pushed.
func TestCommandProgramGitRunsUnderTheAgentLaunch(t *testing.T) {
	p := newProgramHost(t)
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	s := p.program(t, strings.Join([]string{
		"git status --short",
		"git add notes.txt",
		"git commit -q -m agent",
		"git push -q remote.git HEAD:refs/heads/main",
		"git fetch -q remote.git main",
		"git rev-parse FETCH_HEAD",
	}, " && "), "")
	gittest.InitCommit(t, s.dir, "seed")
	gittest.Run(t, s.dir, "init", "-q", "--bare", "remote.git")
	testutil.FailErr(t, "change notes", os.WriteFile(filepath.Join(s.dir, "notes.txt"), []byte("agent note\n"), 0o644))

	testutil.FailErr(t, "prompt", s.prompt(t.Context()))
	outcome := gitAgentLaunchOutcome(t, s)
	if outcome.State != "completed" || outcome.Status != 0 || outcome.Truncated {
		t.Fatalf("git program outcome = %+v, executions %v", outcome, s.executions(t))
	}
	if state := s.programState(t); state != "completed" {
		t.Fatalf("program receipt state = %q, executions %v", state, s.executions(t))
	}
	head := strings.TrimSpace(gittest.Run(t, s.dir, "rev-parse", "HEAD"))
	pushed := strings.TrimSpace(gittest.Run(t, filepath.Join(s.dir, "remote.git"), "rev-parse", "refs/heads/main"))
	if pushed != head || !slices.Contains(strings.Split(outcome.Stdout, "\n"), head) {
		t.Fatalf("remote main %q, local HEAD %q, stdout %q", pushed, head, outcome.Stdout)
	}
	// One completed git child receipt per statement shows each ran as a child
	// of the agent's command program.
	executions := s.executions(t)
	if len(executions) != 6 {
		t.Fatalf("child receipts = %v, want one per git statement", executions)
	}
	for _, row := range executions {
		if !strings.HasPrefix(row, "git") || !strings.HasSuffix(row, "=completed") {
			t.Fatalf("child receipts = %v, want completed git children only", executions)
		}
	}
	if outcome.NativeGaps != 0 {
		t.Fatalf("git ran as an installed-program gap %d times", outcome.NativeGaps)
	}
}

func gitAgentLaunchOutcome(t *testing.T, s *commandProgramSession) command.ProgramOutcome {
	t.Helper()
	result := s.result(t)
	_, body, _, ok := hostmarker.SplitToolJSONBody(result)
	if !ok {
		t.Fatalf("git program result has no JSON body: %q", result)
	}
	var received struct {
		command.ProgramOutcome
		Handle string `json:"handle"`
	}
	testutil.FailErr(t, "decode git program result", json.Unmarshal([]byte(body), &received))
	if received.State != "running" {
		return received.ProgramOutcome
	}

	processes := s.h.Sessions.Manager.Processes
	status, stopped, err := processes.Background.Lifecycle.Wait(t.Context(), s.session, received.Handle)
	testutil.FailErr(t, "wait for git program settlement", err)
	if stopped || status != 0 {
		t.Fatalf("background git program stopped=%v, status=%d", stopped, status)
	}
	output, err := processes.Background.Output.ReadCommandOutput(t.Context(), s.session, received.Handle, 0)
	testutil.FailErr(t, "read settled git program stdout", err)
	if output.Output.Running || output.Output.Truncated {
		t.Fatalf("git program output running=%v, truncated=%v", output.Output.Running, output.Output.Truncated)
	}
	raw, err := s.h.Commands.ProgramReceiptResult(t.Context(), s.session, received.ProgramID)
	testutil.FailErr(t, "read settled git program receipt", err)
	var outcome command.ProgramOutcome
	testutil.FailErr(t, "decode settled git program receipt", json.Unmarshal([]byte(raw), &outcome))

	var stdout strings.Builder
	for _, chunk := range output.Output.Chunks {
		if chunk.Stream == "stdout" {
			stdout.WriteString(chunk.Text)
		}
	}
	outcome.Stdout = stdout.String()
	return outcome
}
