package decisions

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordcommits"
	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/visual"
	"github.com/lycaon/lycaon/pkg/api"
)

const (
	firstImage  = "11111111-1111-4111-8111-111111111111"
	secondImage = "22222222-2222-4222-8222-222222222222"
	otherImage  = "33333333-3333-4333-8333-333333333333"
)

// knownImages are the images of one chat, by their type.
type knownImages struct {
	visual.Store
	root  string
	mimes map[string]string
}

func (k knownImages) Resolve(_ context.Context, root, id string) visual.Resolution {
	if root != k.root {
		return visual.Absent(visual.AbsenceForeign)
	}
	if mime, ok := k.mimes[id]; ok {
		return visual.Present(api.VisualArtifact{ID: id, Mime: mime}, []byte("image"))
	}
	return visual.Absent(visual.AbsenceUnknown)
}

var workerCall = tools.InvocationIdentity{SessionID: "child", ParentSessionID: "parent", RootSessionID: "parent", WorkerJobID: "job"}

func prepareQuestion(t *testing.T, caller tools.InvocationIdentity, values map[string]any) (api.WorkerDecisionRequest, *recordrelations.RequestRefusedError) {
	t.Helper()
	p := RequestPreparer{
		Artifacts: knownImages{root: "parent", mimes: map[string]string{firstImage: "image/png", secondImage: "image/webp", otherImage: "application/zip"}},
		Tool:      tools.ToolContext{Identity: caller},
	}
	out, err := p.Prepare(t.Context(), recordcommits.Commit{}, []recordrelations.WriteRequest{{
		Relation: recordrelations.DecisionRequests, Op: recordrelations.RequestInsert, Values: values,
	}})
	if refused, ok := errors.AsType[*recordrelations.RequestRefusedError](err); ok {
		return api.WorkerDecisionRequest{}, refused
	}
	testutil.FailErr(t, "prepare", err)
	var d api.WorkerDecisionRequest
	testutil.FailErr(t, "decode", json.Unmarshal(out[0], &d))
	return d, nil
}

// A question keeps what the worker wrote: its class, or a decision without one,
// its options without the blank ones, and its images in their order.
func TestAQuestionIsPreparedAsWritten(t *testing.T) {
	d, refused := prepareQuestion(t, workerCall, map[string]any{
		"question": " Which layout? ", "options": `["left","  ","right"]`, "blocker_class": "sandbox",
		"artifacts": `["` + firstImage + `","` + secondImage + `"]`,
	})
	if refused != nil {
		t.Fatal(refused)
	}
	if d.Question != "Which layout?" || d.BlockerClass != api.WorkerBlockerSandbox || d.ChildSessionID != "child" || d.WorkerID != "job" ||
		!slices.Equal(d.Options, []string{"left", "right"}) || d.ArtifactID != "" || !slices.Equal(d.ArtifactIDs, []string{firstImage, secondImage}) {
		t.Errorf("prepared %+v", d)
	}
	d, refused = prepareQuestion(t, workerCall, map[string]any{"question": "Which encoding?", "artifacts": `["` + firstImage + `"]`})
	if refused != nil {
		t.Fatal(refused)
	}
	if d.BlockerClass != api.WorkerBlockerDecision || len(d.Options) != 0 || d.ArtifactID != firstImage || len(d.ArtifactIDs) != 0 {
		t.Errorf("prepared %+v", d)
	}
}

func TestAQuestionThatCannotBeAskedIsRefused(t *testing.T) {
	noJob := workerCall
	noJob.WorkerJobID = ""
	images := func(list string) map[string]any { return map[string]any{"question": "q", "artifacts": list} }
	for name, c := range map[string]struct {
		caller tools.InvocationIdentity
		values map[string]any
		code   policycode.Code
		data   map[string]any
	}{
		"no coordinator":  {tools.InvocationIdentity{SessionID: "chat"}, map[string]any{"question": "q"}, policycode.RequestDecisionAddressedSession, nil},
		"no job":          {noJob, map[string]any{"question": "q"}, policycode.RequestDecisionAddressedSession, nil},
		"no question":     {workerCall, map[string]any{}, policycode.ToolArgsInvalid, map[string]any{"field": "question"}},
		"one option":      {workerCall, map[string]any{"question": "q", "options": `["a"]`}, policycode.ToolArgsInvalid, map[string]any{"field": "options"}},
		"options no list": {workerCall, map[string]any{"question": "q", "options": `"a"`}, policycode.ToolArgsInvalid, map[string]any{"field": "options"}},
		"images no list":  {workerCall, images(`"bad"`), policycode.ToolArgsInvalid, map[string]any{"field": "artifacts"}},
		"empty image":     {workerCall, images(`["` + firstImage + `",""]`), policycode.RequestDecisionArtifactShape, map[string]any{"reason": "uuid_required"}},
		"no image ID":     {workerCall, images(`["bad"]`), policycode.RequestDecisionArtifactShape, map[string]any{"reason": "uuid_required"}},
		"image twice":     {workerCall, images(`["` + firstImage + `","` + firstImage + `"]`), policycode.RequestDecisionArtifactShape, map[string]any{"reason": "distinct_required"}},
		"five images":     {workerCall, images(`["a","b","c","d","e"]`), policycode.RequestDecisionArtifactArity, map[string]any{"count": 5}},
		"unknown image":   {workerCall, images(`["44444444-4444-4444-8444-444444444444"]`), policycode.RequestDecisionArtifactNotFound, nil},
		"no picture":      {workerCall, images(`["` + otherImage + `"]`), policycode.RequestDecisionArtifactUnsupported, map[string]any{"artifact_id": otherImage}},
	} {
		t.Run(name, func(t *testing.T) {
			_, refused := prepareQuestion(t, c.caller, c.values)
			if refused == nil || refused.Code != c.code {
				t.Fatalf("refusal %v, want %s", refused, c.code)
			}
			for key, want := range c.data {
				if refused.Data[key] != want {
					t.Errorf("%s = %v, want %v", key, refused.Data[key], want)
				}
			}
		})
	}
}
