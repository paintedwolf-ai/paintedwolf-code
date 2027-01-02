package guidance

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/evidence"
	"github.com/lycaon/lycaon/internal/evidence/evidencetest"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/testutil"
)

func firstDeliveryTestLedger(t *testing.T) evidence.Ledger {
	t.Helper()
	return evidence.AssembleLedger([]evidence.Record{
		evidencetest.NumberedDelivery(t, "read#1", "deploy.sh", 1,
			"#!/bin/sh",
			"set -eu",
			"echo 'done\\nnext'",
		),
		evidencetest.NumberedDelivery(t, "read#2", "README.md", 10,
			"## Setup",
			"run make check",
			"## Deploy",
			"run make check",
			"unique line text here",
		),
		evidencetest.NumberedDelivery(t, "read#3", "docker-compose.yml", 18,
			"services:",
			"  api:",
			"    image: app:latest",
			"    restart: always",
		),
		{Handle: "command#2", Kind: "command", Shape: evidence.ShapeCommand},
	})
}

func TestFirstDeliveryRefusalMatrix(t *testing.T) {
	ev := firstDeliveryTestLedger(t)

	t.Run("wrong_line_one_other_place_out_of_range", func(t *testing.T) {
		findings := []WorkerFindingInput{{
			Evidence: "read#2", Path: "README.md", Line: 30, Excerpt: "unique line text here",
		}}
		eval := EvaluateWorkerCitations(evidence.CitationRoots{}, findings, nil, WorkerNarrativeInput{}, ev)
		if eval.Code != policycode.WorkerEvidenceHandleUnknown.String() {
			t.Fatalf("code = %q, want refusal", eval.Code)
		}
		faults := CitationFaults(evidence.CitationRoots{}, findings, eval, ev)
		got := strings.Join(faults[CitationsOtherLines], "; ")
		if !strings.Contains(got, "quote at read#2:14") {
			t.Fatalf("CitationsOtherLines = %v, want quote at read#2:14", faults)
		}
	})

	t.Run("wrong_line_several_other_places", func(t *testing.T) {
		findings := []WorkerFindingInput{{
			Evidence: "read#2", Path: "README.md", Line: 10, Excerpt: "run make check",
		}}
		eval := EvaluateWorkerCitations(evidence.CitationRoots{}, findings, nil, WorkerNarrativeInput{}, ev)
		if eval.Code != policycode.WorkerEvidenceHandleUnknown.String() {
			t.Fatalf("code = %q, want refusal", eval.Code)
		}
		faults := CitationFaults(evidence.CitationRoots{}, findings, eval, ev)
		got := strings.Join(faults[CitationsOtherText], "; ")
		if !strings.Contains(got, "quote at read#2:11, read#2:13") {
			t.Fatalf("CitationsOtherText = %v, want quote at read#2:11, read#2:13", faults)
		}
	})

	t.Run("wrong_line_zero_other_places", func(t *testing.T) {
		findings := []WorkerFindingInput{{
			Evidence: "read#2", Path: "README.md", Line: 10, Excerpt: "shortened ... quote",
		}}
		eval := EvaluateWorkerCitations(evidence.CitationRoots{}, findings, nil, WorkerNarrativeInput{}, ev)
		if eval.Code != policycode.WorkerEvidenceHandleUnknown.String() {
			t.Fatalf("code = %q, want refusal", eval.Code)
		}
		faults := CitationFaults(evidence.CitationRoots{}, findings, eval, ev)
		got := strings.Join(faults[CitationsOtherText], "; ")
		if !strings.Contains(got, "quote not shown in this file") {
			t.Fatalf("CitationsOtherText = %v, want quote not shown in this file", faults)
		}
	})

	t.Run("wrong_result_with_mismatched_quote_suggests_fresh_read", func(t *testing.T) {
		findings := []WorkerFindingInput{{
			Evidence: "read#1", Path: "docker-compose.yml", Line: 20, Excerpt: "image: wrong",
		}}
		eval := EvaluateWorkerCitations(evidence.CitationRoots{}, findings, nil, WorkerNarrativeInput{}, ev)
		if eval.Code != policycode.WorkerEvidenceHandleUnknown.String() {
			t.Fatalf("code = %q, want refusal", eval.Code)
		}
		faults := CitationFaults(evidence.CitationRoots{}, findings, eval, ev)
		got := strings.Join(faults[CitationsOtherFile], "; ")
		if !strings.Contains(got, "read#1: deploy.sh") || strings.Contains(got, "line 20 in read#3") {
			t.Fatalf("CitationsOtherFile = %v, must not offer read#3 when its line 20 does not hold the quote", faults)
		}
		if !strings.Contains(got, "cat -n docker-compose.yml | sed -n '20,20p'") {
			t.Fatalf("CitationsOtherFile = %v, want fresh read command hint", faults)
		}
	})

	t.Run("wrong_result_with_stale_read_on_disk_suggests_fresh_read", func(t *testing.T) {
		dir := t.TempDir()
		testutil.FailErr(t, "write updated file", os.WriteFile(filepath.Join(dir, "game.py"), []byte("a\nb\nupdated line 3\n"), 0o644))
		staleLedger := evidence.AssembleLedger([]evidence.Record{
			evidencetest.NumberedDelivery(t, "read#1", "game.py", 1, "a", "b", "old line 3"),
			{Handle: "command#2", Kind: "command", Shape: evidence.ShapeCommand},
		})
		roots := evidence.CitationRoots{ProjectDir: dir}
		findings := []WorkerFindingInput{{
			Evidence: "command#2", Path: "game.py", Line: 3, Excerpt: "updated line 3",
		}}
		eval := EvaluateWorkerCitations(roots, findings, nil, WorkerNarrativeInput{}, staleLedger)
		if eval.Code != policycode.WorkerEvidenceHandleUnknown.String() {
			t.Fatalf("code = %q, want refusal", eval.Code)
		}
		faults := CitationFaults(roots, findings, eval, staleLedger)
		got := strings.Join(faults[CitationsOtherFile], "; ")
		if strings.Contains(got, "read#1") {
			t.Fatalf("CitationsOtherFile = %v, must not offer stale read#1", faults)
		}
		if !strings.Contains(got, "cat -n game.py | sed -n '3,3p'") {
			t.Fatalf("CitationsOtherFile = %v, want fresh read command hint", faults)
		}
	})

	t.Run("wrong_result_command_handle_with_right_one", func(t *testing.T) {
		findings := []WorkerFindingInput{{
			Evidence: "command#2", Path: "docker-compose.yml", Line: 20,
		}}
		eval := EvaluateWorkerCitations(evidence.CitationRoots{}, findings, nil, WorkerNarrativeInput{}, ev)
		if eval.Code != policycode.WorkerEvidenceHandleUnknown.String() {
			t.Fatalf("code = %q, want refusal", eval.Code)
		}
		faults := CitationFaults(evidence.CitationRoots{}, findings, eval, ev)
		got := strings.Join(faults[CitationsOtherFile], "; ")
		if !strings.Contains(got, "command#2: no file") || !strings.Contains(got, "line 20 in read#3") {
			t.Fatalf("CitationsOtherFile = %v, want command#2: no file and line 20 in read#3", faults)
		}
	})

	t.Run("wrong_result_without_right_one", func(t *testing.T) {
		findings := []WorkerFindingInput{{
			Evidence: "read#1", Path: "unseen.yml", Line: 5, Excerpt: "ports: 8080",
		}}
		eval := EvaluateWorkerCitations(evidence.CitationRoots{}, findings, nil, WorkerNarrativeInput{}, ev)
		if eval.Code != policycode.WorkerEvidenceHandleUnknown.String() {
			t.Fatalf("code = %q, want refusal", eval.Code)
		}
		faults := CitationFaults(evidence.CitationRoots{}, findings, eval, ev)
		got := strings.Join(faults[CitationsOtherFile], "; ")
		if !strings.Contains(got, "read#1: deploy.sh") || strings.Contains(got, "line 5 in") {
			t.Fatalf("CitationsOtherFile = %v, want only read#1: deploy.sh", faults)
		}
	})

	t.Run("not_read_at_all", func(t *testing.T) {
		findings := []WorkerFindingInput{{
			Evidence: "read#99", Path: "missing.go", Line: 1, Excerpt: "package missing",
		}}
		eval := EvaluateWorkerCitations(evidence.CitationRoots{}, findings, nil, WorkerNarrativeInput{}, ev)
		if eval.Code != policycode.WorkerEvidenceHandleUnknown.String() {
			t.Fatalf("code = %q, want refusal", eval.Code)
		}
		faults := CitationFaults(evidence.CitationRoots{}, findings, eval, ev)
		if len(faults[CitationsUnobserved]) != 1 {
			t.Fatalf("CitationsUnobserved = %v, want 1 entry", faults)
		}
	})
}

func TestFirstDeliveryEscapedExcerptMatrix(t *testing.T) {
	ev := firstDeliveryTestLedger(t)

	t.Run("escaped_newline_accepted_and_decoded", func(t *testing.T) {
		findings := []WorkerFindingInput{{
			Evidence: "read#3", Path: "docker-compose.yml", Line: 20, Excerpt: `    image: app:latest\n    restart: always`,
		}}
		eval := EvaluateWorkerCitations(evidence.CitationRoots{}, findings, nil, WorkerNarrativeInput{}, ev)
		if eval.Code != "" {
			t.Fatalf("expected escaped newline quote to ground, got code=%q offenders=%v", eval.Code, eval.Offenders)
		}
		wantExcerpt := "image: app:latest\n    restart: always"
		if eval.Resolutions[0].Excerpt != wantExcerpt {
			t.Fatalf("resolved excerpt = %q, want %q", eval.Resolutions[0].Excerpt, wantExcerpt)
		}
	})

	t.Run("literal_backslash_n_in_source_matches_as_written", func(t *testing.T) {
		findings := []WorkerFindingInput{{
			Evidence: "read#1", Path: "deploy.sh", Line: 3, Excerpt: `echo 'done\nnext'`,
		}}
		eval := EvaluateWorkerCitations(evidence.CitationRoots{}, findings, nil, WorkerNarrativeInput{}, ev)
		if eval.Code != "" {
			t.Fatalf("expected literal \\n in source to ground, got code=%q offenders=%v", eval.Code, eval.Offenders)
		}
		if eval.Resolutions[0].Excerpt != `echo 'done\nnext'` {
			t.Fatalf("resolved excerpt = %q, want literal \\n preserved", eval.Resolutions[0].Excerpt)
		}
	})

	t.Run("escaped_newline_on_wrong_line_still_reports_anchor", func(t *testing.T) {
		findings := []WorkerFindingInput{{
			Evidence: "read#3", Path: "docker-compose.yml", Line: 99, Excerpt: `    image: app:latest\n    restart: always`,
		}}
		eval := EvaluateWorkerCitations(evidence.CitationRoots{}, findings, nil, WorkerNarrativeInput{}, ev)
		if eval.Code != policycode.WorkerEvidenceHandleUnknown.String() {
			t.Fatalf("code = %q, want refusal", eval.Code)
		}
		faults := CitationFaults(evidence.CitationRoots{}, findings, eval, ev)
		got := strings.Join(faults[CitationsOtherLines], "; ")
		if !strings.Contains(got, "quote at read#3:20") {
			t.Fatalf("CitationsOtherLines = %v, want quote at read#3:20", faults)
		}
	})
}
