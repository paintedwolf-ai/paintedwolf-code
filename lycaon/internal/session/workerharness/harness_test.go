package workerharness

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configdir"
	"github.com/lycaon/lycaon/internal/coordinator/inject"
	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/session/workercontext"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/pkg/api"
)

type preparationFixture struct {
	t          *testing.T
	call       tools.ToolContext
	messages   []api.Message
	receipts   []workercompletion.WorkerInvocationReceipt
	run        tools.SourceRunCapture
	retain     bool
	clean      bool
	inspectErr error
	runErr     error
}

func (f *preparationFixture) PromptToolProfile(context.Context, *api.Session) (string, error) {
	return "implementer", nil
}
func (f *preparationFixture) Build(_ context.Context, s *api.Session, p string, _ inject.Machine) (tools.ToolContext, error) {
	if p != "implementer" {
		f.t.Fatalf("profile=%q", p)
	}
	return tools.ToolContext{Identity: tools.InvocationIdentity{SessionID: s.ID}}, nil
}
func (f *preparationFixture) Enrich(_ context.Context, _ *api.Session, c tools.ToolContext) (tools.ToolContext, error) {
	c.Source.Roots = []projectroot.RootRef{{ID: "worker-root", Path: "/isolated/worker", IsPrimary: true}}
	return c, nil
}
func (f *preparationFixture) ActivePath(context.Context, *api.Session) (string, error) {
	return "/isolated/worker", nil
}
func (f *preparationFixture) Run(_ context.Context, name string, args map[string]any, c tools.ToolContext) (string, error) {
	f.call = c
	if c.Identity.WorkerJobID != "job" || c.Identity.ToolCallID == "" || c.Identity.MessageID == "" || c.ActiveRootPath() != "/isolated/worker" || c.Effects.Out == nil {
		f.t.Fatalf("unbound invocation=%+v", c)
	}
	if f.runErr != nil {
		return "", f.runErr
	}
	if name == "verify" {
		if args["command"] != "check" {
			f.t.Fatalf("command=%v", args)
		}
		c.Effects.Out.SourceRun = &f.run
	} else if name != "command" || args["command"] != `cat "material.txt"` {
		f.t.Fatalf("unexpected invocation %s %v", name, args)
	}
	return "observed material", nil
}
func (f *preparationFixture) ScreenSessionText(_ context.Context, sessionID, text string) string {
	if sessionID != "child" {
		f.t.Fatalf("screening in %s", sessionID)
	}
	return strings.ReplaceAll(text, "observed", "screened")
}
func (f *preparationFixture) CommitEvidenceToolOutput(_ context.Context, id, root, name string, args map[string]any, output evidence.ToolOutput, artifactID string, check evidence.DeliveryCheck) (string, string, error) {
	content := output.Body
	if id != "child" || root != "/isolated/worker" || name != "read" || args["path"] != "material.txt" || content != "screened material" || artifactID != "" {
		f.t.Fatalf("unbound evidence: %s %s %s %v %s", id, root, name, args, content)
	}
	return "evidence:retained", "retained material", nil
}
func (f *preparationFixture) Append(_ context.Context, id string, msgs ...api.Message) error {
	if id != "child" {
		f.t.Fatalf("session=%s", id)
	}
	f.messages = append(f.messages, msgs...)
	return nil
}
func (f *preparationFixture) RecordSourceRunEvidence(ctx context.Context, id string, s *api.Session, name string, r tools.SourceRunCapture) {
	if id != s.ID || name != "verify" || workercontext.Job(ctx) != f.call.Identity.WorkerJobID {
		f.t.Fatalf("verification association %s %+v %s", id, s, name)
	}
	if f.retain {
		f.receipts = []workercompletion.WorkerInvocationReceipt{{ID: "receipt", CheckID: r.CheckID, IsCheck: r.IsCheck, Tool: "verify", Status: api.InvocationStatusCompleted, Verdict: string(r.Verdict), SourceRevision: r.SourceRevision, SourceRootDigest: r.SourceRootDigest}}
	}
}
func (f *preparationFixture) WorkerSourceRuns(context.Context, string) ([]workercompletion.WorkerInvocationReceipt, error) {
	return f.receipts, nil
}
func (f *preparationFixture) SourceVerifyCommand(context.Context, string) string { return "" }
func (f *preparationFixture) WorkerRevision(context.Context, *api.WorkerTask) workercompletion.SourceRevision {
	return workercompletion.SourceRevision{Revision: "revision", RootDigest: "root"}
}
func (f *preparationFixture) service() *Service {
	return New(f, f, f, f, f, f, f, f, func(_ context.Context, _ *api.WorkerTask, runs []workercompletion.WorkerInvocationReceipt, _ string, r workercompletion.SourceRevision) (workercompletion.WorkerCompletionProof, error) {
		if f.inspectErr != nil {
			return workercompletion.WorkerCompletionProof{}, f.inspectErr
		}
		var entries []workercompletion.ChangedEntry
		if !f.clean {
			entries = []workercompletion.ChangedEntry{{Path: "material.txt", Kind: workercompletion.ChangedEntryKindFile}}
		}
		proof, err := workercompletion.BuildWorkerCompletionProofWithEntries(nil, entries, nil, r)
		return proof.WithSourceRuns(runs), err
	})
}

func TestReadRetainsLinkedWorkerEvidence(t *testing.T) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	f := &preparationFixture{t: t}
	handle, content, err := f.service().Read(t.Context(), &api.Session{ID: "child"}, &api.WorkerTask{ID: "job"}, "material.txt")
	if err != nil {
		t.Fatalf("read worker material: %v", err)
	}
	if handle != "evidence:retained" || content != "retained material" || len(f.messages) != 2 {
		t.Fatalf("read evidence=%q %q messages=%+v", handle, content, f.messages)
	}
	call, result := f.messages[0], f.messages[1]
	if call.Role != api.MessageRoleAssistant || len(call.ToolCalls) != 1 || call.ToolCalls[0].ID != f.call.Identity.ToolCallID || result.Role != api.MessageRoleTool || result.ToolResult.AssistantMessageID != call.ID || result.ToolResult.ToolCallID != call.ToolCalls[0].ID || result.Content != content || len(result.EvidenceHandles) != 1 || result.EvidenceHandles[0] != handle {
		t.Fatalf("unlinked transcript: %+v", f.messages)
	}
}

func TestVerifyRequiresRetainedCurrentTerminalReceipt(t *testing.T) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")
	for _, clean := range []bool{false, true} {
		state := "changed"
		if clean {
			state = "clean"
		}
		for _, tc := range []struct {
			name   string
			setup  func(*preparationFixture)
			accept bool
		}{
			{"passed", func(*preparationFixture) {}, true},
			{"failed", func(f *preparationFixture) { f.run.Verdict = api.SourceVerdictFailed }, true},
			{"not retained", func(f *preparationFixture) { f.retain = false }, false},
			{"unbound", func(f *preparationFixture) { f.run.SourceRootDigest = "" }, false},
			{"stale content", func(f *preparationFixture) { f.run.SourceRootDigest = "stale" }, false},
			{"stale revision", func(f *preparationFixture) { f.run.SourceRevision = "old" }, false},
			{"inspection failed", func(f *preparationFixture) { f.inspectErr = context.Canceled }, false},
			{"different outcome", func(f *preparationFixture) {
				f.retain = false
				f.receipts = []workercompletion.WorkerInvocationReceipt{
					{CheckID: "check", Tool: "verify", IsCheck: true, Status: api.InvocationStatusCompleted, SourceRevision: "revision", SourceRootDigest: "root", Verdict: api.SourceVerdictFailed},
					{CheckID: "other", Tool: "verify", IsCheck: true, Status: api.InvocationStatusCompleted, SourceRevision: "revision", SourceRootDigest: "root", Verdict: api.SourceVerdictPassed},
				}
			}, false},
		} {
			t.Run(state+"/"+tc.name, func(t *testing.T) {
				f := &preparationFixture{t: t, retain: true, clean: clean, run: tools.SourceRunCapture{CheckID: "check", IsCheck: true, SourceRevision: "revision", SourceRootDigest: "root", Verdict: api.SourceVerdictPassed}}
				tc.setup(f)
				run, err := f.service().Verify(t.Context(), &api.Session{ID: "child"}, &api.WorkerTask{ID: "job", WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/isolated/worker"}}, "check")
				if tc.accept && (err != nil || run != &f.run) || !tc.accept && (err == nil || run != nil) {
					t.Fatalf("verify terminal receipt: %v %+v, accept %v", err, run, tc.accept)
				}
			})
		}
	}
}

type fakeInvocationRecorder struct {
	invocation.Recorder
	started   []invocation.Start
	settled   map[string]invocation.Settlement
	beginErr  error
	settleErr error
}

func (r *fakeInvocationRecorder) Begin(_ context.Context, start invocation.Start) (*api.InvocationReceipt, error) {
	r.started = append(r.started, start)
	if r.beginErr != nil {
		return nil, r.beginErr
	}
	return &api.InvocationReceipt{ID: "child-inv-1", ToolCallID: start.ToolCallID, Tool: start.ToolName, Status: api.InvocationStatusRunning}, nil
}

func (r *fakeInvocationRecorder) Settle(_ context.Context, id string, s invocation.Settlement) (*api.InvocationReceipt, error) {
	if r.settled == nil {
		r.settled = map[string]invocation.Settlement{}
	}
	r.settled[id] = s
	if r.settleErr != nil {
		return nil, r.settleErr
	}
	return &api.InvocationReceipt{ID: id, Status: s.Status}, nil
}

func TestVerifyOpensAndSettlesChildInvocationReceipt(t *testing.T) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")

	t.Run("passed", func(t *testing.T) {
		f := &preparationFixture{t: t, retain: true, run: tools.SourceRunCapture{CheckID: "check", IsCheck: true, SourceRevision: "revision", SourceRootDigest: "root", Verdict: api.SourceVerdictPassed}}
		rec := &fakeInvocationRecorder{}
		svc := f.service()
		svc.SetInvocations(rec)
		_, err := svc.Verify(t.Context(), &api.Session{ID: "child", ProjectID: "proj-1"}, &api.WorkerTask{ID: "job", WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/isolated/worker"}}, "check")
		if err != nil {
			t.Fatalf("Verify with invocation recorder failed: %v", err)
		}
		if len(rec.started) != 1 || rec.started[0].SessionID != "child" || rec.started[0].ToolName != "verify" {
			t.Fatalf("unexpected Begin calls: %+v", rec.started)
		}
		if f.call.Invocation.ID != "child-inv-1" || f.call.Invocation.SessionID != "child" {
			t.Fatalf("tool context did not receive child invocation receipt: %+v", f.call.Invocation)
		}
		st, ok := rec.settled["child-inv-1"]
		if !ok || st.Status != api.InvocationStatusCompleted || !st.Invoked || st.SourceVerdict != api.SourceVerdictPassed {
			t.Fatalf("unexpected settlement: ok=%v %+v", ok, st)
		}
	})

	t.Run("missing_source_run_settles_error", func(t *testing.T) {
		f := &preparationFixture{t: t, retain: true, run: tools.SourceRunCapture{CheckID: "", IsCheck: false}}
		rec := &fakeInvocationRecorder{}
		svc := f.service()
		svc.SetInvocations(rec)
		_, err := svc.Verify(t.Context(), &api.Session{ID: "child", ProjectID: "proj-1"}, &api.WorkerTask{ID: "job", WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/isolated/worker"}}, "check")
		if err == nil {
			t.Fatal("expected error for missing source-bound terminal receipt")
		}
		st, ok := rec.settled["child-inv-1"]
		if !ok || st.Status != api.InvocationStatusError {
			t.Fatalf("expected error settlement on missing source run, got ok=%v %+v", ok, st)
		}
	})

	t.Run("settlement_failure_surfaced", func(t *testing.T) {
		f := &preparationFixture{t: t, retain: true, run: tools.SourceRunCapture{CheckID: "check", IsCheck: true, SourceRevision: "revision", SourceRootDigest: "root", Verdict: api.SourceVerdictPassed}}
		rec := &fakeInvocationRecorder{settleErr: context.DeadlineExceeded}
		svc := f.service()
		svc.SetInvocations(rec)
		_, err := svc.Verify(t.Context(), &api.Session{ID: "child", ProjectID: "proj-1"}, &api.WorkerTask{ID: "job", WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/isolated/worker"}}, "check")
		if err == nil || !strings.Contains(err.Error(), "settle child verification receipt") {
			t.Fatalf("expected surfaced settlement error, got %v", err)
		}
	})

	t.Run("canceled_context_settles_interrupted", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		f := &preparationFixture{t: t, runErr: context.Canceled}
		rec := &fakeInvocationRecorder{}
		svc := f.service()
		svc.SetInvocations(rec)
		_, err := svc.Verify(ctx, &api.Session{ID: "child", ProjectID: "proj-1"}, &api.WorkerTask{ID: "job", WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/isolated/worker"}}, "check")
		if err == nil {
			t.Fatal("expected error for canceled context")
		}
		st, ok := rec.settled["child-inv-1"]
		if !ok || st.Status != api.InvocationStatusInterrupted || st.EvidenceKind != "interrupted" || st.Failure == nil || st.Failure.Code != "TOOL_OWNER_INTERRUPTED" {
			t.Fatalf("unexpected interrupted settlement: ok=%v %+v", ok, st)
		}
	})

	t.Run("begin_error_propagates", func(t *testing.T) {
		f := &preparationFixture{t: t}
		rec := &fakeInvocationRecorder{beginErr: context.DeadlineExceeded}
		svc := f.service()
		svc.SetInvocations(rec)
		if _, err := svc.Verify(t.Context(), &api.Session{ID: "child", ProjectID: "proj-1"}, &api.WorkerTask{ID: "job", WorkerFolders: api.WorkerFolders{WorkspaceRoot: "/isolated/worker"}}, "check"); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected Begin error wrapping DeadlineExceeded, got %v", err)
		}
		if f.call.Identity.WorkerJobID != "" || len(rec.settled) != 0 {
			t.Fatalf("tool ran or settled despite Begin failure: call=%+v settled=%+v", f.call, rec.settled)
		}
	})
}

func TestReadOpensAndSettlesChildInvocationReceipt(t *testing.T) {
	t.Setenv(configdir.EnvDev, "1")
	t.Setenv(configdir.EnvHarness, "1")

	t.Run("passed", func(t *testing.T) {
		f := &preparationFixture{t: t}
		rec := &fakeInvocationRecorder{}
		svc := f.service()
		svc.SetInvocations(rec)
		handle, content, err := svc.Read(t.Context(), &api.Session{ID: "child", ProjectID: "proj-1"}, &api.WorkerTask{ID: "job"}, "material.txt")
		if err != nil || handle != "evidence:retained" || content != "retained material" {
			t.Fatalf("Read with invocation recorder failed: handle=%q content=%q err=%v", handle, content, err)
		}
		if len(rec.started) != 1 || rec.started[0].SessionID != "child" || rec.started[0].ToolName != "command" {
			t.Fatalf("unexpected Begin calls: %+v", rec.started)
		}
		st, ok := rec.settled["child-inv-1"]
		if !ok || st.Status != api.InvocationStatusCompleted || st.EvidenceKind != "observation" {
			t.Fatalf("unexpected read settlement: ok=%v %+v", ok, st)
		}
	})

	t.Run("run_error_settles_error", func(t *testing.T) {
		f := &preparationFixture{t: t, runErr: context.DeadlineExceeded}
		rec := &fakeInvocationRecorder{}
		svc := f.service()
		svc.SetInvocations(rec)
		if _, _, err := svc.Read(t.Context(), &api.Session{ID: "child", ProjectID: "proj-1"}, &api.WorkerTask{ID: "job"}, "material.txt"); err == nil {
			t.Fatal("expected error from failed Read")
		}
		st, ok := rec.settled["child-inv-1"]
		if !ok || st.Status != api.InvocationStatusError || st.EvidenceKind != "error" || st.Failure == nil || st.Failure.Code != "HARNESS_READ_FAILED" {
			t.Fatalf("unexpected error settlement: ok=%v %+v", ok, st)
		}
	})

	t.Run("canceled_context_settles_interrupted", func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		f := &preparationFixture{t: t, runErr: context.Canceled}
		rec := &fakeInvocationRecorder{}
		svc := f.service()
		svc.SetInvocations(rec)
		if _, _, err := svc.Read(ctx, &api.Session{ID: "child", ProjectID: "proj-1"}, &api.WorkerTask{ID: "job"}, "material.txt"); err == nil {
			t.Fatal("expected error for canceled Read")
		}
		st, ok := rec.settled["child-inv-1"]
		if !ok || st.Status != api.InvocationStatusInterrupted || st.EvidenceKind != "interrupted" || st.Failure == nil || st.Failure.Code != "TOOL_OWNER_INTERRUPTED" {
			t.Fatalf("unexpected interrupted read settlement: ok=%v %+v", ok, st)
		}
	})

	t.Run("begin_error_propagates", func(t *testing.T) {
		f := &preparationFixture{t: t}
		rec := &fakeInvocationRecorder{beginErr: context.DeadlineExceeded}
		svc := f.service()
		svc.SetInvocations(rec)
		if _, _, err := svc.Read(t.Context(), &api.Session{ID: "child", ProjectID: "proj-1"}, &api.WorkerTask{ID: "job"}, "material.txt"); err == nil {
			t.Fatal("expected Begin error")
		}
	})

	t.Run("settlement_failure_surfaced", func(t *testing.T) {
		f := &preparationFixture{t: t}
		rec := &fakeInvocationRecorder{settleErr: context.DeadlineExceeded}
		svc := f.service()
		svc.SetInvocations(rec)
		if _, _, err := svc.Read(t.Context(), &api.Session{ID: "child", ProjectID: "proj-1"}, &api.WorkerTask{ID: "job"}, "material.txt"); err == nil || !strings.Contains(err.Error(), "settle child read receipt") {
			t.Fatalf("expected surfaced read settlement error, got %v", err)
		}
	})
}
