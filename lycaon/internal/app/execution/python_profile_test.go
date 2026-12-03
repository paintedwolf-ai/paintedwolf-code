package execution_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/lycaon/lycaon/internal/httpaction"
	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/session"
	"github.com/lycaon/lycaon/internal/session/approvalstate"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/pyhttpfixture"
)

func TestInstalledPythonOnlyProfileLoopbackReview(t *testing.T) {
	rt, _ := buildInstalledExecutionRuntime(t)
	tc := workspaceTC("python-only-profile", "implement", "", t.TempDir())
	tc.Turn.TurnOfferedToolNames = []string{"python"}
	ctx := sandbox.WithSessionID(t.Context(), tc.Identity.SessionID)
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load installed profiles", err)
	for i := range profiles {
		if profiles[i].ID == tc.ProfileID() {
			profiles[i].Tools = map[string]bool{"python": true}
		}
	}
	rt.Host.Boundary.SetProfileSource(func(context.Context, string) []sandbox.ToolProfile { return profiles })
	testutil.FailErr(t, "profile offers Python", rt.Host.Boundary.AssertToolAllowed(ctx, tc.ProfileID(), "python", sandbox.ToolAccessProfile))
	if rt.Host.Boundary.AssertToolAllowed(ctx, tc.ProfileID(), "http_request", sandbox.ToolAccessProfile) == nil {
		t.Fatal("profile unexpectedly offers the stand-alone HTTP tool")
	}

	var hits atomic.Int32
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()
	ports := approvalstate.NewSandboxPortGrantRuntime()
	port := uint16(srv.Listener.Addr().(*net.TCPAddr).Port)
	if !ports.GrantChat(tc.Identity.SessionID, []uint16{port}, "profile-review", "profile-checkpoint", nil) {
		t.Fatal("could not record the approved receiver")
	}
	rt.Host.Executor.Capabilities.SetLoopbackConnectGate(&session.LoopbackCheckpointBroker{Runtime: ports})
	testutil.FailErr(t, "register native HTTP", rt.Host.RegisterHTTP(httpaction.Deps{Boundary: rt.Host.Boundary}))
	rt.Host.Commands.PortablePython().SetDefaultTLS(pyhttpfixture.Authority(t, srv).TLS)
	args := map[string]any{"code": "import requests, sys; print(requests.get(sys.argv[1]).status_code)", "args": []any{srv.URL}}
	raw, err := rt.Host.Executor.Invoke(ctx, "python", args, tc)
	testutil.FailErr(t, "invoke installed Python", err)
	var response portablepython.ToolResponse
	testutil.FailErr(t, "read Python response", json.Unmarshal([]byte(raw), &response))
	if !response.CleanCompletion || strings.TrimSpace(response.Stdout) != "204" || hits.Load() != 1 {
		t.Fatalf("completed=%t requests=%d", response.CleanCompletion, hits.Load())
	}
}
