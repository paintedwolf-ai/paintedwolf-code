package portablepython

import (
	"context"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/egressproxy"
	"github.com/lycaon/lycaon/internal/pythonruntime"
)

type panickingExecution struct {
	pythonruntime.Runtime
	began func(context.Context, string)
}

func (e panickingExecution) Execute(ctx context.Context, inv pythonruntime.Invocation) (*pythonruntime.ExecutionResult, error) {
	e.began(ctx, inv.ExecutionID)
	panic("fixture runtime failure")
}

func TestPythonRuntimePanicReleasesActionVerdict(t *testing.T) {
	const session = "cleanup-session"
	action := confine.EgressCommand{SessionID: session, ToolCallID: "cleanup-call"}
	confine.SetEgressPosture(confine.PostureAsk)
	t.Cleanup(func() { confine.SetEgressPosture(confine.PostureObserve) })
	asks := 0
	confine.SetEgressResolver(func(context.Context, confine.EgressCommand, egressproxy.Endpoint, *confine.EgressDetectionCitation) bool {
		asks++
		return asks == 1
	})
	t.Cleanup(func() { confine.SetEgressResolver(nil); confine.ForgetEgressSession(session) })
	ep, err := egressproxy.ParseHTTPEndpoint("fixture.invalid", egressproxy.TransportHTTPRequest)
	if err != nil {
		t.Fatalf("parse fixture endpoint: %v", err)
	}
	ep.RequestMethod = "GET"
	ep.RequestPath = "/"
	decide := func(ctx context.Context) bool {
		return confine.DecideAttributedEndpoint(ctx, action, ep)
	}
	svc := Service{clock: pythonruntime.NewSystemClock(), runtime: panickingExecution{began: func(ctx context.Context, id string) {
		action.ActionID = id
		first := decide(ctx)
		repeated := decide(ctx)
		if !first || !repeated || asks != 1 {
			t.Fatal("the same action did not retain its decision during the invocation")
		}
	}}}
	req := ToolRequest{ExecutionID: "fixed-action", CallID: action.ToolCallID, SessionID: session}
	req.HTTP.Tool.Identity.SessionID = session
	func() {
		defer func() {
			if recover() != "fixture runtime failure" {
				t.Fatal("fixture runtime panic did not propagate")
			}
		}()
		_, _ = svc.ExecuteTool(t.Context(), req)
	}()
	if decide(t.Context()) || asks != 2 {
		t.Fatal("a verdict survived its panicking invocation")
	}
}
