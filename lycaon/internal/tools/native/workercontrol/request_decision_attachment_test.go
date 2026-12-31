package workercontrol

import (
	"context"
	"encoding/json"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/pkg/api"
)

type StubDecisionRecorder struct {
	// DecisionID is the identity the recorder gives the request.
	DecisionID string
	Request    api.WorkerDecisionRequest
	Calls      int
}

func (s *StubDecisionRecorder) Put(_ context.Context, req api.WorkerDecisionRequest) (api.WorkerDecisionRequest, error) {
	s.Request = req
	s.Calls++
	req.DecisionID = s.DecisionID
	return req, nil
}

type StubVisualStore struct {
	visual.Store
	Root  string
	Items map[string]string
}

func (s StubVisualStore) Resolve(_ context.Context, rootSessionID, artifactID string) visual.Resolution {
	if rootSessionID != s.Root {
		return visual.Absent(visual.AbsenceForeign)
	}
	if mime, ok := s.Items[artifactID]; ok {
		return visual.Present(api.VisualArtifact{ID: artifactID, Mime: mime}, []byte("image"))
	}
	return visual.Absent(visual.AbsenceUnknown)
}

func TestDecisionAttachmentComparisonKeepsBothIDs(t *testing.T) {
	const first = "11111111-1111-4111-8111-111111111111"
	const second = "22222222-2222-4222-8222-222222222222"
	want := []string{first, second}
	store := StubVisualStore{
		Root:  "parent-1",
		Items: map[string]string{first: "image/png", second: "image/png"},
	}
	for _, raw := range []any{[]any{first, second}, []string{first, second}} {
		got, err := parseDecisionAttachment(map[string]any{"artifact_ids": raw})
		testutil.FailErr(t, "parse intended comparison", err)
		if got.Single != "" || !slices.Equal(got.Compare, want) {
			t.Fatalf("comparison changed: %+v", got)
		}

		rec := &StubDecisionRecorder{}
		handler := DecisionHandler(RequestDecisionDeps{
			Recorder:  rec,
			Artifacts: store,
		})
		out, err := handler(t.Context(), map[string]any{
			"question":     "Which design?",
			"options":      []any{"first", "second"},
			"artifact_ids": raw,
		}, tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "child-1", ParentSessionID: "parent-1", RootSessionID: "parent-1", WorkerJobID: "job-1"},
		})
		testutil.FailErr(t, "run decision handler with comparison", err)
		if rec.Calls != 1 || rec.Request.ArtifactID != "" || !slices.Equal(rec.Request.ArtifactIDs, want) {
			t.Fatalf("recorder = %+v, want ArtifactIDs=%v", rec, want)
		}
		var reply struct {
			ArtifactID  string   `json:"artifact_id"`
			ArtifactIDs []string `json:"artifact_ids"`
		}
		testutil.FailErr(t, "decode decision reply", json.Unmarshal([]byte(out), &reply))
		if reply.ArtifactID != "" || !slices.Equal(reply.ArtifactIDs, want) {
			t.Fatalf("reply = %+v, want artifact_ids=%v", reply, want)
		}
	}
}
