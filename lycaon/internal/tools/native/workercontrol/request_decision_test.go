package workercontrol_test

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native"
	workertools "github.com/lycaon/lycaon/internal/tools/native/workercontrol"
	"github.com/lycaon/lycaon/pkg/api"
)

// Nothing sits above an addressed session to answer, so the refusal points at
// the user rather than parking a job that no coordinator will wake.
func TestRequestDecisionRejectsAddressedSession(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	rec := &workertools.StubDecisionRecorder{}
	testutil.FailErr(t, "register", native.RegisterRequestDecisionTool(reg, workertools.RequestDecisionDeps{Recorder: rec}))
	_, err := reg.Run(context.Background(), workertools.RequestDecisionTool, map[string]any{
		"question": "Refactor or work around?",
		"options":  []any{"refactor", "work around"},
	}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "s1"},
	})
	var reject *toolrejection.ToolReject
	if !errors.As(err, &reject) || reject.Code != policycode.RequestDecisionAddressedSession {
		t.Fatalf("err = %v want REQUEST_DECISION_ADDRESSED_SESSION", err)
	}
	if rec.Calls != 0 {
		t.Fatalf("recorder called %d times from an addressed session", rec.Calls)
	}
}

func TestRequestDecisionRecords(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	rec := &workertools.StubDecisionRecorder{DecisionID: "decision-1"}
	testutil.FailErr(t, "register", native.RegisterRequestDecisionTool(reg, workertools.RequestDecisionDeps{Recorder: rec}))
	out, err := reg.Run(context.Background(), "request_decision", map[string]any{
		"question":      "Refactor the shared type or work around it?",
		"options":       []any{"refactor", "  ", "work around"},
		"blocker_class": "sandbox",
	}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "child-1",
			ParentSessionID: "parent-1",
			WorkerJobID:     "job-1"},
	})
	testutil.FailErr(t, "run", err)
	var reply struct {
		Status       string                 `json:"status"`
		BlockerClass api.WorkerBlockerClass `json:"blocker_class"`
		Question     string                 `json:"question"`
		DecisionID   string                 `json:"decision_id"`
	}
	testutil.FailErr(t, "decode decision", json.Unmarshal([]byte(out), &reply))
	if reply.Status != "decision_requested" || reply.DecisionID != rec.DecisionID || reply.BlockerClass != rec.Request.BlockerClass || reply.Question != rec.Request.Question {
		t.Fatalf("reply %+v does not describe the recorded decision %+v", reply, rec.Request)
	}
	if rec.Calls != 1 || rec.Request.ChildSessionID != "child-1" || len(rec.Request.Options) != 2 || rec.Request.BlockerClass != api.WorkerBlockerSandbox {
		t.Fatalf("recorder = %+v", rec)
	}

	// Ordered comparison artifacts reach both the recorder and the JSON reply.
	const first = "11111111-1111-4111-8111-111111111111"
	const second = "22222222-2222-4222-8222-222222222222"
	wantIDs := []string{first, second}
	cmpReg := tools.NewDefaultRegistry()
	cmpRec := &workertools.StubDecisionRecorder{}
	cmpStore := workertools.StubVisualStore{
		Root:  "parent-1",
		Items: map[string]string{first: "image/png", second: "image/webp"},
	}
	testutil.FailErr(t, "register with artifacts", native.RegisterRequestDecisionTool(cmpReg, workertools.RequestDecisionDeps{
		Recorder:  cmpRec,
		Artifacts: cmpStore,
	}))
	cmpOut, err := cmpReg.Run(context.Background(), workertools.RequestDecisionTool, map[string]any{
		"question":     "Which layout?",
		"options":      []any{"left", "right"},
		"artifact_ids": []any{first, second},
	}, tools.ToolContext{
		Identity: tools.InvocationIdentity{
			SessionID:       "child-1",
			ParentSessionID: "parent-1",
			RootSessionID:   "parent-1",
			WorkerJobID:     "job-1",
		},
	})
	testutil.FailErr(t, "run with comparison artifacts", err)
	if cmpRec.Calls != 1 || cmpRec.Request.ArtifactID != "" || !slices.Equal(cmpRec.Request.ArtifactIDs, wantIDs) {
		t.Fatalf("comparison recorder = %+v, want ArtifactIDs=%v", cmpRec, wantIDs)
	}
	var cmpReply struct {
		ArtifactID  string   `json:"artifact_id"`
		ArtifactIDs []string `json:"artifact_ids"`
	}
	testutil.FailErr(t, "decode comparison reply", json.Unmarshal([]byte(cmpOut), &cmpReply))
	if cmpReply.ArtifactID != "" || !slices.Equal(cmpReply.ArtifactIDs, wantIDs) {
		t.Fatalf("comparison reply = %+v, want artifact_ids=%v", cmpReply, wantIDs)
	}
}

func TestRequestDecisionDefaultsBlockerClass(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	rec := &workertools.StubDecisionRecorder{}
	testutil.FailErr(t, "register", native.RegisterRequestDecisionTool(reg, workertools.RequestDecisionDeps{Recorder: rec}))
	_, err := reg.Run(context.Background(), "request_decision", map[string]any{
		"question": "q",
		"options":  []any{"a", "b"},
	}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "child-1",
			ParentSessionID: "parent-1",
			WorkerJobID:     "job-1"},
	})
	testutil.FailErr(t, "run", err)
	if rec.Request.BlockerClass != api.WorkerBlockerDecision {
		t.Fatalf("blockerClass = %q", rec.Request.BlockerClass)
	}
}

func TestRequestDecisionValidation(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	testutil.FailErr(t, "register", native.RegisterRequestDecisionTool(reg, workertools.RequestDecisionDeps{Recorder: &workertools.StubDecisionRecorder{}}))
	cases := []struct {
		name string
		args map[string]any
		tctx tools.ToolContext
		want string
	}{
		{"missing question", map[string]any{"options": []any{"a", "b"}}, tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "c",
				ParentSessionID: "p",
				WorkerJobID:     "j"},
		}, "question"},
		{"too few options", map[string]any{"question": "q", "options": []any{"a"}}, tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "c",
				ParentSessionID: "p",
				WorkerJobID:     "j"},
		}, "options"},
		{"bad blocker", map[string]any{"question": "q", "options": []any{"a", "b"}, "blocker_class": "npm"}, tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "c",
				ParentSessionID: "p",
				WorkerJobID:     "j"},
		}, "blocker_class"},
		{"missing worker job", map[string]any{"question": "q", "options": []any{"a", "b"}}, tools.ToolContext{
			Identity: tools.InvocationIdentity{SessionID: "c",
				ParentSessionID: "p"},
		}, "worker job"},
	}
	for _, tc := range cases {
		_, err := reg.Run(context.Background(), "request_decision", tc.args, tc.tctx)
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Fatalf("%s: err = %v want contains %q", tc.name, err, tc.want)
		}
	}
}

func TestDecisionAttachmentsCannotDisappearDuringParsing(t *testing.T) {
	const (
		first  = "11111111-1111-4111-8111-111111111111"
		second = "22222222-2222-4222-8222-222222222222"
		third  = "33333333-3333-4333-8333-333333333333"
		fourth = "44444444-4444-4444-8444-444444444444"
		fifth  = "55555555-5555-4555-8555-555555555555"
	)
	store := workertools.StubVisualStore{
		Root:  "parent",
		Items: map[string]string{first: "image/png", second: "image/png"},
	}
	cases := []struct {
		name       string
		attachment map[string]any
		wantCode   policycode.Code
		wantCount  int
	}{
		{"nil artifact_id", map[string]any{"artifact_id": nil}, policycode.RequestDecisionArtifactShape, 0},
		{"empty artifact_id", map[string]any{"artifact_id": ""}, policycode.RequestDecisionArtifactShape, 0},
		{"numeric artifact_id", map[string]any{"artifact_id": 42}, policycode.RequestDecisionArtifactShape, 0},
		{"nil artifact_ids", map[string]any{"artifact_ids": nil}, policycode.RequestDecisionArtifactShape, 0},
		{"string artifact_ids", map[string]any{"artifact_ids": "bad"}, policycode.RequestDecisionArtifactShape, 0},
		{"zero artifact_ids", map[string]any{"artifact_ids": []any{}}, policycode.RequestDecisionArtifactArity, 0},
		{"one artifact_id in list", map[string]any{"artifact_ids": []any{first}}, policycode.RequestDecisionArtifactArity, 1},
		{"five artifact_ids", map[string]any{"artifact_ids": []any{first, second, third, fourth, fifth}}, policycode.RequestDecisionArtifactArity, 5},
		{"non-string element", map[string]any{"artifact_ids": []any{first, 42}}, policycode.RequestDecisionArtifactShape, 0},
		{"empty element", map[string]any{"artifact_ids": []any{first, ""}}, policycode.RequestDecisionArtifactShape, 0},
		{"malformed uuid element", map[string]any{"artifact_ids": []any{first, "bad"}}, policycode.RequestDecisionArtifactShape, 0},
		{"duplicate uuid element", map[string]any{"artifact_ids": []any{first, first}}, policycode.RequestDecisionArtifactShape, 0},
		{"both artifact_id and artifact_ids", map[string]any{"artifact_id": first, "artifact_ids": []any{}}, policycode.RequestDecisionArtifactShape, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			reg := tools.NewDefaultRegistry()
			rec := &workertools.StubDecisionRecorder{}
			testutil.FailErr(t, "register decision", native.RegisterRequestDecisionTool(reg, workertools.RequestDecisionDeps{
				Recorder:  rec,
				Artifacts: store,
			}))
			args := map[string]any{"question": "Which design?", "options": []any{"first", "second"}}
			for k, v := range tc.attachment {
				args[k] = v
			}
			_, err := reg.Run(t.Context(), workertools.RequestDecisionTool, args, tools.ToolContext{
				Identity: tools.InvocationIdentity{SessionID: "child",
					ParentSessionID: "parent",
					RootSessionID:   "parent",
					WorkerJobID:     "job"},
			})
			var reject *toolrejection.ToolReject
			if !errors.As(err, &reject) || reject.Code != tc.wantCode || rec.Calls != 0 {
				t.Fatalf("args=%v err=%v want code=%s calls=%d", tc.attachment, err, tc.wantCode, rec.Calls)
			}
			if tc.wantCode == policycode.RequestDecisionArtifactArity && reject.Data["count"] != tc.wantCount {
				t.Fatalf("arity count = %v, want %d", reject.Data["count"], tc.wantCount)
			}
		})
	}

	// Valid pair control succeeds and records both IDs in order.
	reg := tools.NewDefaultRegistry()
	rec := &workertools.StubDecisionRecorder{}
	testutil.FailErr(t, "register valid pair", native.RegisterRequestDecisionTool(reg, workertools.RequestDecisionDeps{
		Recorder:  rec,
		Artifacts: store,
	}))
	_, err := reg.Run(t.Context(), workertools.RequestDecisionTool, map[string]any{
		"question":     "Which design?",
		"options":      []any{"first", "second"},
		"artifact_ids": []any{first, second},
	}, tools.ToolContext{
		Identity: tools.InvocationIdentity{SessionID: "child", ParentSessionID: "parent", RootSessionID: "parent", WorkerJobID: "job"},
	})
	testutil.FailErr(t, "valid pair control", err)
	if rec.Calls != 1 || !slices.Equal(rec.Request.ArtifactIDs, []string{first, second}) {
		t.Fatalf("valid pair recorder = %+v", rec)
	}
}

// No options asks an open question; the request records with none.
func TestRequestDecisionRecordsOpenQuestion(t *testing.T) {
	reg := tools.NewDefaultRegistry()
	rec := &workertools.StubDecisionRecorder{DecisionID: "dec-accepted-1"}
	testutil.FailErr(t, "register", native.RegisterRequestDecisionTool(reg, workertools.RequestDecisionDeps{Recorder: rec}))
	out, err := reg.Run(context.Background(), workertools.RequestDecisionTool, map[string]any{"question": "Which encoding does the caller expect?"},
		tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: "child-1", ParentSessionID: "parent-1", WorkerJobID: "job-1"}})
	testutil.FailErr(t, "open question", err)
	if rec.Calls != 1 || len(rec.Request.Options) != 0 || rec.Request.Question != "Which encoding does the caller expect?" {
		t.Fatalf("recorded %+v (%d calls)", rec.Request, rec.Calls)
	}
	var reply api.WorkerDecisionRequest
	testutil.FailErr(t, "decode open question", json.Unmarshal([]byte(out), &reply))
	if reply.DecisionID != rec.DecisionID || reply.Question != rec.Request.Question || len(reply.Options) != 0 {
		t.Fatalf("open question reply = %+v, want recorded question %s without options", reply, rec.DecisionID)
	}
}
