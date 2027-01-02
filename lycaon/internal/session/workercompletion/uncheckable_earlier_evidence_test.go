package workercompletion_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/workercompletion"
	"github.com/lycaon/lycaon/internal/testutil"
)

type failingLedgerReader struct{ err error }

func (f failingLedgerReader) LoadLedger(context.Context, string) (evidence.Ledger, error) {
	return evidence.Ledger{}, f.err
}

// Each uncheckable or gone earlier file observation must allow an unrelated
// delivery to pass, and refuse a report that cites the file with its path and
// the specific reason. Only a store read failure returns a plain error.
func TestUncheckableAndGoneEarlierObservationsBothWays(t *testing.T) {
	type scenario struct {
		name           string
		setup          func(t *testing.T) (projectDir string, roots []projectroot.RootRef, activeRoot string, session evidence.Ledger, round evidence.Ledger, citedFinding workercompletion.WorkerFinding)
		wantFactKey    string
		wantFile       string
		wantReasonPart string
		wantGoneText   bool
	}

	okFile := "package app\n\nfunc Ok() string { return \"ok\" }\n"
	roundOK := func(dir string) evidence.Ledger {
		if dir != "" {
			testutil.FailErr(t, "write ok.go", os.WriteFile(filepath.Join(dir, "ok.go"), []byte(okFile), 0o600))
		}
		return evidence.AssembleLedger([]evidence.Record{
			{Handle: "command#9", Kind: "command", Shape: evidence.ShapeCommand, Body: []string{"exit 0"}},
		})
	}

	cases := []scenario{
		{
			name: "file grown beyond maxTreeVerifyBytes",
			setup: func(t *testing.T) (string, []projectroot.RootRef, string, evidence.Ledger, evidence.Ledger, workercompletion.WorkerFinding) {
				dir := t.TempDir()
				oversized := make([]byte, (4<<20)+64)
				for i := range oversized {
					oversized[i] = 'a'
				}
				testutil.FailErr(t, "write big.go", os.WriteFile(filepath.Join(dir, "big.go"), oversized, 0o600))
				session := evidence.AssembleLedger([]evidence.Record{fileReadRecord("read#1", "big.go", "package app\n\nfunc Big() {}\n")})
				return dir, nil, "", session, roundOK(dir), workercompletion.WorkerFinding{Path: "big.go", Evidence: "read#1", Line: 3, Excerpt: "func Big() {}"}
			},
			wantFactKey:    guidance.CitationsUncheckable,
			wantFile:       "big.go",
			wantReasonPart: "size limit",
		},
		{
			name: "file replaced by folder",
			setup: func(t *testing.T) (string, []projectroot.RootRef, string, evidence.Ledger, evidence.Ledger, workercompletion.WorkerFinding) {
				dir := t.TempDir()
				testutil.FailErr(t, "mkdir dir.go", os.Mkdir(filepath.Join(dir, "dir.go"), 0o755))
				session := evidence.AssembleLedger([]evidence.Record{fileReadRecord("read#1", "dir.go", "package app\n\nfunc Dir() {}\n")})
				return dir, nil, "", session, roundOK(dir), workercompletion.WorkerFinding{Path: "dir.go", Evidence: "read#1", Line: 3, Excerpt: "func Dir() {}"}
			},
			wantFactKey:    guidance.CitationsUncheckable,
			wantFile:       "dir.go",
			wantReasonPart: "directory",
		},
		{
			name: "file in removed scratch subfolder",
			setup: func(t *testing.T) (string, []projectroot.RootRef, string, evidence.Ledger, evidence.Ledger, workercompletion.WorkerFinding) {
				dir := t.TempDir()
				scratchDir := t.TempDir()
				session := evidence.AssembleLedger([]evidence.Record{fileReadRecord("read#1", "@scratch/sub/note.txt", "scratch note\n")})
				session.SetOwnWrites(nil, projectroot.SessionAreas{Scratch: scratchDir})
				return dir, nil, "", session, roundOK(dir), workercompletion.WorkerFinding{Path: "@scratch/sub/note.txt", Evidence: "read#1", Line: 1, Excerpt: "scratch note"}
			},
			wantFactKey:    guidance.CitationsFileGone,
			wantFile:       "@scratch/sub/note.txt",
			wantReasonPart: "no longer exists",
			wantGoneText:   true,
		},
		{
			name: "parent folder replaced by file ENOTDIR",
			setup: func(t *testing.T) (string, []projectroot.RootRef, string, evidence.Ledger, evidence.Ledger, workercompletion.WorkerFinding) {
				dir := t.TempDir()
				testutil.FailErr(t, "write parent file", os.WriteFile(filepath.Join(dir, "pkg"), []byte("now a file"), 0o600))
				session := evidence.AssembleLedger([]evidence.Record{fileReadRecord("read#1", "pkg/file.go", "package pkg\n")})
				return dir, nil, "", session, roundOK(dir), workercompletion.WorkerFinding{Path: "pkg/file.go", Evidence: "read#1", Line: 1, Excerpt: "package pkg"}
			},
			wantFactKey:    guidance.CitationsFileGone,
			wantFile:       "pkg/file.go",
			wantReasonPart: "no longer exists",
			wantGoneText:   true,
		},
		{
			name: "detached project folder",
			setup: func(t *testing.T) (string, []projectroot.RootRef, string, evidence.Ledger, evidence.Ledger, workercompletion.WorkerFinding) {
				activeDir := t.TempDir()
				roots := []projectroot.RootRef{{ID: "r1", Label: "main", Path: activeDir}}
				session := evidence.AssembleLedger([]evidence.Record{fileReadRecord("read#1", "@detached/mod.go", "package mod\n")})
				return activeDir, roots, "r1", session, roundOK(activeDir), workercompletion.WorkerFinding{Path: "@detached/mod.go", Evidence: "read#1", Line: 1, Excerpt: "package mod"}
			},
			wantFactKey:    guidance.CitationsUncheckable,
			wantFile:       "@detached/mod.go",
			wantReasonPart: "no longer attached",
		},
		{
			name: "unopenable root",
			setup: func(t *testing.T) (string, []projectroot.RootRef, string, evidence.Ledger, evidence.Ledger, workercompletion.WorkerFinding) {
				missingDir := filepath.Join(t.TempDir(), "missing-root")
				session := evidence.AssembleLedger([]evidence.Record{fileReadRecord("read#1", "lost.go", "package lost\n")})
				return missingDir, nil, "", session, roundOK(""), workercompletion.WorkerFinding{Path: "lost.go", Evidence: "read#1", Line: 1, Excerpt: "package lost"}
			},
			wantFactKey:    guidance.CitationsUncheckable,
			wantFile:       "lost.go",
			wantReasonPart: "folder could not be opened",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			projectDir, roots, activeRoot, sessionLedger, roundLedger, citedFinding := tc.setup(t)

			// 1. Report that does NOT cite the affected file goes through.
			unrelated := workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
				AgentType:      "implement",
				ChildSessionID: workerTestChildSessionID,
				ProjectDir:     projectDir,
				ProjectRoots:   roots,
				ActiveRootID:   activeRoot,
				Ledger:         fixedLedger{roundLedger},
				SessionLedger:  fixedLedger{sessionLedger},
				Report: workercompletion.WorkerCompletionReport{
					LegStatus: "complete",
					Brief:     "Completed the requested check.",
					Findings:  []workercompletion.WorkerFinding{{Evidence: "command#9", Note: "Command exited 0."}},
				},
			})
			res, err := workercompletion.EvaluateWorkerSummary(t.Context(), unrelated)
			testutil.FailErr(t, "unrelated delivery should not error", err)
			if res.Status != "complete" || !res.HintCode.IsZero() {
				t.Fatalf("unrelated delivery refused: status=%q hint=%q data=%+v", res.Status, res.HintCode, res.HintData)
			}

			// 2. Report that DOES cite the affected file is refused with the file and reason.
			citing := unrelated
			citing.Report.Findings = []workercompletion.WorkerFinding{citedFinding}
			res, err = workercompletion.EvaluateWorkerSummary(t.Context(), citing)
			testutil.FailErr(t, "citing delivery should refuse, not error", err)
			if res.HintCode != policycode.WorkerEvidenceHandleUnknown {
				t.Fatalf("HintCode = %q, want %q", res.HintCode, policycode.WorkerEvidenceHandleUnknown)
			}
			items, _ := res.HintData[tc.wantFactKey].([]string)
			if len(items) == 0 {
				t.Fatalf("HintData[%q] empty; got HintData=%+v", tc.wantFactKey, res.HintData)
			}
			feedback, err := res.FormatFeedback(t.Context(), unrelated.Hints)
			testutil.FailErr(t, "format feedback", err)
			if !strings.Contains(feedback, tc.wantFile) {
				t.Fatalf("feedback missing file %q:\n%s", tc.wantFile, feedback)
			}
			if !strings.Contains(feedback, tc.wantReasonPart) {
				t.Fatalf("feedback missing reason %q:\n%s", tc.wantReasonPart, feedback)
			}
			if tc.wantGoneText && !strings.Contains(feedback, "is gone") {
				t.Fatalf("gone feedback should say the file is gone, not unreadable:\n%s", feedback)
			}
			if !tc.wantGoneText && !strings.Contains(feedback, "could not be checked") {
				t.Fatalf("uncheckable feedback should say it could not be checked:\n%s", feedback)
			}
		})
	}

	t.Run("store failure still returns error", func(t *testing.T) {
		storeErr := errors.New("database unavailable")
		_, err := workercompletion.EvaluateWorkerSummary(t.Context(), workerSummaryEval(t, workercompletion.WorkerSummaryEvalInput{
			AgentType:      "implement",
			ChildSessionID: workerTestChildSessionID,
			ProjectDir:     t.TempDir(),
			Ledger:         fixedLedger{},
			SessionLedger:  failingLedgerReader{err: storeErr},
			Report:         workercompletion.WorkerCompletionReport{LegStatus: "complete", Brief: "Done."},
		}))
		if !errors.Is(err, storeErr) {
			t.Fatalf("err = %v, want store error %v", err, storeErr)
		}
	})
}
