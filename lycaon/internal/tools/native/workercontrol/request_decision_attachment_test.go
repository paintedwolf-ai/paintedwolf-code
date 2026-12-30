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

type stubDecisionRecorder struct {
	request api.WorkerDecisionRequest
	calls   int
}

func (s *stubDecisionRecorder) Put(_ context.Context, req api.WorkerDecisionRequest) error {
	s.request = req
	s.calls++
	return nil
}

type stubVisualStore struct {
	visual.Store
	root  string
	items map[string]string
}

func (s stubVisualStore) Resolve(_ context.Context, rootSessionID, artifactID string) visual.Resolution {
	if rootSessionID != s.root {
		return visual.Absent(visual.AbsenceForeign)
	}
	if mime, ok := s.items[artifactID]; ok {
		return visual.Present(api.VisualArtifact{ID: artifactID, Mime: mime}, nil)
	}
	return visual.Absent(visual.AbsenceNotFound)
}

func TestDecisionAttachmentComparisonKeepsBothIDs(t *testing.T) {
	const first = "11111111-1111-4111-8111-111111111111"
	const second = "22222222-2222-4222-8222-222222222222"
	want := []string{first, second}
	store := stubVisualStore{
		root:  "parent-1",
		items: map[string]string{first: "image/png", second: "image/png"},
	}
	for _, raw := range []any{[]any{first, second}, []string{first, second}} {
		got, err := parseDecisionAttachment(map[string]any{"artifact_ids": raw})
		testutil.FailErr(t, "parse intended comparison", err)
		if got.Single != "" || !slices.Equal(got.Compare, want) {
			t.Fatalf("comparison changed: %+v", got)
		}

		rec := &stubDecisionRecorder{}
		handler := DecisionHandler(RequestDecisionDeps{
			Recorder:      rec,
			Artifacts:     store,
			RootSessionID: func(context.Context, string) string { return "parent-1" },
		})
		out, err := handler(t.Context(), map[string]any{
			"question":     "Which design?",
			"options":      []any{"first", "second"},
			"artifact_ids": raw,
		}, tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "child-1", ParentSessionID: "parent-1", WorkerJobID: "job-1"},
		})
		testutil.FailErr(t, "run decision handler with comparison", err)
		if rec.calls != 1 || rec.request.ArtifactID != "" || !slices.Equal(rec.request.ArtifactIDs, want) {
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
