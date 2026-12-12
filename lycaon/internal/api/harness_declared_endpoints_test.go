package api

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store/storetest"
	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

func TestHarnessDeclaredEndpointsPersistAsOneAnswerableDestinationSet(t *testing.T) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	sessions := storetest.New(t)
	projects := project.NewSQLRegistry(sessions.DB())
	p, err := projects.Create(t.Context(), project.CreateParams{Draft: true, Name: "Endpoint review"})
	testutil.FailErr(t, "create project", err)
	deps := requiredTestDeps(t, Dependencies{Core: CoreDependencies{Projects: projects, Store: sessions}})
	server := NewServer(deps, nil, "harness-test-token")
	for _, tc := range []struct {
		name        string
		hosts, want []string
	}{
		{"one unique destination", []string{" A.example ", "a.example"}, []string{"a.example"}},
		{"multiple destinations", []string{"b.example", "A.example", "b.example"}, []string{"a.example", "b.example"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chat, err := sessions.Sessions.Create(t.Context(), wire.CreateSessionRequest{}, p.ID)
			testutil.FailErr(t, "create chat", err)
			body, err := json.Marshal(harnessToolApprovalReq{SessionID: chat.ID, DeclaredHosts: tc.hosts})
			testutil.FailErr(t, "encode request", err)
			posted := manualHarnessRequest(server, http.MethodPost, "/harness/checkpoints/tool_approval", string(body), true)
			if posted.Code != http.StatusOK {
				t.Fatalf("inject: %d %s", posted.Code, posted.Body.String())
			}
			var created struct {
				ID   string `json:"checkpoint_id"`
				Call string `json:"tool_call_id"`
			}
			testutil.FailErr(t, "decode injected identity", json.Unmarshal(posted.Body.Bytes(), &created))
			listed := manualHarnessRequest(server, http.MethodGet, "/v1/sessions/"+chat.ID+"/checkpoints?kind=tool_approval", "", true)
			if listed.Code != http.StatusOK {
				t.Fatalf("list: %d %s", listed.Code, listed.Body.String())
			}
			var list wire.CheckpointListResponse
			testutil.FailErr(t, "decode checkpoints", json.Unmarshal(listed.Body.Bytes(), &list))
			if len(list.Checkpoints) != 1 || created.ID == "" || list.Checkpoints[0].ID != created.ID {
				t.Fatalf("expected only checkpoint %q, got %+v", created.ID, list.Checkpoints)
			}
			approval := list.Checkpoints[0].ToolApproval
			if approval == nil || created.Call == "" || approval.ToolCallID != created.Call {
				t.Fatalf("missing approval for call %q", created.Call)
			}
			plan := approval.Plan
			if plan.Stage != wire.ApprovalPlanStagePreDial || plan.Subject.Kind != wire.ApprovalSubjectKindDestinationSet ||
				len(plan.Subject.Targets) != len(tc.want) || plan.ActionDigest == "" || plan.RecommendedOptionID == "" {
				t.Fatalf("incomplete destination review: %+v", plan)
			}
			for i, target := range plan.Subject.Targets {
				if target.Kind != "destination" || target.Label != tc.want[i] {
					t.Fatalf("target %d = %+v, want %s", i, target, tc.want[i])
				}
			}
		})
	}
}
