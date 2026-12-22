package bgprocess

import (
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestLiveOutputCatalogSecretSplitAndCursorLeafCompleteness(t *testing.T) {
	t.Parallel()

	// Real catalog detector (Item 26) + managed secret encoded echo across chunks
	// + non-secret interactive prompt with no newline + redaction-adjusted exact
	// raw VisibleEnd coordinate mapping + independent leaf completeness (Item 27a-b).
	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	testutil.FailErr(t, "BuildMatcher bundled", err)
	managedSecret := "pw_synth_encoded_secret_989_xyz"
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{
			Secret:         managedSecret,
			RuleID:         secretmatch.ManagedRuleID,
			Title:          secretmatch.ManagedRuleTitle,
			Source:         secretmatch.SourceRememberedMatch,
			NonDisclosable: true,
			Reference:      "{{paintedwolf-secret:018ff2db-85f7-7f31-8da2-b9e81cd1a151}}",
		}}
	})

	outDir := t.TempDir()
	sink := &testLiveOutputSink{
		dirs:     map[string]string{"sess-989": outDir},
		maxBytes: 1 << 20,
	}
	reg := newTestLiveReg(4096, sink, captureprojection.New(matcher, nil))
	ctx := t.Context()

	// Catalog-detector-only synthetic AWS key (non-placeholder) split across live ticks in BOTH job and PTY.
	catalogPart1 := "AKIAQYJK5TXV"
	catalogPart2 := "4NZR7SGB"
	encodedBlob := base64.StdEncoding.EncodeToString([]byte("wrap:" + managedSecret + ":end"))

	for _, tc := range []struct {
		name   string
		kind   string
		subdir string
		leaf   string
	}{
		{"job", processKindPipeline, "jobs", "output.txt"},
		{"pty", processKindPTY, "terminals", "terminal.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proc := &Process{
				Handle:              tc.name + "-cat-split-989",
				SessionID:           "sess-989",
				ProjectID:           "proj-989",
				kind:                tc.kind,
				running:             true,
				processRuntimeState: processRuntimeState{startedAt: time.Now().UTC(), done: make(chan struct{})},
				processIOState:      processIOState{buffer: NewRingBuffer(4096), originTool: "command"},
			}
			proc.program.network = []confine.EgressHost{{Host: "example.invalid", Allowed: true}}
			dataPath := filepath.Join(outDir, tc.subdir, proc.Handle, tc.leaf)
			statusPath := filepath.Join(outDir, tc.subdir, proc.Handle, "status.json")

			// Tick 0: non-secret interactive prompt with NO newline MUST publish immediately.
			prompt := "Continue? [y/N]: "
			proc.buffer.Append("stdout", []byte(prompt))
			testutil.FailErr(t, "tick 0 interactive prompt", reg.Output.publishLiveOutput(ctx, proc, false))
			gen0, err := os.ReadFile(dataPath)
			testutil.FailErr(t, "read gen0", err)
			if string(gen0) != prompt {
				t.Fatalf("non-secret prompt without newline = %q, want %q", string(gen0), prompt)
			}
			st0 := readStatusJSON(t, statusPath)
			if st0.HeldSuffixBytes != 0 || st0.VisibleEnd == nil || *st0.VisibleEnd != int64(len(prompt)) || !st0.Files[tc.leaf].Complete {
				t.Fatalf("prompt status mismatch: %+v", st0)
			}

			// Tick 1: benign UTF-8 line + split catalog secret (no newline yet).
			prefix := "ready-界\n"
			proc.buffer.Append("stdout", []byte(prefix+catalogPart1))
			testutil.FailErr(t, "tick 1 catalog split", reg.Output.publishLiveOutput(ctx, proc, false))
			gen1, err := os.ReadFile(dataPath)
			testutil.FailErr(t, "read gen1", err)
			if !utf8.Valid(gen1) {
				t.Fatalf("gen1 invalid UTF-8: %x", gen1)
			}
			if strings.Contains(string(gen1), catalogPart1) {
				t.Fatalf("gen1 leaked partial catalog secret %q in %q", catalogPart1, string(gen1))
			}
			if !strings.Contains(string(gen1), prefix) {
				t.Fatalf("gen1 lost benign line: %q", string(gen1))
			}
			st1 := readStatusJSON(t, statusPath)
			wantRawVisible1 := int64(len(prompt) + len(prefix))
			if st1.HeldSuffixBytes <= 0 || st1.VisibleEnd == nil || *st1.VisibleEnd != wantRawVisible1 || *st1.VisibleEnd >= st1.CursorEnd {
				t.Fatalf("expected exact raw VisibleEnd=%d (< CursorEnd=%d) with HeldSuffixBytes>0, got %+v", wantRawVisible1, st1.CursorEnd, st1)
			}
			if st1.Files[tc.leaf].Complete {
				t.Fatalf("leaf %s marked Complete while suffix held: %+v", tc.leaf, st1.Files[tc.leaf])
			}
			if tc.name == "job" && !st1.Files["network.jsonl"].Complete {
				t.Fatalf("unclipped network.jsonl should remain Complete independently of output.txt: %+v", st1.Files["network.jsonl"])
			}

			// Tick 2: finish catalog secret (redaction CHANGES byte length: 20 raw bytes -> longer token!)
			// + split encoded echo across chunks. Verify exact raw VisibleEnd accounts for redaction delta!
			proc.buffer.Append("stdout", []byte(catalogPart2+"\n"+encodedBlob[:len(encodedBlob)/2]))
			testutil.FailErr(t, "tick 2 encoded split", reg.Output.publishLiveOutput(ctx, proc, false))
			gen2, err := os.ReadFile(dataPath)
			testutil.FailErr(t, "read gen2", err)
			if strings.Contains(string(gen2), catalogPart1+catalogPart2) || strings.Contains(string(gen2), encodedBlob[:len(encodedBlob)/2]) {
				t.Fatalf("gen2 leaked catalog secret or partial encoded echo: %q", string(gen2))
			}
			st2 := readStatusJSON(t, statusPath)
			wantRawVisible2 := int64(len(prompt) + len(prefix) + len(catalogPart1) + len(catalogPart2) + 1)
			if st2.VisibleEnd == nil || *st2.VisibleEnd != wantRawVisible2 {
				t.Fatalf("after redaction length change, VisibleEnd = %v, want exact raw offset %d (CursorEnd=%d, HeldSuffixBytes=%d)",
					st2.VisibleEnd, wantRawVisible2, st2.CursorEnd, st2.HeldSuffixBytes)
			}

			// Finalize: complete encoded echo and verify final bytes are redacted and leaf Complete=true.
			proc.buffer.Append("stdout", []byte(encodedBlob[len(encodedBlob)/2:]+"\n"))
			reg.jobs.mu.Lock()
			proc.running = false
			proc.hasExit = true
			proc.exitCode = 0
			proc.reason = TerminationExited
			proc.finishedAt = time.Now().UTC()
			reg.jobs.mu.Unlock()
			testutil.FailErr(t, "finalize", reg.Output.finalizeLiveOutput(ctx, proc))
			genFinal, err := os.ReadFile(dataPath)
			testutil.FailErr(t, "read final", err)
			if strings.Contains(string(genFinal), catalogPart1+catalogPart2) || strings.Contains(string(genFinal), managedSecret) || strings.Contains(string(genFinal), encodedBlob) {
				t.Fatalf("final output leaked secret: %q", string(genFinal))
			}
			stFinal := readStatusJSON(t, statusPath)
			if stFinal.HeldSuffixBytes != 0 || stFinal.VisibleEnd == nil || *stFinal.VisibleEnd != stFinal.CursorEnd || !stFinal.Files[tc.leaf].Complete {
				t.Fatalf("final status mismatch: %+v", stFinal)
			}
		})
	}
}
