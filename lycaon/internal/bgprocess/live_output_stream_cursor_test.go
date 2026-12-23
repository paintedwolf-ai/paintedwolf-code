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

	// Real catalog detector with narrow overlap (96 bytes) so we exercise:
	// - non-secret output with NO newline advancing past the detector's overlap bound,
	// - split catalog secret (zero harvested needles) with zero unsafe intermediate publication,
	// - split encoded echo across chunks,
	// - redaction changing byte count with exact raw VisibleEnd coordinate mapping,
	// - independent leaf completeness (output.txt vs network.jsonl).
	const overlap = 96
	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
	testutil.FailErr(t, "BuildMatcher bundled", err)
	matcher.SetScreenWindow(1024, overlap)
	managedSecret := "pw_synth_encoded_secret_stream_xyz"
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
		dirs:     map[string]string{"sess-stream": outDir},
		maxBytes: 1 << 20,
	}
	reg := newTestLiveReg(4096, sink, captureprojection.New(matcher, nil))
	ctx := t.Context()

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
				Handle:              tc.name + "-cat-split",
				SessionID:           "sess-stream",
				ProjectID:           "proj-stream",
				kind:                tc.kind,
				running:             true,
				processRuntimeState: processRuntimeState{startedAt: time.Now().UTC(), done: make(chan struct{})},
				processIOState:      processIOState{buffer: NewRingBuffer(4096), originTool: "command"},
			}
			proc.program.network = []confine.EgressHost{{Host: "example.invalid", Allowed: true}}
			dataPath := filepath.Join(outDir, tc.subdir, proc.Handle, tc.leaf)
			statusPath := filepath.Join(outDir, tc.subdir, proc.Handle, "status.json")

			// Tick 0: non-secret output with NO newline exceeding overlap publishes the
			// safe prefix cleanly (without waiting for a newline) and sets exact VisibleEnd.
			noNewline := "ready-界:" + strings.Repeat("x", overlap+24)
			proc.buffer.Append("stdout", []byte(noNewline))
			testutil.FailErr(t, "tick 0 no-newline", reg.Output.publishLiveOutput(ctx, proc, false))
			gen0, err := os.ReadFile(dataPath)
			testutil.FailErr(t, "read gen0", err)
			if !utf8.Valid(gen0) || !strings.HasPrefix(string(gen0), "ready-界:") {
				t.Fatalf("gen0 invalid or missing prefix: %q", string(gen0))
			}
			st0 := readStatusJSON(t, statusPath)
			wantVis0 := int64(len(noNewline) - overlap)
			if st0.HeldSuffixBytes != overlap || st0.VisibleEnd == nil || *st0.VisibleEnd != wantVis0 {
				t.Fatalf("tick 0 status mismatch: got VisibleEnd=%v Held=%d, want %d / %d", st0.VisibleEnd, st0.HeldSuffixBytes, wantVis0, overlap)
			}
			if st0.Files[tc.leaf].Complete {
				t.Fatalf("leaf %s marked Complete while overlap suffix held: %+v", tc.leaf, st0.Files[tc.leaf])
			}
			if tc.name == "job" && !st0.Files["network.jsonl"].Complete {
				t.Fatalf("unclipped network.jsonl should remain Complete independently of output.txt: %+v", st0.Files["network.jsonl"])
			}

			// Tick 1: append split catalog secret (first half); gen1 MUST NOT leak catalogPart1!
			proc.buffer.Append("stdout", []byte("\n"+catalogPart1))
			testutil.FailErr(t, "tick 1 catalog split", reg.Output.publishLiveOutput(ctx, proc, false))
			gen1, err := os.ReadFile(dataPath)
			testutil.FailErr(t, "read gen1", err)
			if strings.Contains(string(gen1), catalogPart1) {
				t.Fatalf("gen1 leaked partial catalog secret %q in %q", catalogPart1, string(gen1))
			}

			// Tick 2: finish catalog secret (redaction changes byte length: 20 raw bytes -> longer token!)
			// + benign padding > overlap + split encoded echo.
			// Verify exact raw VisibleEnd accounts for the redaction byte delta!
			pad := "\n" + strings.Repeat("p", overlap+16) + "\n"
			encHalf1 := encodedBlob[:len(encodedBlob)/2]
			proc.buffer.Append("stdout", []byte(catalogPart2+pad+encHalf1))
			testutil.FailErr(t, "tick 2 catalog redacted + encoded split", reg.Output.publishLiveOutput(ctx, proc, false))
			gen2, err := os.ReadFile(dataPath)
			testutil.FailErr(t, "read gen2", err)
			if strings.Contains(string(gen2), catalogPart1+catalogPart2) || strings.Contains(string(gen2), encHalf1) {
				t.Fatalf("gen2 leaked catalog secret or partial encoded echo: %q", string(gen2))
			}
			st2 := readStatusJSON(t, statusPath)
			rawTotal2 := int64(len(noNewline) + 1 + len(catalogPart1) + len(catalogPart2) + len(pad) + len(encHalf1))
			wantVis2 := rawTotal2 - overlap
			if st2.VisibleEnd == nil || *st2.VisibleEnd != wantVis2 || st2.CursorEnd != rawTotal2 {
				t.Fatalf("after redaction length change, VisibleEnd=%v CursorEnd=%d, want %d / %d",
					st2.VisibleEnd, st2.CursorEnd, wantVis2, rawTotal2)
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

func TestLiveOutputInteriorLiteralRuleAcrossJobAndTerminalGenerations(t *testing.T) {
	t.Parallel()

	const overlap = 96
	ruleDir := t.TempDir()
	ruleYAML := strings.Join([]string{
		"id: synth_interior_literal",
		"title: Synthetic Interior Literal Token",
		"severity: high",
		`regex: '[A-Za-z0-9]{12}_TAILMARK_[A-Za-z0-9]{8}'`,
		"keywords:",
		"  - _tailmark_",
	}, "\n") + "\n"
	testutil.FailErr(t, "write local rule", os.WriteFile(filepath.Join(ruleDir, "synth_interior_literal.yaml"), []byte(ruleYAML), 0o600))

	matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled(), secretmatch.Dir(ruleDir))
	testutil.FailErr(t, "BuildMatcher with interior-literal rule", err)
	matcher.SetScreenWindow(1024, overlap)

	outDir := t.TempDir()
	sink := &testLiveOutputSink{
		dirs:     map[string]string{"sess-interior": outDir},
		maxBytes: 1 << 20,
	}
	reg := newTestLiveReg(4096, sink, captureprojection.New(matcher, nil))
	ctx := t.Context()

	// Secret whose required keyword (_TAILMARK_) occurs AFTER 12 sensitive bytes.
	secretLead := "AbCdEf123456"
	secretMid := "_TAILMARK_"
	secretTail := "9876ZyXw"
	fullSecret := secretLead + secretMid + secretTail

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
				Handle:              tc.name + "-interior-lit",
				SessionID:           "sess-interior",
				ProjectID:           "proj-interior",
				kind:                tc.kind,
				running:             true,
				processRuntimeState: processRuntimeState{startedAt: time.Now().UTC(), done: make(chan struct{})},
				processIOState:      processIOState{buffer: NewRingBuffer(4096), originTool: "command"},
			}
			dataPath := filepath.Join(outDir, tc.subdir, proc.Handle, tc.leaf)
			statusPath := filepath.Join(outDir, tc.subdir, proc.Handle, "status.json")

			// Gen 1: split strictly BEFORE the required literal arrives.
			// Earlier sensitive bytes (secretLead) MUST NOT be published.
			proc.buffer.Append("stdout", []byte(strings.Repeat("b", overlap+12)+"\n"+secretLead[:10]))
			testutil.FailErr(t, "gen 1 before literal", reg.Output.publishLiveOutput(ctx, proc, false))
			gen1, err := os.ReadFile(dataPath)
			testutil.FailErr(t, "read gen1", err)
			if strings.Contains(string(gen1), "AbCdEf") {
				t.Fatalf("gen1 leaked sensitive prefix before required literal: %q", string(gen1))
			}

			// Gen 2: split THROUGH the required literal ("_TAIL").
			// Neither secretLead nor partial literal may leak.
			proc.buffer.Append("stdout", []byte(secretLead[10:]+secretMid[:5]))
			testutil.FailErr(t, "gen 2 through literal", reg.Output.publishLiveOutput(ctx, proc, false))
			gen2, err := os.ReadFile(dataPath)
			testutil.FailErr(t, "read gen2", err)
			if strings.Contains(string(gen2), "AbCdEf") || strings.Contains(string(gen2), "_TAIL") {
				t.Fatalf("gen2 leaked sensitive bytes split through literal: %q", string(gen2))
			}

			// Gen 3: literal completes, trailing bytes still incomplete.
			proc.buffer.Append("stdout", []byte(secretMid[5:]+secretTail[:4]))
			testutil.FailErr(t, "gen 3 after literal", reg.Output.publishLiveOutput(ctx, proc, false))
			gen3, err := os.ReadFile(dataPath)
			testutil.FailErr(t, "read gen3", err)
			if strings.Contains(string(gen3), "AbCdEf") || strings.Contains(string(gen3), secretMid) {
				t.Fatalf("gen3 leaked sensitive bytes before completion: %q", string(gen3))
			}

			// Finalize: complete secret is redacted and leaf completes cleanly.
			proc.buffer.Append("stdout", []byte(secretTail[4:]+"\n"))
			reg.jobs.mu.Lock()
			proc.running = false
			proc.hasExit = true
			proc.exitCode = 0
			proc.reason = TerminationExited
			proc.finishedAt = time.Now().UTC()
			reg.jobs.mu.Unlock()
			testutil.FailErr(t, "finalize interior literal", reg.Output.finalizeLiveOutput(ctx, proc))
			genFinal, err := os.ReadFile(dataPath)
			testutil.FailErr(t, "read final", err)
			if strings.Contains(string(genFinal), fullSecret) || strings.Contains(string(genFinal), secretLead) || strings.Contains(string(genFinal), secretTail) {
				t.Fatalf("final output leaked interior-literal secret: %q", string(genFinal))
			}
			stFinal := readStatusJSON(t, statusPath)
			if stFinal.HeldSuffixBytes != 0 || !stFinal.Files[tc.leaf].Complete {
				t.Fatalf("final status incomplete: %+v", stFinal)
			}
		})
	}
}

func TestLiveOutputOverlappingCandidatesAndDefaultCatalogBehavior(t *testing.T) {
	t.Parallel()

	ctx := t.Context()

	// 1. Overlapping registered outer secret containing a separately recognized
	//    inner secret across live job & terminal generations + finalization.
	t.Run("overlapping_inner_and_outer_candidates", func(t *testing.T) {
		innerSecret := "AKIAQYJK5TXV4NZR7SGB"
		outerSecret := "OUTER_PREFIX_" + innerSecret + "_OUTER_SUFFIX"

		matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
		testutil.FailErr(t, "BuildMatcher bundled", err)
		matcher.SetScreenWindow(1024, 96)
		matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
			return []secretmatch.HarvestedValue{{
				Secret:         outerSecret,
				RuleID:         secretmatch.ManagedRuleID,
				Title:          secretmatch.ManagedRuleTitle,
				Source:         secretmatch.SourceRememberedMatch,
				NonDisclosable: true,
				Reference:      "{{paintedwolf-secret:018ff2db-85f7-7f31-8da2-b9e81cd1a170}}",
			}}
		})

		outDir := t.TempDir()
		sink := &testLiveOutputSink{dirs: map[string]string{"sess-overlap": outDir}, maxBytes: 1 << 20}
		reg := newTestLiveReg(4096, sink, captureprojection.New(matcher, nil))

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
					Handle:              tc.name + "-overlap",
					SessionID:           "sess-overlap",
					ProjectID:           "proj-overlap",
					kind:                tc.kind,
					running:             true,
					processRuntimeState: processRuntimeState{startedAt: time.Now().UTC(), done: make(chan struct{})},
					processIOState:      processIOState{buffer: NewRingBuffer(4096), originTool: "command"},
				}
				dataPath := filepath.Join(outDir, tc.subdir, proc.Handle, tc.leaf)
				statusPath := filepath.Join(outDir, tc.subdir, proc.Handle, "status.json")

				// Gen 1: safe prefix exceeding overlap, then OUTER_PREFIX_ + innerSecret
				// (innerSecret matches and is redacted right at streamEnd!).
				safePrefix := strings.Repeat("s", 120) + "\n"
				proc.buffer.Append("stdout", []byte(safePrefix+"OUTER_PREFIX_"+innerSecret))
				testutil.FailErr(t, "gen1 overlap", reg.Output.publishLiveOutput(ctx, proc, false))

				gen1, err := os.ReadFile(dataPath)
				testutil.FailErr(t, "read gen1", err)
				if strings.Contains(string(gen1), "OUTER_PREFIX_") || strings.Contains(string(gen1), innerSecret) {
					t.Fatalf("gen1 leaked outer prefix or inner secret: %q", string(gen1))
				}
				st1 := readStatusJSON(t, statusPath)
				if st1.VisibleEnd == nil || *st1.VisibleEnd > int64(len(safePrefix)) {
					t.Fatalf("gen1 VisibleEnd=%v exceeded safePrefix len=%d", st1.VisibleEnd, len(safePrefix))
				}

				// Finalize: complete outerSecret and verify entire outer secret is redacted.
				proc.buffer.Append("stdout", []byte("_OUTER_SUFFIX\n"))
				reg.jobs.mu.Lock()
				proc.running = false
				proc.hasExit = true
				proc.exitCode = 0
				proc.reason = TerminationExited
				proc.finishedAt = time.Now().UTC()
				reg.jobs.mu.Unlock()
				testutil.FailErr(t, "finalize overlap", reg.Output.finalizeLiveOutput(ctx, proc))

				genFinal, err := os.ReadFile(dataPath)
				testutil.FailErr(t, "read final", err)
				if strings.Contains(string(genFinal), "OUTER_PREFIX_") || strings.Contains(string(genFinal), innerSecret) || strings.Contains(string(genFinal), "_OUTER_SUFFIX") {
					t.Fatalf("final output leaked outer secret: %q", string(genFinal))
				}
				stFinal := readStatusJSON(t, statusPath)
				if stFinal.HeldSuffixBytes != 0 || stFinal.VisibleEnd == nil || *stFinal.VisibleEnd != stFinal.CursorEnd || !stFinal.Files[tc.leaf].Complete {
					t.Fatalf("final status mismatch: %+v", stFinal)
				}
			})
		}
	})

	// 2. Real default Bundled() (64 KiB overlap) quantification across live
	//    output file, status.json, activity/output_idle, consuming reader
	//    (ReadCommandOutput), and finalization.
	t.Run("default_bundled_catalog_short_prompt_and_fallbacks", func(t *testing.T) {
		matcher, err := secretmatch.BuildMatcher(secretmatch.Bundled())
		testutil.FailErr(t, "BuildMatcher default bundled", err)

		outDir := t.TempDir()
		sink := &testLiveOutputSink{dirs: map[string]string{"sess-default": outDir}, maxBytes: 1 << 20}
		reg := newTestLiveReg(4096, sink, captureprojection.New(matcher, nil))

		proc := &Process{
			Handle:              "pty-default-prompt",
			SessionID:           "sess-default",
			ProjectID:           "proj-default",
			kind:                processKindPTY,
			running:             true,
			processRuntimeState: processRuntimeState{startedAt: time.Now().UTC(), done: make(chan struct{})},
			processIOState:      processIOState{buffer: NewRingBuffer(4096), originTool: "terminal_open"},
		}
		reg.jobs.mu.Lock()
		if reg.jobs.sessions[proc.SessionID] == nil {
			reg.jobs.sessions[proc.SessionID] = map[string]*Process{}
		}
		reg.jobs.sessions[proc.SessionID][proc.Handle] = proc
		reg.jobs.mu.Unlock()

		prompt := "Continue? [y/N]: "
		proc.buffer.Append("stdout", []byte(prompt))
		testutil.FailErr(t, "publish default bundled live", reg.Output.publishLiveOutput(ctx, proc, false))

		dataPath := filepath.Join(outDir, "terminals", proc.Handle, "terminal.txt")
		statusPath := filepath.Join(outDir, "terminals", proc.Handle, "status.json")

		// Live file is empty (0 bytes) while within default 64 KiB overlap.
		liveBytes, err := os.ReadFile(dataPath)
		testutil.FailErr(t, "read live terminal.txt", err)
		if len(liveBytes) != 0 {
			t.Fatalf("default Bundled live terminal.txt len = %d, want 0 while held under 64 KiB overlap", len(liveBytes))
		}
		// status.json truthfully reports cursor_end=len(prompt), visible_end=0, held_suffix_bytes=len(prompt).
		stLive := readStatusJSON(t, statusPath)
		if stLive.CursorEnd != int64(len(prompt)) || stLive.VisibleEnd == nil || *stLive.VisibleEnd != 0 || stLive.HeldSuffixBytes != int64(len(prompt)) || stLive.Files["terminal.txt"].Complete {
			t.Fatalf("default Bundled live status mismatch: %+v", stLive)
		}
		// Consuming reader (ReadCommandOutput) and OutputActivity (wait output_idle)
		// still see the prompt and monotonic producer activity immediately.
		cmdSnap, err := reg.Output.ReadCommandOutput(ctx, "sess-default", proc.Handle, 0)
		testutil.FailErr(t, "ReadCommandOutput fallback", err)
		if len(cmdSnap.Output.Chunks) == 0 || cmdSnap.Output.Chunks[0].Text != prompt {
			t.Fatalf("consuming reader fallback mismatch: chunks=%+v", cmdSnap.Output.Chunks)
		}
		known, running, hasOutput, lastActivity := reg.OutputActivity("sess-default", proc.Handle)
		if !known || !running || !hasOutput || lastActivity.IsZero() {
			t.Fatalf("OutputActivity (output_idle) mismatch: known=%t running=%t hasOutput=%t lastActivity=%v", known, running, hasOutput, lastActivity)
		}

		// Finalization publishes 100% of the prompt cleanly.
		reg.jobs.mu.Lock()
		proc.running = false
		proc.hasExit = true
		proc.exitCode = 0
		proc.reason = TerminationExited
		proc.finishedAt = time.Now().UTC()
		reg.jobs.mu.Unlock()
		testutil.FailErr(t, "finalize default bundled", reg.Output.finalizeLiveOutput(ctx, proc))

		finalBytes, err := os.ReadFile(dataPath)
		testutil.FailErr(t, "read final terminal.txt", err)
		if string(finalBytes) != prompt {
			t.Fatalf("final terminal.txt = %q, want %q", string(finalBytes), prompt)
		}
		stFinal := readStatusJSON(t, statusPath)
		if stFinal.HeldSuffixBytes != 0 || stFinal.VisibleEnd == nil || *stFinal.VisibleEnd != int64(len(prompt)) || !stFinal.Files["terminal.txt"].Complete {
			t.Fatalf("final default Bundled status mismatch: %+v", stFinal)
		}
	})
}
