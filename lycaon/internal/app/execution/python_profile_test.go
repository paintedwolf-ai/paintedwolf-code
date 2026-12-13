package execution_test

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/app/execution"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/pycommandfixture"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	wire "github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/test/wiring"
)

func TestMain(m *testing.M) { os.Exit(wiring.Main(m)) }

func installedCommandOnlyProfile(t *testing.T) (execution.Runtime, tools.ToolContext, context.Context) {
	t.Helper()
	rt, _ := buildInstalledExecutionRuntime(t)
	tc := workspaceTC("command-only-profile", "implement", "", t.TempDir())
	tc.Turn.TurnOfferedToolNames = []string{"command"}
	ctx := sandbox.WithSessionID(t.Context(), tc.Identity.SessionID)
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load installed profiles", err)
	for i := range profiles {
		if profiles[i].ID == tc.ProfileID() {
			profiles[i].Tools = map[string]bool{"command": true}
		}
	}
	rt.Host.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return profiles })
	testutil.FailErr(t, "profile offers command", rt.Host.Boundary.AssertToolAllowed(ctx, tc.ProfileID(), "command", sandbox.ToolAccessProfile))
	if rt.Host.Boundary.AssertToolAllowed(ctx, tc.ProfileID(), "http_request", sandbox.ToolAccessProfile) == nil {
		t.Fatal("profile unexpectedly offers the stand-alone HTTP tool")
	}

	return rt, tc, ctx
}

func TestInstalledCommandOnlyProfileLoopbackReview(t *testing.T) {
	rt, tc, ctx := installedCommandOnlyProfile(t)
	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	ports := approvalstate.NewSandboxPortGrantRuntime()
	port := uint16(srv.Listener.Addr().(*net.TCPAddr).Port)
	ports.SetPortGrantsSource(func(session, _ string) []hitl.LocalPort {
		if session == tc.Identity.SessionID {
			return []hitl.LocalPort{{Port: int(port), Connect: true}}
		}
		return nil
	}, approvalstate.PortDirectionConnect)
	rt.Host.Executor.Capabilities.SetLoopbackConnectGate((&session.LocalNetworkCheckpointBroker{Loopback: ports}).LoopbackGate())
	testutil.FailErr(t, "register native HTTP", rt.Host.RegisterHTTP(httpaction.Deps{Boundary: rt.Host.Boundary}))
	rt.Host.Commands.PortablePython().SetDefaultTLS(pyhttpfixture.Authority(t, srv).TLS)
	args := map[string]any{"python_runtime": "bundled", "command": pythonInput("import requests, sys; print(requests.get(sys.argv[1]).status_code)", srv.URL)}
	invoke := profileInvoker(t, rt, tc)
	raw, err := invoke(ctx, args)
	testutil.FailErr(t, "invoke installed Python", err)
	var response command.ProgramOutcome
	testutil.FailErr(t, "read Python response", json.Unmarshal([]byte(raw), &response))
	if len(response.PythonRuntimes) != 1 || !response.PythonRuntimes[0].CleanCompletion || strings.TrimSpace(response.Stdout) != "204" || hits.Load() != 1 {
		t.Fatalf("stages=%+v requests=%d", response.PythonRuntimes, hits.Load())
	}
}

func TestInstalledCommandOnlyProfileLoopbackOncePerPortAndCall(t *testing.T) {
	rt, tc, _ := installedCommandOnlyProfile(t)
	h := wiring.BuildForTest(t)
	sess, err := h.CreateHarnessSession(t, wire.CreateSessionRequest{}, tc.ActiveRootPath())
	testutil.FailErr(t, "create checkpoint session", err)
	tc.Identity.SessionID, tc.Identity.ProjectID = sess.ID, sess.ProjectID
	ctx := sandbox.WithSessionID(t.Context(), sess.ID)
	owner := h.OwnerCtx(t, ctx)
	checkpoints := h.Sessions.Checkpoints.(*hitl.Checkpoints)
	ports := h.Sessions.SandboxLoopback
	rt.Host.Executor.Capabilities.SetLoopbackConnectGate((&session.LocalNetworkCheckpointBroker{Checkpoints: checkpoints, Loopback: ports, Posture: func(string) gate.Posture { return gate.PostureStrict }}).LoopbackGate())
	testutil.FailErr(t, "register native HTTP", rt.Host.RegisterHTTP(httpaction.Deps{Boundary: rt.Host.Boundary}))
	var hits [2]atomic.Int32
	var targets [2]*httptest.Server
	for i := range targets {
		targets[i] = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { hits[i].Add(1); w.WriteHeader(http.StatusNoContent) }))
		t.Cleanup(targets[i].Close)
	}
	invoke := profileInvoker(t, rt, tc)
	for i, requests := range [][]int{{0, 0, 0}, {0, 1, 0}} {

		var urls []string
		for _, index := range requests {
			urls = append(urls, targets[index].URL)
		}
		args := map[string]any{"python_runtime": "bundled", "command": pythonInput("import sys, requests\nfor url in sys.argv[1:]: assert requests.get(url).status_code==204\nprint('complete')", urls...)}
		type reply struct {
			raw string
			err error
		}
		result := make(chan reply, 1)
		go func() { raw, err := invoke(ctx, args); result <- reply{raw, err} }()
		var got reply
		var reviewed []string
		testutil.WaitFor(t, "installed Python port reviews and completion", func() bool {
			select {
			case got = <-result:
				return true
			default:
			}
			pending, err := checkpoints.ListPending(ctx, tc.Identity.SessionID, nil)
			testutil.FailErr(t, "read local connect checkpoint", err)
			for _, card := range pending {
				plan := card.ToolApproval.Plan
				if plan.Subject.Kind != wire.ApprovalSubjectKindLocalPort || plan.Presentation.Tool != "command" || len(plan.Subject.Targets) != 1 {
					t.Fatalf("local connect card kind=%q tool=%q targets=%d", plan.Subject.Kind, plan.Presentation.Tool, len(plan.Subject.Targets))
				}
				reviewed = append(reviewed, fmt.Sprint(plan.Subject.Targets[0].Details["port"]))
				_, err = checkpoints.Authority.ResolveApprovalOption(owner, tc.Identity.SessionID, card.ID, "approve_local_port_once")
				testutil.FailErr(t, "approve current Python invocation", err)
			}
			return false
		})
		testutil.FailErr(t, "invoke installed Python", got.err)
		var out command.ProgramOutcome
		testutil.FailErr(t, "read installed Python receipt", json.Unmarshal([]byte(got.raw), &out))
		var expected []string
		for _, target := range targets[:i+1] {
			expected = append(expected, fmt.Sprint(target.Listener.Addr().(*net.TCPAddr).Port))
		}
		if len(out.PythonRuntimes) != 1 || !out.PythonRuntimes[0].CleanCompletion || strings.TrimSpace(out.Stdout) != "complete" || !slices.Equal(reviewed, expected) {
			t.Fatalf("call %d stages=%+v reviewed=%v want=%v", i+1, out.PythonRuntimes, reviewed, expected)
		}
		if granted, _ := ports.SessionPorts(tc.Identity.SessionID); granted {
			t.Fatal("once approval became a chat grant")
		}
	}
	if hits[0].Load() != 5 || hits[1].Load() != 1 {
		t.Fatalf("receiver hits %d, %d", hits[0].Load(), hits[1].Load())
	}
}

func profileInvoker(t *testing.T, rt execution.Runtime, tc tools.ToolContext) func(context.Context, map[string]any) (string, error) {
	fixture := pycommandfixture.Bind(t, rt.Host.Commands, tc.Identity.SessionID)
	return func(ctx context.Context, args map[string]any) (string, error) {
		return fixture.Invoke(t, ctx, "command", args, func(ctx context.Context, args map[string]any, prepared tools.ToolContext) (string, error) {
			current := tc
			current.Identity.ToolCallID = prepared.Identity.ToolCallID
			current.Invocation = prepared.Invocation
			current.Host = prepared.Host
			return rt.Host.Executor.Invoke(ctx, "command", args, current)
		})
	}
}
