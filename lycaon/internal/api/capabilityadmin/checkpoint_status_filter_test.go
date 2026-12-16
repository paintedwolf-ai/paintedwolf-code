package capabilityadmin_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/lycaon/lycaon/internal/api/contractfixture"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

// The checkpoint list reads only pending checkpoints. Every other declared
// status, and any undeclared value, is refused as a query error that names
// the status parameter and leaves the pending checkpoint in place.
func TestCheckpointListAdmitsOnlyThePendingStatus(t *testing.T) {
	server, checkpoints, session := contractfixture.NewCheckpointHandlerFixture(t)
	pending, err := contractfixture.RequestExplicitAPIApprovalCheckpoint(t, checkpoints, hitl.CheckpointRequest{
		SessionID: session.ID, Kind: wire.CheckpointKindToolApproval,
		ProposedAction: &hitl.ProposedAction{Invocation: hitl.ActionInvocation{Tool: "command"}},
	})
	testutil.FailErr(t, "open checkpoint", err)
	list := func(status string) *httptest.ResponseRecorder {
		target := "/v1/sessions/" + session.ID + "/checkpoints"
		if status != "" {
			target += "?status=" + url.QueryEscape(status)
		}
		resp := httptest.NewRecorder()
		server.ServeHTTP(resp, contractfixture.NewAuthedRequest(http.MethodGet, target, nil))
		return resp
	}
	listed := func(status string) {
		t.Helper()
		resp := list(status)
		var out wire.CheckpointListResponse
		testutil.FailErr(t, "decode checkpoint list", json.Unmarshal(resp.Body.Bytes(), &out))
		if resp.Code != http.StatusOK || len(out.Checkpoints) != 1 || out.Checkpoints[0].ID != pending.CheckpointID {
			t.Fatalf("status %q listed %d %s, want the one pending checkpoint", status, resp.Code, resp.Body.String())
		}
	}
	refused := []string{"unknown", "PENDING", "pending,approved"}
	for _, status := range wire.AllCheckpointStatusValues() {
		if status == wire.CheckpointStatusPending {
			listed(string(status))
			continue
		}
		refused = append(refused, string(status))
	}
	for _, status := range refused {
		resp := list(status)
		var failure wire.ErrorResponse
		testutil.FailErr(t, "decode refusal", json.Unmarshal(resp.Body.Bytes(), &failure))
		if resp.Code != wire.ApiErrorCodeInvalidQuery.HTTPStatus() || failure.Code != wire.ApiErrorCodeInvalidQuery || failure.Details["param"] != "status" {
			t.Errorf("status %q answered %d %s, want an invalid status query", status, resp.Code, resp.Body.String())
		}
	}
	listed("")
}
