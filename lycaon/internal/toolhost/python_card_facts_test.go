package toolhost

import (
	"testing"

	"github.com/lycaon/lycaon/internal/portablepython"
	"github.com/lycaon/lycaon/internal/pythonadmission"
	"github.com/lycaon/lycaon/internal/pythondocuments"
	"github.com/lycaon/lycaon/internal/pythonruntime"
	"github.com/lycaon/lycaon/internal/tools"
	"github.com/lycaon/lycaon/internal/tools/native/command"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestStatePythonCardFactsOutcomes(t *testing.T) {
	t.Parallel()

	findFact := func(facts []api.ActionFact, kind api.ActionFactKind) (api.ActionFact, bool) {
		for _, f := range facts {
			if f.Kind == kind {
				return f, true
			}
		}
		return api.ActionFact{}, false
	}

	t.Run("exit 0", func(t *testing.T) {
		t.Parallel()
		out := &tools.ToolInvocationOut{}
		statePythonCardFactsWithCode(out, &portablepython.ToolResponse{ExitCode: 0, CleanCompletion: true}, "")
		f, ok := findFact(out.CardFacts, api.ActionFactResult)
		if !ok || f.Outcome != "passed" || f.ExitCode == nil || *f.ExitCode != 0 {
			t.Fatalf("exit 0 card facts = %+v", out.CardFacts)
		}
	})

	t.Run("nonzero exit", func(t *testing.T) {
		t.Parallel()
		out := &tools.ToolInvocationOut{}
		statePythonCardFactsWithCode(out, &portablepython.ToolResponse{ExitCode: 1}, "")
		f, ok := findFact(out.CardFacts, api.ActionFactResult)
		if !ok || f.Outcome != "failed" || f.ExitCode == nil || *f.ExitCode != 1 {
			t.Fatalf("nonzero exit card facts = %+v", out.CardFacts)
		}
	})

	t.Run("stopped by host", func(t *testing.T) {
		t.Parallel()
		out := &tools.ToolInvocationOut{}
		statePythonCardFactsWithCode(out, &portablepython.ToolResponse{
			ExitCode: 1,
			Stop:     &pythonruntime.TerminalStop{Code: pythonruntime.StopWorkLimitExceeded},
		}, "")
		rf, ok := findFact(out.CardFacts, api.ActionFactResult)
		if !ok || rf.Outcome != "failed" || rf.ExitCode != nil {
			t.Fatalf("host stop result fact = %+v", out.CardFacts)
		}
		sf, ok := findFact(out.CardFacts, api.ActionFactStoppedBy)
		if !ok || sf.By != "host_stop" || sf.Code != string(pythonruntime.StopWorkLimitExceeded) {
			t.Fatalf("host stop stopped_by fact = %+v", out.CardFacts)
		}
	})

	t.Run("cancelled", func(t *testing.T) {
		t.Parallel()
		out := &tools.ToolInvocationOut{}
		statePythonCardFactsWithCode(out, &portablepython.ToolResponse{
			ExitCode: 1,
			Stop:     &pythonruntime.TerminalStop{Code: pythonruntime.StopCancelled},
		}, "")
		rf, ok := findFact(out.CardFacts, api.ActionFactResult)
		if !ok || rf.Outcome != "interrupted" || rf.ExitCode != nil {
			t.Fatalf("cancelled result fact = %+v", out.CardFacts)
		}
		if _, hasStop := findFact(out.CardFacts, api.ActionFactStoppedBy); hasStop {
			t.Fatalf("cancelled should not state stopped_by: %+v", out.CardFacts)
		}
	})

	t.Run("preview server started", func(t *testing.T) {
		t.Parallel()
		out := &tools.ToolInvocationOut{}
		statePythonCardFactsWithCode(out, &portablepython.ToolResponse{
			ExitCode:        0,
			CleanCompletion: true,
			PreviewRecord:   &pythonadmission.PreviewListenerRecord{JobID: "prev-1", Address: "127.0.0.1:8000", Active: true},
		}, "")
		rf, ok := findFact(out.CardFacts, api.ActionFactResult)
		if !ok || rf.Outcome != "completed" || rf.ExitCode != nil {
			t.Fatalf("preview server result fact = %+v", out.CardFacts)
		}
	})

	t.Run("non-clean settlement with exit 0 fails and retains landed file count", func(t *testing.T) {
		t.Parallel()
		docLog := pythondocuments.NewEvidenceLog()
		rev := pythondocuments.DocumentRevision{RootID: "root-1", DiskSHA256: "abc"}
		docLog.RecordPublication(pythondocuments.PublicationRecord{
			OperationID:       "pub-ok",
			Operation:         "write",
			Target:            pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: "landed.txt"},
			CommittedRevision: &rev,
		})
		docLog.RecordPublication(pythondocuments.PublicationRecord{
			OperationID: "pub-fail",
			Operation:   "write",
			Target:      pythonruntime.CanonicalTarget{Namespace: pythonruntime.NamespaceWorkspace, RootID: "root-1", RelPath: "failed.txt"},
		})
		out := &tools.ToolInvocationOut{}
		statePythonCardFactsWithCode(out, &portablepython.ToolResponse{
			ExitCode:         0,
			CleanCompletion:  false,
			DocumentEvidence: docLog,
		}, "")
		rf, ok := findFact(out.CardFacts, api.ActionFactResult)
		if !ok || rf.Outcome != "failed" || rf.ExitCode != nil {
			t.Fatalf("non-clean settlement result fact = %+v", out.CardFacts)
		}
		cf, ok := findFact(out.CardFacts, api.ActionFactChanged)
		if !ok || cf.Files != 1 {
			t.Fatalf("non-clean settlement changed fact = %+v (want 1)", out.CardFacts)
		}
	})

	t.Run("refused before Python ran states no card facts", func(t *testing.T) {
		t.Parallel()
		runner := &PortablePythonRunner{}
		out := &tools.ToolInvocationOut{}
		var tc tools.ToolContext
		tc.Effects.Out = out
		if _, err := runner.ExecuteCommand(t.Context(), command.PythonExecutionRequest{ToolCtx: tc, Mode: pythonruntime.ModeCode, Code: "print(1)"}); err == nil {
			t.Fatal("expected refusal without the service")
		}
		if len(out.CardFacts) != 0 {
			t.Fatalf("refusal before Python ran stated card facts: %+v", out.CardFacts)
		}
	})
}

func TestStatePythonCardFactsChangedCount(t *testing.T) {
	t.Parallel()

	log := pythondocuments.NewEvidenceLog()
	rev := func(sha string) *pythondocuments.DocumentRevision {
		return &pythondocuments.DocumentRevision{DiskSHA256: sha}
	}
	// Duplicate writes to one file + binary PDF + partial move + mkdir + conflict.
	log.RecordPublication(pythondocuments.PublicationRecord{
		Operation: "write", Target: pythonruntime.CanonicalTarget{RootID: "ws", RelPath: "a.txt"}, CommittedRevision: rev("1"),
	})
	log.RecordPublication(pythondocuments.PublicationRecord{
		Operation: "write", Target: pythonruntime.CanonicalTarget{RootID: "ws", RelPath: "a.txt"}, CommittedRevision: rev("2"),
	})
	log.RecordPublication(pythondocuments.PublicationRecord{
		Operation: "create", Target: pythonruntime.CanonicalTarget{RootID: "ws", RelPath: "chart.pdf"}, CommittedRevision: rev("pdf"),
	})
	log.RecordPublication(pythondocuments.PublicationRecord{
		Operation: "mkdir", IsDir: true, Target: pythonruntime.CanonicalTarget{RootID: "ws", RelPath: "out"}, CommittedRevision: rev("dir"),
	})
	log.RecordPublication(pythondocuments.PublicationRecord{
		Operation: "write", Target: pythonruntime.CanonicalTarget{RootID: "ws", RelPath: "stale.txt"},
		Conflict: &pythonruntime.RevisionConflict{ExpectedRevision: "1", ActualRevision: "2"},
	})

	out := &tools.ToolInvocationOut{}
	statePythonCardFactsWithCode(out, &portablepython.ToolResponse{
		ExitCode:         1,
		DocumentEvidence: log,
	}, "")
	var gotChanged int
	var gotOutcome string
	for _, f := range out.CardFacts {
		if f.Kind == api.ActionFactChanged {
			gotChanged = f.Files
		}
		if f.Kind == api.ActionFactResult {
			gotOutcome = f.Outcome
		}
	}
	if gotOutcome != "failed" || gotChanged != 2 {
		t.Fatalf("card facts = %+v, want outcome=failed and changed=2", out.CardFacts)
	}
}

func TestStatePythonCardFactsReceiptIDPropagation(t *testing.T) {
	t.Parallel()
	const id = "aaaaaaaa-bbbb-cccc-dddd-eeeeeeeeeeee"

	stored := &tools.ToolInvocationOut{}
	statePythonCardFactsWithCode(stored, &portablepython.ToolResponse{ExitCode: 0, ReceiptID: id}, "")
	if stored.PythonReceiptID != id {
		t.Fatalf("PythonReceiptID = %q, want %q", stored.PythonReceiptID, id)
	}

	// A22: when storing the receipt failed, ReceiptID is empty and PythonReceiptID stays empty.
	notStored := &tools.ToolInvocationOut{}
	statePythonCardFactsWithCode(notStored, &portablepython.ToolResponse{ExitCode: 0, ReceiptID: ""}, "")
	if notStored.PythonReceiptID != "" {
		t.Fatalf("PythonReceiptID = %q, want empty", notStored.PythonReceiptID)
	}
}
