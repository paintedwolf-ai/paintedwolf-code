package command

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hostcmd"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
	"github.com/lycaon/lycaon/pkg/literaljson"
)

// The delivered receipt carries every settlement fact, both streams, the
// changed files and the verification verdict within the command output
// budget, and keeps the changed files list reachable whenever it is cut.
func TestDeliveredProgramReceiptFitsTheOutputBudget(t *testing.T) {
	escaped := strings.Repeat(`\"`+"\t", 21) + "\n"
	type receiptCase struct {
		refusal, drafts, verified, window bool
		changed                           int
		stdout, stderr                    string
	}
	var cases []receiptCase
	for _, changed := range []int{0, 3, 400} {
		for _, flags := range []int{0, 1, 2, 4, 8, 15} {
			cases = append(cases, receiptCase{
				refusal: flags&1 != 0, drafts: flags&2 != 0, verified: flags&4 != 0, window: flags&8 != 0,
				changed: changed, stdout: strings.Repeat(escaped, 400), stderr: strings.Repeat("plain stderr line\n", 50*(flags&1)),
			})
		}
	}
	for i, tc := range cases {
		t.Run(fmt.Sprintf("case_%02d", i), func(t *testing.T) {
			programID := fmt.Sprintf("00000000-0000-0000-0000-%012d", i+1)
			f := newChangedFilesFixture(t, fmt.Sprintf("sess-receipt-%02d", i), programID, 16384)
			f.rt.Provenance = noopProgramProvenance{}
			ctx := t.Context()
			for n := range tc.changed {
				f.record(t, fmt.Sprintf("pkg-%03d/escaped \"name\"\\%03d.go", n, n))
			}
			facts := receiptFacts{verified: tc.verified}
			if tc.refusal {
				facts.refusal = &ProgramRefusal{Code: "COMMAND_REFUSED", Feedback: strings.Repeat(escaped, 40)}
			}
			if tc.drafts {
				for n := range 20 {
					facts.drafts.UnsavedDocuments = append(facts.drafts.UnsavedDocuments, toolcontract.UnsavedDocument{Path: fmt.Sprintf("docs/draft-%02d.md", n), Cause: "unsaved_in_editor"})
				}
				facts.drafts.OmittedUnsavedDocuments = 7
			}
			if tc.window {
				facts.sourceWindow = &hostcmd.SourceWindow{ID: "window-1", Settled: true}
				facts.unlisted = []string{UnlistedExternalProcessWrites}
			}
			stdout := newProgramStream(ctx, 64<<10, &outputSpillAccount{}, nil)
			defer func() { _ = stdout.Close() }()
			stderr := newProgramStream(ctx, 64<<10, &outputSpillAccount{}, nil)
			defer func() { _ = stderr.Close() }()
			_, err := stdout.Write([]byte(tc.stdout))
			testutil.FailErr(t, "write stdout", err)
			_, err = stderr.Write([]byte(tc.stderr))
			testutil.FailErr(t, "write stderr", err)

			out, err := f.rt.outcome(ctx, f.run, f.outputs, toolcontract.ProducerResult{}, stdout, stderr, f.scope, facts)
			testutil.FailErr(t, "outcome", err)

			budget := CommandOutputBudget(f.run.tc.Host.ModelContextWindow)
			verdicts := []string{""}
			if tc.verified {
				verdicts = []string{api.SourceVerdictPassed, api.SourceVerdictFailed, api.SourceVerdictUnverifiable}
			}
			for _, verdict := range verdicts {
				delivered := out
				if verdict != "" {
					delivered.Outcome, delivered.Verification = verdict, programVerification(programID, verdict)
				}
				encoded, err := literaljson.Marshal(delivered)
				testutil.FailErr(t, "marshal delivered receipt", err)
				if len(encoded) > budget {
					t.Fatalf("delivered receipt is %d bytes, over the %d byte budget", len(encoded), budget)
				}
			}
			if out.Refusal != facts.refusal || len(out.UnsavedDocuments) != len(facts.drafts.UnsavedDocuments) || out.SourceWindow != facts.sourceWindow || !slices.Equal(out.UnlistedEffects, facts.unlisted) {
				t.Fatalf("delivered receipt lost settlement facts: %+v", out)
			}
			if out.Stdout == "" || len(out.Outputs) == 0 {
				t.Fatalf("delivered receipt lost the stdout window: %+v", out.Outputs)
			}
			if tc.changed > 0 && len(out.ChangedFiles)+out.OmittedChangedFiles != tc.changed {
				t.Fatalf("changed files listed %d and omitted %d, want %d", len(out.ChangedFiles), out.OmittedChangedFiles, tc.changed)
			}
			if out.ChangedFilesTruncated && out.ChangedFilesPath != "$output/"+programID+".effects" {
				t.Fatalf("cut changed files list has no reachable path: %+v", out)
			}
		})
	}
}
