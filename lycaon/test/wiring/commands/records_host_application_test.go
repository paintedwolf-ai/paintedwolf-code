package commands

import (
	"fmt"
	"net"
	"os"
	"slices"
	"strconv"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/llm"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

const (
	listenerFixtureVerb  = "fixture-listener"
	terminateFixtureVerb = "fixture-terminate"
)

// runTerminateFixture asks another process to end, and says when it may not.
func runTerminateFixture(target string) int {
	pid, err := strconv.Atoi(target)
	if err != nil {
		return 1
	}
	process, err := os.FindProcess(pid)
	if err == nil {
		err = process.Signal(syscall.SIGTERM)
	}
	if err != nil {
		fmt.Println("refused")
	}
	return 0
}

// runListenerFixture listens on a loopback port until it is stopped.
func runListenerFixture(port string) int {
	listener, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", port))
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	for {
		conn, err := listener.Accept()
		if err != nil {
			return 1
		}
		_ = conn.Close()
	}
}

// A session joins its background job to the port it listens on in one capture,
// on both surfaces. Another process's listener stays out of sight, without
// error, until the call is approved for process control, and is never owned.
func TestApplicationHostRecordsShowTheSessionsOwnListener(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	testutil.FailErr(t, "require confined command execution", confine.RequireApplied(confine.Enforcing()))
	r := newRecordsRoots(t)
	self, err := os.Executable()
	testutil.FailErr(t, "find test executable", err)

	foreign, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.FailErr(t, "open unrelated listener", err)
	t.Cleanup(func() { _ = foreign.Close() })
	foreignPort := foreign.Addr().(*net.TCPAddr).Port
	free, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.FailErr(t, "reserve port", err)
	port := free.Addr().(*net.TCPAddr).Port
	testutil.FailErr(t, "release port", free.Close())

	start := wiring.CitableStep{Tool: "command", Args: map[string]any{
		"command":            fmt.Sprintf("external -- '%s' %s %d & printf started", self, listenerFixtureVerb, port),
		"capability_request": map[string]any{"local_listen": map[string]any{"ports": []any{port}}},
	}}
	recordsTurn(t, r.run, start)
	processes := r.run.h.Sessions.Manager.Processes
	active := processes.Background.ActiveJobs(r.run.session)
	if len(active) != 1 {
		t.Fatalf("background jobs = %+v", active)
	}
	t.Cleanup(func() {
		_, err := processes.StopBackgroundProcess(r.run.session, active[0].Handle)
		testutil.FailErr(t, "stop background job", err)
	})
	address := net.JoinHostPort("127.0.0.1", strconv.Itoa(port))
	testutil.WaitFor(t, "background job listens", func() bool {
		conn, err := (&net.Dialer{}).DialContext(t.Context(), "tcp", address)
		if err != nil {
			return false
		}
		return conn.Close() == nil
	})

	sql := []string{
		`SELECT 'port', l.port || '|' || l.owned || '|' || p.owned || '|' || (l.captured_at = p.captured_at) || '|' || coalesce(p.job_id, '-') || '|' || coalesce(l.job_id, '-')
FROM listening_ports l JOIN processes p ON p.pid = l.pid AND p.incarnation = l.incarnation WHERE l.port IN (` + fmt.Sprintf("%d, %d", port, foreignPort) + `) ORDER BY l.owned DESC`,
		`SELECT 'control', state || '|' || coalesce(scope, '-') FROM grants WHERE name = 'process_control'`,
		`SELECT 'project', source FROM sandbox_roots WHERE access = 'write' AND source = 'attached_root' LIMIT 1`,
		`SELECT 'system', count(*) FROM system_info WHERE cpu_count > 0 AND memory_bytes > 0`,
	}
	approve := func(step wiring.CitableStep) wiring.CitableStep {
		if step.Tool == "" {
			step.Tool, step.Args = "command", map[string]any{"command": step.Command}
			step.Command = ""
		}
		step.Args["capability_request"] = map[string]any{"process_control": true}
		return step
	}
	own := fmt.Sprintf("%d|1|1|1|%s|%s", port, active[0].Handle, active[0].Handle)
	other := fmt.Sprintf("%d|0|0|1|-|-", foreignPort)
	plain := recordsShellStep("records", nil, sql)
	for i, out := range recordsTurn(t, r.run, plain, recordsPythonStep("records", nil, sql), approve(plain)) {
		tool, wantPorts, wantControl := "command", []string{own}, []string{"requestable|-"}
		if i == 1 {
			tool = "python"
		}
		if i == 2 {
			// The recommended option approves the chat.
			wantPorts, wantControl = []string{own, other}, []string{"granted|chat"}
		}
		var stdout string
		if tool == "command" {
			result, ok := probeOutcome(t, out)
			if !ok || result.Refusal != nil {
				t.Fatalf("read %d did not run: %+v", i, result)
			}
			// The approved read covers the whole host, which may withhold other
			// users' processes and sockets. This session's own are all its user's.
			if result.Status != 0 && (i != 2 || result.Status != 3) {
				t.Errorf("read %d status %d: stdout %q, stderr %q", i, result.Status, result.Stdout, result.Stderr)
			}
			stdout = result.Stdout
		} else {
			stdout = completedProbeStdout(t, out, tool)
		}
		got := recordsRows(stdout)
		if !slices.Equal(got["port"], wantPorts) || !slices.Equal(got["control"], wantControl) {
			t.Errorf("read %d: ports %q, control %q; want %q, %q", i, got["port"], got["control"], wantPorts, wantControl)
		}
		if !slices.Equal(got["project"], []string{"attached_root"}) || !slices.Equal(got["system"], []string{"1"}) {
			t.Errorf("read %d: project %q, system %q", i, got["project"], got["system"])
		}
	}
}

// lsof alone asks before it names another program. One approval of process
// control shows other programs' ports in the records and in lsof, whether it is
// given for the call or for the chat; neither lets the call signal them.
func TestProcessControlAsksOnceForEveryHostListing(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "on")
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	testutil.FailErr(t, "require confined command execution", confine.RequireApplied(confine.Enforcing()))
	foreign, err := net.Listen("tcp", "127.0.0.1:0")
	testutil.FailErr(t, "open unrelated listener", err)
	t.Cleanup(func() { _ = foreign.Close() })
	port := foreign.Addr().(*net.TCPAddr).Port
	p := newProgramHost(t)
	listing := fmt.Sprintf("lsof -t -iTCP:%d -sTCP:LISTEN", port)
	for answer, want := range map[string]string{"once": fmt.Sprintf("%d\n", os.Getpid()), "decline": ""} {
		t.Run("lsof alone "+answer, func(t *testing.T) {
			s := p.programWithArgs(t, map[string]any{"command": listing}, wire.CreateSessionRequest{}, "")
			cards := runCommandWithApprovals(t, s, answer)
			if targets := cards[0].ToolApproval.Plan.Subject.Targets; len(targets) != 1 || targets[0].Kind != wire.ApprovalTargetKindProcessInventory {
				t.Fatalf("approval targets = %+v", targets)
			}
			if got := s.outcome(t, "program-1"); got.Stdout != want {
				t.Fatalf("outcome = %+v, want stdout %q", got, want)
			}
		})
	}
	// A yes for once lasts until the call that asked ends, in every step of it. No
	// sandboxed step can end the session's own job after it: macOS refuses the
	// signal, and on Linux the sandbox's own process numbers do not name the job.
	self, err := os.Executable()
	testutil.FailErr(t, "find test executable", err)
	t.Run("several ports in one call", func(t *testing.T) {
		var listings []string
		for range 3 {
			other, err := net.Listen("tcp", "127.0.0.1:0")
			testutil.FailErr(t, "open unrelated listener", err)
			t.Cleanup(func() { _ = other.Close() })
			listings = append(listings, fmt.Sprintf("lsof -t -iTCP:%d -sTCP:LISTEN", other.Addr().(*net.TCPAddr).Port))
		}
		s := p.withClient(t, llm.NewMockProvider(&llm.MockConfig{Responses: []llm.MockResponseEntry{{
			Pattern: "run the program",
			ToolCalls: []llm.MockToolCall{
				{ID: "program-1", Name: "command", Args: map[string]any{"command": fmt.Sprintf("external -- /bin/sleep 600 & %s; %s | cat; %s; external -- '%s' %s $!; kill $! && echo ended", listings[0], listings[1], listings[2], self, terminateFixtureVerb)}},
				{ID: "program-2", Name: "command", Args: map[string]any{"command": listings[0]}},
			},
			FollowUpText: "Program finished.",
		}}}), wire.CreateSessionRequest{}, "")
		runCommandWithApprovals(t, s, "once", "once")
		one := fmt.Sprintf("%d\n", os.Getpid())
		for call, want := range map[string]string{"program-1": one + one + one + "refused\nended\n", "program-2": one} {
			if got := s.outcome(t, call); got.Stdout != want {
				t.Errorf("%s = %+v, want stdout %q", call, got, want)
			}
		}
	})
	program := fmt.Sprintf(`sqlite3 -readonly "$db/records.db" "SELECT pid FROM listening_ports WHERE port = %d"; %s`, port, listing)
	for _, answer := range []string{"once", "recommended"} {
		t.Run(answer, func(t *testing.T) {
			s := p.programWithArgs(t, map[string]any{
				"command": program, "capability_request": map[string]any{"process_control": true},
			}, wire.CreateSessionRequest{}, "")
			cards := runCommandWithApprovals(t, s, answer)
			if kind := cards[0].ToolApproval.Plan.Subject.Kind; kind != wire.ApprovalSubjectKindProcessControl {
				t.Fatalf("approval subject = %q", kind)
			}
			if got, want := s.outcome(t, "program-1"), fmt.Sprintf("%[1]d\n%[1]d\n", os.Getpid()); got.Stdout != want {
				t.Fatalf("outcome = %+v, want stdout %q", got, want)
			}
		})
	}
}
