package bgprocess

import (
	"context"
	"encoding/base64"
	"math"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/secretmatch"
)

const commandEchoReference = "{{paintedwolf-secret:018ff2db-85f7-7f31-8da2-b9e81cd1a150}}"

func commandEchoHarness(t *testing.T, size int) *projectionHarness {
	t.Helper()
	h := newProjectionHarness(t, size)
	h.proc.originTool = "command"
	matcher := &secretmatch.Matcher{}
	matcher.SetHarvestSource(func(context.Context) []secretmatch.HarvestedValue {
		return []secretmatch.HarvestedValue{{Secret: projectionSecret, RuleID: secretmatch.ManagedRuleID,
			Title: secretmatch.ManagedRuleTitle, Source: secretmatch.SourceRememberedMatch,
			NonDisclosable: true, Reference: commandEchoReference}}
	})
	h.reg.Output.SetCaptureProjector(captureprojection.New(matcher, nil))
	return h
}

func TestCommandOutputProjectsOneReferenceAcrossChunksAndRawCursors(t *testing.T) {
	h := commandEchoHarness(t, DefaultRingBufferBytes)
	h.write("stdout", "before: ")
	h.write("stdout", projectionSecret[:8])
	h.write("stderr", projectionSecret[8:])
	h.write("stderr", " :after")
	whole := "before: " + projectionSecret + " :after"
	for _, cursor := range []int64{0, 8, 12, 16} {
		snapshot, err := h.reg.Output.ReadCommandOutput(t.Context(), "s1", "h1", cursor)
		if err != nil {
			t.Fatalf("read command output: %v", err)
		}
		text := joinOutputChunks(snapshot.Output.Chunks)
		if strings.Contains(text, projectionSecret) || strings.Count(text, commandEchoReference) != 1 {
			t.Fatalf("cursor=%d: wrong projection %q", cursor, text)
		}
		if snapshot.Output.Next != int64(len(whole)) || snapshot.Output.From != cursor {
			t.Fatalf("cursor=%d: raw cursor changed: %+v", cursor, snapshot.Output)
		}
		for _, chunk := range snapshot.Output.Chunks {
			if chunk.Stream != "stdout" && chunk.Stream != "stderr" {
				t.Fatalf("stream attribution lost: %+v", chunk)
			}
		}
	}
	raw, err := h.reg.Output.ReadRawOutput("s1", "h1", 0)
	if err != nil || joinOutputChunks(raw.Output.Chunks) != whole {
		t.Fatalf("publication mutated raw output: err=%v output=%+v", err, raw.Output)
	}
}

func TestCommandOutputMasksEmbeddedEncodingBeforeChunkAndCursorSelection(t *testing.T) {
	h := commandEchoHarness(t, DefaultRingBufferBytes)
	encoded := base64.StdEncoding.EncodeToString([]byte("!" + projectionSecret + "?suffix"))
	h.write("stdout", encoded[:8])
	h.write("stdout", encoded[8:20])
	h.write("stderr", encoded[20:])
	for _, cursor := range []int64{0, 8, 12, 20} {
		snapshot, err := h.reg.Output.ReadCommandOutput(t.Context(), "s1", "h1", cursor)
		if err != nil {
			t.Fatalf("read command output: %v", err)
		}
		text := joinOutputChunks(snapshot.Output.Chunks)
		if !strings.Contains(text, "[REDACTED]") || strings.Contains(text, commandEchoReference) || strings.Contains(text, encoded[8:20]) {
			t.Fatalf("cursor=%d: embedded value exposed or referenced: %q", cursor, text)
		}
		if snapshot.Output.Next != int64(len(encoded)) {
			t.Fatalf("screened length replaced raw cursor: %+v", snapshot.Output)
		}
	}
}

func TestCommandOutputWithholdsEvictedManagedTail(t *testing.T) {
	h := commandEchoHarness(t, 28)
	h.write("stdout", strings.Repeat("A", 16))
	h.write("stdout", "capture-")
	h.write("stderr", "secret-value")
	h.write("stdout", strings.Repeat("B", 12))
	h.write("stdout", strings.Repeat("C", 12))
	snapshot, err := h.reg.Output.ReadCommandOutput(t.Context(), "s1", "h1", 0)
	if err != nil {
		t.Fatalf("read command output: %v", err)
	}
	text := joinOutputChunks(snapshot.Output.Chunks)
	if !snapshot.Output.Truncated || strings.Contains(text, "secret-value") {
		t.Fatalf("evicted managed tail survived: %+v", snapshot.Output)
	}
}

// Output that could not be screened can leave the buffer with the beginning of a
// value in it. Screening that works again must not show the rest, and shows what
// was written later, a whole value included. Rows state the rest as lost.
func TestCommandOutputWithholdsTheTailOfAValueNoScreeningSaw(t *testing.T) {
	const size = 64
	inside := 0
	for after := range size {
		for split := 1; split < len(projectionSecret); split++ {
			h := commandEchoHarness(t, size)
			projector := h.reg.Output.projector
			h.reg.Output.SetCaptureProjector(nil)
			for _, part := range []string{"AAAAA", projectionSecret[:split], projectionSecret[split:], strings.Repeat("B", after), strings.Repeat("C", 30)} {
				h.write("stdout", part)
			}
			if h.proc.buffer.Head() == int64(len("AAAAA")+split) {
				inside++
			}
			h.reg.Output.SetCaptureProjector(projector)
			told := false
			for _, later := range []string{"", "D", projectionSecret + "E"} {
				if later != "" {
					h.write("stdout", later)
				}
				snapshot, err := h.reg.Output.ReadCommandOutput(t.Context(), "s1", "h1", 0)
				if err != nil {
					t.Fatalf("read command output: %v", err)
				}
				view, err := h.reg.Output.ReadOutput(t.Context(), "s1", "h1")
				if err != nil {
					t.Fatalf("read output: %v", err)
				}
				got, err := h.reg.Output.Rows(t.Context(), "s1", OutputWindow{Last: math.MaxUint64})
				if err != nil || len(got.Tasks) != 1 {
					t.Fatalf("read rows: %v, tasks = %+v", err, got.Tasks)
				}
				at, rows := got.Tasks[0].Head, ""
				for _, row := range got.Rows {
					// A value shown by its reference leaves its later rows empty.
					told = told || strings.Contains(row.Text, commandEchoReference)
					if row.Offset != at || row.Text == "" && !told {
						t.Fatalf("%d after, split at %d: row %+v passes over output from %d", after, split, row, at)
					}
					at, rows = row.EndOffset, rows+row.Text
				}
				if at != got.Tasks[0].Held {
					t.Fatalf("%d after, split at %d: rows end at %d of %+v", after, split, at, got.Tasks[0])
				}
				for _, text := range []string{joinOutputChunks(snapshot.Output.Chunks), view.Chunks[0].Text, rows} {
					rest := strings.ReplaceAll(text, commandEchoReference, "")
					if strings.Trim(rest, "ABCDE") != "" || later != "" && !strings.HasSuffix(rest, later[len(later)-1:]) {
						t.Fatalf("%d after, split at %d, then %q: output = %q", after, split, later, text)
					}
				}
			}
		}
	}
	if inside == 0 {
		t.Fatal("no buffer started inside the value")
	}
}

func TestCommandOutputNeverFallsBackToRawOnProjectionFailure(t *testing.T) {
	h := commandEchoHarness(t, DefaultRingBufferBytes)
	h.write("stdout", projectionSecret)
	h.reg.Output.SetCaptureProjector(nil)
	snapshot, err := h.reg.Output.ReadCommandOutput(t.Context(), "s1", "h1", 0)
	if err != nil {
		t.Fatalf("read command output: %v", err)
	}
	if text := joinOutputChunks(snapshot.Output.Chunks); text != captureUnavailableText {
		t.Fatalf("missing projector exposed raw output: %q", text)
	}
}

// Wherever a limit stops the screening, the read shows what was screened before
// it, in the words of the whole screening, and says that the rest is missing.
func TestCommandOutputStoppedByALimitShowsItsScreenedBeginning(t *testing.T) {
	guidance.SetGuidanceRenderer(prompts.NewGuidanceRenderer(prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{})))
	t.Cleanup(func() { guidance.SetGuidanceRenderer(nil) })
	h := commandEchoHarness(t, DefaultRingBufferBytes)
	line := strings.Repeat("ordinary é text ", 600) + projectionSecret + "\n"
	raw := strings.Repeat(line, DefaultRingBufferBytes/len(line))
	h.write("stdout", raw)
	read := func() string {
		snapshot, err := h.reg.Output.ReadCommandOutput(t.Context(), "s1", "h1", 0)
		if err != nil || snapshot.Output.Next != int64(len(raw)) {
			t.Fatalf("read command output: next %d of %d, %v", snapshot.Output.Next, len(raw), err)
		}
		text := joinOutputChunks(snapshot.Output.Chunks)
		if strings.Contains(text, projectionSecret) || !utf8.ValidString(text) {
			t.Fatal("the output shows a secret or half a character")
		}
		return text
	}
	whole := read()
	notice, err := guidance.RenderGuidance(t.Context(), guidance.UtilityBackgroundOutputUncheckedRef, nil)
	if err != nil {
		t.Fatalf("render notice: %v", err)
	}
	memory, err := h.reg.Output.screenMemory()
	if err != nil {
		t.Fatalf("projection memory: %v", err)
	}
	var complete, partial int
	for free := int64(64 << 10); complete == 0 && free < memory.AvailableWorking(); free += 64 << 10 {
		release, err := memory.Reserve(t.Context(), memory.AvailableWorking()-free)
		if err != nil {
			t.Fatalf("occupy projection memory: %v", err)
		}
		text := read()
		release()
		begun, stopped := strings.CutSuffix(text, notice)
		switch {
		case text == whole:
			complete++
		case text == captureUnavailableText:
		case !stopped || !strings.HasPrefix(whole, strings.TrimSuffix(begun, "\n")):
			t.Fatalf("with %d bytes free the output is no screened beginning: %.200q ... %q", free, text, text[max(0, len(text)-200):])
		case begun != "":
			partial++
		}
	}
	if complete == 0 || partial == 0 {
		t.Fatalf("%d complete and %d partial reads, want both", complete, partial)
	}
}

func TestCommandOutputReleasesProjectionMemoryAndCoalescesWithheldRanges(t *testing.T) {
	h := commandEchoHarness(t, DefaultRingBufferBytes)
	h.proc.originTool = "command"
	h.write("stdout", projectionSecret)
	for i := 0; i < 20; i++ {
		snapshot, err := h.reg.Output.ReadCommandOutput(t.Context(), "s1", "h1", 0)
		if err != nil || !strings.Contains(joinOutputChunks(snapshot.Output.Chunks), commandEchoReference) {
			t.Fatalf("repeat projection: %+v %v", snapshot, err)
		}
	}
	memory, err := h.reg.Output.screenMemory()
	if err != nil || memory.InUse().Working != 0 || len(h.proc.withheld) != 1 {
		t.Fatalf("projection retained scratch: err=%v usage=%+v spans=%d", err, memory.InUse(), len(h.proc.withheld))
	}
	view, err := h.reg.Output.ReadOutput(t.Context(), "s1", "h1")
	if err != nil || len(view.Chunks) != 1 || !strings.Contains(view.Chunks[0].Text, commandEchoReference) {
		t.Fatalf("Den projection: %+v %v", view, err)
	}
	snapshot, err := h.reg.Snapshot(t.Context(), "s1", "h1", 0)
	if err != nil || !strings.Contains(snapshot.Output, commandEchoReference) {
		t.Fatalf("snapshot projection: %+v %v", snapshot, err)
	}
}

func TestCommandOutputAdmissionFailureReleasesScratchAndSuppressesBytes(t *testing.T) {
	h := commandEchoHarness(t, DefaultRingBufferBytes)
	h.write("stdout", projectionSecret)
	memory, err := h.reg.Output.screenMemory()
	if err != nil {
		t.Fatalf("projection memory: %v", err)
	}
	reserved := memory.AvailableWorking() - 100
	release, err := memory.Reserve(t.Context(), reserved)
	if err != nil {
		t.Fatalf("occupy projection memory: %v", err)
	}
	snapshot, err := h.reg.Output.ReadCommandOutput(t.Context(), "s1", "h1", 0)
	if err != nil || joinOutputChunks(snapshot.Output.Chunks) != captureUnavailableText || memory.InUse().Working != reserved {
		t.Fatalf("admission failure exposed bytes or retained scratch: err=%v output=%+v usage=%+v", err, snapshot.Output, memory.InUse())
	}
	release()
	if memory.InUse().Working != 0 {
		t.Fatalf("projection memory retained: %+v", memory.InUse())
	}
}
