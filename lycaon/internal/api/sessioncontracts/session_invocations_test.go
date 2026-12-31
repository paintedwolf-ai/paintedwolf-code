package sessioncontracts

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	hostapi "github.com/lycaon/lycaon/internal/api"
	contractfixture "github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestListSessionInvocations(t *testing.T) {
	started := time.Date(2026, 8, 13, 12, 0, 0, 0, time.UTC)
	recorder := &contractfixture.FixedInvocationRecorder{BySession: map[string][]wire.InvocationReceipt{}}
	srv := contractfixture.NewTestServer(t, func(d *hostapi.Dependencies) { d.Core.Invocations = recorder })
	sessA := contractfixture.CreateSessionAtPathOnServer(t, srv, t.TempDir(), wire.SessionPostureBuild)
	sessB := contractfixture.CreateSessionAtPathOnServer(t, srv, t.TempDir(), wire.SessionPostureBuild)
	recorder.BySession[sessA.ID] = []wire.InvocationReceipt{
		{
			ID: "inv-a1", Tool: "read", ToolCallID: "call-a1", Owner: "filesystem",
			Lifecycle: "read_only", Status: wire.InvocationStatusCompleted,
			Evidence: wire.InvocationEvidence{Kind: "result", Ref: "message-a1"}, StartedAt: started,
		},
		{
			ID: "inv-a2", Tool: "read", ToolCallID: "call-a2", Owner: "filesystem",
			Lifecycle: "read_only", Status: wire.InvocationStatusCompleted,
			Evidence: wire.InvocationEvidence{Kind: "result", Ref: "message-a2"}, StartedAt: started.Add(time.Second),
		},
	}
	recorder.BySession[sessB.ID] = []wire.InvocationReceipt{{
		ID: "inv-b1", Tool: "write", ToolCallID: "call-b1", Owner: "filesystem",
		Lifecycle: "mutating", Status: wire.InvocationStatusCompleted,
		Evidence: wire.InvocationEvidence{Kind: "result", Ref: "message-b1"}, StartedAt: started,
	}}

	req := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/sessions/"+sessA.ID+"/invocations?limit=1", nil)
	rec := httptest.NewRecorder()
	srv.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d body = %s", rec.Code, rec.Body.String())
	}
	var page1 wire.InvocationReceiptList
	testutil.FailErr(t, "decode page 1", json.Unmarshal(rec.Body.Bytes(), &page1))
	if recorder.LastSessionID != sessA.ID || recorder.LastLimit != 1 || recorder.LastCursor != "" {
		t.Fatalf("page 1 forwarded = (%q, %q, %d), want (%q, %q, 1)", recorder.LastSessionID, recorder.LastCursor, recorder.LastLimit, sessA.ID, "")
	}
	if len(page1.Invocations) != 1 || page1.Invocations[0].ID != "inv-a1" || page1.Invocations[0].Evidence.Ref != "message-a1" || page1.NextCursor != "inv-a1" {
		t.Fatalf("page 1 = %+v", page1)
	}

	req2 := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/sessions/"+sessA.ID+"/invocations?limit=1&cursor="+page1.NextCursor, nil)
	rec2 := httptest.NewRecorder()
	srv.ServeHTTP(rec2, req2)
	if rec2.Code != http.StatusOK {
		t.Fatalf("page 2 status = %d body = %s", rec2.Code, rec2.Body.String())
	}
	var page2 wire.InvocationReceiptList
	testutil.FailErr(t, "decode page 2", json.Unmarshal(rec2.Body.Bytes(), &page2))
	if recorder.LastSessionID != sessA.ID || recorder.LastCursor != "inv-a1" || recorder.LastLimit != 1 {
		t.Fatalf("page 2 forwarded = (%q, %q, %d), want (%q, %q, 1)", recorder.LastSessionID, recorder.LastCursor, recorder.LastLimit, sessA.ID, "inv-a1")
	}
	if len(page2.Invocations) != 1 || page2.Invocations[0].ID != "inv-a2" || page2.NextCursor != "" {
		t.Fatalf("page 2 = %+v", page2)
	}

	reqB := contractfixture.NewAuthedRequest(http.MethodGet, "/v1/sessions/"+sessB.ID+"/invocations", nil)
	recB := httptest.NewRecorder()
	srv.ServeHTTP(recB, reqB)
	if recB.Code != http.StatusOK {
		t.Fatalf("session B status = %d body = %s", recB.Code, recB.Body.String())
	}
	var bodyB wire.InvocationReceiptList
	testutil.FailErr(t, "decode session B", json.Unmarshal(recB.Body.Bytes(), &bodyB))
	if recorder.LastSessionID != sessB.ID || len(bodyB.Invocations) != 1 || bodyB.Invocations[0].ID != "inv-b1" {
		t.Fatalf("session B = %+v (last session %q)", bodyB, recorder.LastSessionID)
	}
}
