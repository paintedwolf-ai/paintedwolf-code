package workercompletion_test

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/orchestration"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func fileReadRecord(handle, path, content string) evidence.Record {
	sum := sha256.Sum256([]byte(content))
	lines := strings.Split(strings.TrimSuffix(content, "\n"), "\n")
	return evidence.Record{
		Handle:     handle,
		Kind:       evidence.SourceDeliveryKind,
		Shape:      evidence.ShapeFileRegion,
		Fidelity:   evidence.FidelityStructured,
		SourceTool: toolcontract.ToolCommand,
		Path:       path,
		LineRanges: []evidence.LineRange{{Start: 1, End: len(lines)}},
		Body:       lines,
		SourceDelivery: &evidence.SourceDelivery{
			ResponseID:   "resp-" + handle,
			DeliveryID:   "del-" + handle,
			StartLine:    1,
			EndLine:      len(lines),
			LineNumbered: true,
			Source: toolcontract.SourcePin{
				SourceID:       "disk:root/" + path,
				Revision:       "rev-" + handle,
				SHA256:         hex.EncodeToString(sum[:]),
				Representation: toolcontract.UTF8SourceBytes,
			},
		},
	}
}

// Point 1: Observations from an earlier round of the same worker can be cited:
// web pages and command results stay valid from their time, an unchanged file
// passes, a changed file fails, and another worker's handles are never usable.
func TestWorkerEarlierRoundObservationsAndFileFreshness(t *testing.T) {
	dir := t.TempDir()
	const unchangedContent = "package app\n\nfunc Stable() string { return \"ok\" }\n"
	const changedOld = "package app\n\nfunc Old() string { return \"v1\" }\n"
	const changedNew = "package app\n\nfunc New() string { return \"v2\" }\n"

	if err := os.WriteFile(filepath.Join(dir, "unchanged.go"), []byte(unchangedContent), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "changed.go"), []byte(changedNew), 0o600); err != nil {
		t.Fatal(err)
	}

	round1Web := evidence.Record{
		Handle:     "web#1",
		Kind:       "web",
		Shape:      evidence.ShapeURL,
		SourceTool: "fetch_url",
		URL:        "https://example.com/round1",
		Body:       []string{"Round 1 color palette"},
	}
	round1Cmd := evidence.Record{
		Handle:     "command#1",
		Kind:       "command",
		Shape:      evidence.ShapeCommand,
		SourceTool: toolcontract.ToolCommand,
		Body:       []string{"exit 0: all checks passed"},
	}
	round1Unchanged := fileReadRecord("read#1", "unchanged.go", unchangedContent)
	round1Changed := fileReadRecord("read#2", "changed.go", changedOld)
	otherWorkerWeb := evidence.Record{
		Handle:     "other:web#9",
		Kind:       "web",
		Shape:      evidence.ShapeURL,
		SourceTool: "fetch_url",
		URL:        "https://example.com/other-worker",
		Body:       []string{"Other worker observation"},
	}
	round2Web := evidence.Record{
		Handle:     "web#2",
		Kind:       "web",
		Shape:      evidence.ShapeURL,
		SourceTool: "fetch_url",
		URL:        "https://example.com/round2",
		Body:       []string{"Round 2 typography"},
	}

	round2Ledger := evidence.AssembleLedger([]evidence.Record{round2Web})
	sessionLedger := evidence.AssembleLedger([]evidence.Record{
		round1Web, round1Cmd, round1Unchanged, round1Changed, otherWorkerWeb, round2Web,
	})

	baseInput := func(report workercompletion.WorkerCompletionReport) workercompletion.WorkerSummaryEvalInput {
		return workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
			AgentType:      orchestration.ProfileWebResearcher,
			ChildSessionID: workerTestChildSessionID,
			ProjectDir:     dir,
			Ledger:         fixedLedger{round2Ledger},
			SessionLedger:  fixedLedger{sessionLedger},
			Report:         report,
		})
	}

	// 1. Round 1 web page, command result, unchanged file, and round 2 web page all pass.
	eval, err := workercompletion.EvaluateWorkerSummary(context.Background(), baseInput(workercompletion.WorkerCompletionReport{
		LegStatus: "complete",
		Brief:     "Combined findings from round 1 and round 2.",
		CitedURLs: []string{"https://example.com/round1", "https://example.com/round2"},
		Findings: []workercompletion.WorkerFinding{
			{Evidence: "web#1", Note: "Round 1 palette"},
			{Evidence: "web#2", Note: "Round 2 typography"},
			{Evidence: "command#1", Note: "Round 1 command check"},
			{Path: "unchanged.go", Line: 3, Excerpt: `func Stable() string { return "ok" }`, Evidence: "read#1", Note: "Unchanged file from round 1"},
		},
	}))
	if err != nil {
		t.Fatalf("EvaluateWorkerSummary: %v", err)
	}
	if !eval.HintCode.IsZero() {
		t.Fatalf("expected valid earlier-round citations to pass, got %s (%v)", eval.HintCode, eval.HintData)
	}

	// 2. Changed file from round 1 is refused.
	evalChanged, err := workercompletion.EvaluateWorkerSummary(context.Background(), baseInput(workercompletion.WorkerCompletionReport{
		LegStatus: "complete",
		Brief:     "Citing a file that changed since round 1.",
		Findings: []workercompletion.WorkerFinding{
			{Path: "changed.go", Line: 3, Excerpt: `func Old() string { return "v1" }`, Evidence: "read#2", Note: "Stale file"},
		},
	}))
	if err != nil {
		t.Fatalf("EvaluateWorkerSummary(changed): %v", err)
	}
	if evalChanged.HintCode != policycode.WorkerEvidenceHandleUnknown {
		t.Fatalf("expected WORKER_EVIDENCE_HANDLE_UNKNOWN for changed file, got %s", evalChanged.HintCode)
	}

	// 3. Another worker's leg-namespaced handle is never citable.
	evalOther, err := workercompletion.EvaluateWorkerSummary(context.Background(), baseInput(workercompletion.WorkerCompletionReport{
		LegStatus: "complete",
		Brief:     "Citing another worker's handle.",
		CitedURLs: []string{"https://example.com/other-worker"},
		Findings: []workercompletion.WorkerFinding{
			{Evidence: "other:web#9", Note: "Not mine"},
		},
	}))
	if err != nil {
		t.Fatalf("EvaluateWorkerSummary(other): %v", err)
	}
	if evalOther.HintCode.IsZero() {
		t.Fatalf("expected refusal when citing another worker's handle, got accepted")
	}
}

// Point 2: A delivery row with three kinds of fault names every fault and its
// repair in one refusal.
func TestWorkerDeliveryRefusalNamesThreeFaultsAtOnce(t *testing.T) {
	roundLedger := evidence.AssembleLedger([]evidence.Record{
		{Handle: "web#1", Kind: "web", Shape: evidence.ShapeURL, SourceTool: "fetch_url", URL: "https://example.com/seen"},
	})
	eval, err := workercompletion.EvaluateWorkerSummary(context.Background(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
		AgentType:      orchestration.ProfileWebResearcher,
		MaxChars:       40,
		ChildSessionID: workerTestChildSessionID,
		Ledger:         fixedLedger{roundLedger},
		Report: workercompletion.WorkerCompletionReport{
			LegStatus: "complete",
			Brief:     "This summary is deliberately much longer than the forty character limit so it triggers length refusal.",
			CitedURLs: []string{"https://example.com/unseen-url"},
			Findings: []workercompletion.WorkerFinding{
				{Evidence: "web#99", Note: "Unknown handle"},
			},
		},
	}))
	if err != nil {
		t.Fatalf("EvaluateWorkerSummary: %v", err)
	}
	if eval.HintCode.IsZero() {
		t.Fatal("expected refusal for row with 3 faults")
	}
	feedback, err := eval.FormatFeedback(context.Background(), nil)
	if err != nil {
		t.Fatalf("FormatFeedback: %v", err)
	}
	for _, want := range []string{
		policycode.WorkerSummaryTooLong.String(),
		policycode.WorkerEvidenceHandleUnknown.String(),
		policycode.WorkerUrlNotObserved.String(),
		"web#99",
		"https://example.com/unseen-url",
	} {
		if !strings.Contains(feedback, want) {
			t.Fatalf("combined refusal missing %q:\n%s", want, feedback)
		}
	}
}
