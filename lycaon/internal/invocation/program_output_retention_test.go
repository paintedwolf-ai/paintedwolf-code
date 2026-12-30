package invocation_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/outputspace"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

type outputsFixture struct {
	programReceiptFixture
	outputs         *invocation.ProgramOutputRetention
	quota           *outputQuota
	root, dir, call string
}

func newOutputsFixture(t *testing.T) outputsFixture {
	t.Helper()
	f := outputsFixture{programReceiptFixture: newProgramReceiptFixture(t), quota: &outputQuota{}, root: t.TempDir(), dir: t.TempDir()}
	f.call = f.child(t).Invocation().Identity.ExecutionID
	f.outputs = f.reopen(t, f.session)
	return f
}

func (f outputsFixture) reopen(t *testing.T, session string) *invocation.ProgramOutputRetention {
	t.Helper()
	outputs, err := invocation.NewProgramOutputRetention(t.Context(), f.recorder, blobstore.Store{Root: f.root}, session, f.dir, f.quota)
	testutil.FailErr(t, "open outputs", err)
	return outputs
}

func (f outputsFixture) store(t *testing.T, body string) *tooloutput.StreamSpill {
	t.Helper()
	store := f.recorder.ProgramBlobStore(t.Context(), blobstore.Store{Root: f.root})
	spill, err := tooloutput.RetainScreenedStream(t.Context(), tooloutput.ScreenedReader(io.NopCloser(bytes.NewBufferString(body))), tooloutput.StreamSpillOptions{Store: store, ClaimID: f.call, MaximumBytes: 1 << 20, PreviewBytes: 4, Published: true, Admission: f.quota, WorkingMemory: f.quota, RetainedState: f.quota})
	testutil.FailErr(t, "store text", err)
	return spill
}

func (f outputsFixture) attach(t *testing.T, stream, reference, body string) string {
	t.Helper()
	_, err := f.outputs.Attach(t.Context(), f.program, invocation.RetainedOutput{ExecutionID: f.call, Stream: stream, Reference: reference, Complete: true}, f.store(t, body))
	testutil.FailErr(t, "attach text", err)
	var id string
	testutil.FailErr(t, "find row", f.database.QueryRowContext(t.Context(), `SELECT id FROM invocation_program_outputs WHERE program_id=? AND reference=?`, f.program, reference).Scan(&id))
	return id
}

// storedBodies counts the text files of the store, whatever their names.
func (f outputsFixture) storedBodies(t *testing.T) int {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(f.root, tooloutput.ToolOutputSpillDir))
	if errors.Is(err, os.ErrNotExist) {
		return 0
	}
	testutil.FailErr(t, "list stored texts", err)
	bodies := 0
	for _, entry := range entries {
		if entry.IsDir() && len(entry.Name()) == 64 {
			bodies++
		}
	}
	return bodies
}

func TestAttachedOutputIsReadFromItsRow(t *testing.T) {
	f := newOutputsFixture(t)
	f.attach(t, "stdout", "output:first", "screened complete output")
	if *f.quota != (outputQuota{}) {
		t.Fatalf("attached text is still reserved: %+v", f.quota)
	}
	if got := readOutput(t, f.reopen(t, f.session), f.session, f.program, "output:first"); got != "screened complete output" {
		t.Fatalf("read %q", got)
	}

	foreign := f.reopen(t, "foreign-session")
	spill := f.store(t, "other")
	if _, err := foreign.Attach(t.Context(), f.program, invocation.RetainedOutput{ExecutionID: f.call, Stream: "stderr", Reference: "output:foreign", Complete: true}, spill); err == nil {
		t.Fatal("another session attached to this program")
	}
	testutil.FailErr(t, "discard refused text", spill.Close())
	if _, err := foreign.Open(t.Context(), "foreign-session", f.program, "output:first"); err == nil {
		t.Fatal("another session read this program's output")
	}
	if _, err := f.outputs.Open(t.Context(), "foreign-session", f.program, "output:first"); err == nil {
		t.Fatal("output read under another session's name")
	}
}

func TestUnrecordedOutputLeavesNothing(t *testing.T) {
	f := newOutputsFixture(t)
	_, err := f.database.ExecContext(t.Context(), `CREATE TRIGGER fixture_output_fault BEFORE INSERT ON invocation_program_outputs BEGIN SELECT RAISE(ABORT,'fixture output failure'); END`)
	testutil.FailErr(t, "install output ledger failure", err)
	spill := f.store(t, "bytes no row names")
	if _, err := f.outputs.Attach(t.Context(), f.program, invocation.RetainedOutput{ExecutionID: f.call, Stream: "stdout", Reference: "output:lost", Complete: true}, spill); err == nil {
		t.Fatal("ledger failure reported an attachment")
	}
	testutil.FailErr(t, "discard text", spill.Close())
	if bodies := f.storedBodies(t); *f.quota != (outputQuota{}) || bodies != 0 {
		t.Fatalf("failed attachment left %d texts and %+v", bodies, f.quota)
	}
}

// Equal texts are stored once; giving up one of them leaves the other readable.
func TestRemovedOutputLeavesTextThatAnotherRowNames(t *testing.T) {
	f := newOutputsFixture(t)
	first, second := f.attach(t, "stdout", "output:first", "same text"), f.attach(t, "stderr", "output:second", "same text")
	published := scratch.CommandOutput{ProgramID: f.program, ExecutionID: f.call, Stream: "stdout"}
	testutil.FailErr(t, "publish copy", scratch.PublishCommandOutput(f.dir, published, bytes.NewBufferString("same text")))

	remove := func(id string) {
		t.Helper()
		_, err := f.database.ExecContext(t.Context(), `UPDATE invocation_program_outputs SET state='releasing' WHERE id=?`, id)
		testutil.FailErr(t, "give up text", err)
		testutil.FailErr(t, "remove text", f.outputs.Remove(t.Context(), id))
		testutil.FailErr(t, "remove text again", f.outputs.Remove(t.Context(), id))
	}
	remove(first)
	if _, err := f.outputs.Open(t.Context(), f.session, f.program, "output:first"); !errors.Is(err, invocation.ErrOutputReleased) {
		t.Fatalf("read of a released text: %v", err)
	}
	path, err := published.Path()
	testutil.FailErr(t, "path of the copy", err)
	if _, err := os.Lstat(filepath.Join(f.dir, filepath.FromSlash(path))); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("published copy is still there: %v", err)
	}
	if got := readOutput(t, f.outputs, f.session, f.program, "output:second"); got != "same text" {
		t.Fatalf("other text = %q", got)
	}
	remove(second)
	if bodies := f.storedBodies(t); bodies != 0 {
		t.Fatalf("%d texts are left", bodies)
	}
}

func TestBatchReleaseOfSharedTextFreesAllRowsAndFiles(t *testing.T) {
	for _, tc := range []struct {
		name string
		rows int
	}{
		{name: "two_rows", rows: 2},
		{name: "three_rows", rows: 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOutputsFixture(t)
			var publishedPaths []string
			for i := range tc.rows {
				execID := f.call
				stream := "stdout"
				switch i {
				case 1:
					stream = "stderr"
				case 2:
					execID = f.child(t).Invocation().Identity.ExecutionID
				}
				ref := "output:shared-" + stream + "-" + execID
				_, err := f.outputs.Attach(t.Context(), f.program, invocation.RetainedOutput{ExecutionID: execID, Stream: stream, Reference: ref, Complete: true}, f.store(t, "identical shared text"))
				testutil.FailErr(t, "attach text", err)
				pub := scratch.CommandOutput{ProgramID: f.program, ExecutionID: execID, Stream: stream}
				testutil.FailErr(t, "publish copy", scratch.PublishCommandOutput(f.dir, pub, bytes.NewBufferString("identical shared text")))
				rel, err := pub.Path()
				testutil.FailErr(t, "published path", err)
				publishedPaths = append(publishedPaths, filepath.Join(f.dir, filepath.FromSlash(rel)))
			}
			_, err := f.database.ExecContext(t.Context(), `UPDATE invocation_programs SET settled_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now') WHERE id = ?`, f.program)
			testutil.FailErr(t, "settle program", err)
			for step := 1; step <= 2; step++ {
				id := fmt.Sprintf("step-%d", step)
				now := time.Now().UTC().Add(time.Duration(step) * time.Minute).Format(time.RFC3339Nano)
				_, err := f.database.ExecContext(t.Context(), `INSERT INTO session_entries (id, session_id, ord, created_at) VALUES (?, ?, ?, ?)`, id, f.session, step, now)
				testutil.FailErr(t, "insert session entry", err)
				_, err = f.database.ExecContext(t.Context(),
					`INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, seq, ord, ts, tool_calls_json)
					VALUES (?, ?, ?, 'assistant', '', 'model', 'none', 'untrusted', ?, ?, ?, '[{}]')`,
					id, id, f.session, step, step, now)
				testutil.FailErr(t, "insert model step", err)
			}
			var keptBefore int64
			testutil.FailErr(t, "sum kept before", f.database.QueryRowContext(t.Context(), `SELECT COALESCE(SUM(retained_bytes), 0) FROM invocation_program_outputs`).Scan(&keptBefore))
			if keptBefore <= 0 {
				t.Fatalf("kept bytes before release = %d, want > 0", keptBefore)
			}
			space := f.recorder.OutputSpace(f.session, outputspace.Limits{Total: keptBefore, Result: 0, Start: 0})
			testutil.FailErr(t, "connect output space", space.Connect(t.Context(), f.outputs.Remove))
			release, err := space.ReserveText(t.Context(), keptBefore)
			testutil.FailErr(t, "evict shared batch", err)
			release()

			var keptAfter int64
			testutil.FailErr(t, "sum kept after", f.database.QueryRowContext(t.Context(), `SELECT COALESCE(SUM(retained_bytes), 0) FROM invocation_program_outputs`).Scan(&keptAfter))
			if keptAfter != 0 {
				t.Fatalf("kept bytes after batch release = %d, want 0", keptAfter)
			}
			var unreleased int
			testutil.FailErr(t, "count unreleased rows", f.database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM invocation_program_outputs WHERE state != 'released' OR retained_bytes != 0`).Scan(&unreleased))
			if unreleased != 0 {
				t.Fatalf("%d rows remained unreleased or charged", unreleased)
			}
			if bodies := f.storedBodies(t); bodies != 0 {
				t.Fatalf("%d stored texts remain on disk", bodies)
			}
			for _, p := range publishedPaths {
				if _, err := os.Lstat(p); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("published file %s still on disk: %v", p, err)
				}
			}
		})
	}
}

type spaceAdmission struct{ space *outputspace.Space }

func (a spaceAdmission) ReserveKept(ctx context.Context, part tooloutput.KeptPart, bytes int64) (func(), error) {
	if part == tooloutput.KeptText {
		return a.space.ReserveText(ctx, bytes)
	}
	return a.space.ReserveEntry(ctx, bytes)
}

func (a spaceAdmission) ReserveFreeKept(ctx context.Context, part tooloutput.KeptPart, bytes int64) (func(), error) {
	if part == tooloutput.KeptText {
		return a.space.ReserveFreeText(ctx, bytes)
	}
	return a.space.ReserveFreeEntry(ctx, bytes)
}

func (a spaceAdmission) NewKeptHold() tooloutput.KeptHold {
	return &spaceKeptHoldAdapter{hold: a.space.NewKeptHold()}
}

type spaceKeptHoldAdapter struct{ hold *outputspace.Hold }

func (h *spaceKeptHoldAdapter) ReserveKept(ctx context.Context, part tooloutput.KeptPart, bytes int64) error {
	if part == tooloutput.KeptText {
		return h.hold.ReserveText(ctx, bytes)
	}
	return h.hold.ReserveEntry(ctx, bytes)
}

func (h *spaceKeptHoldAdapter) ReserveFreeKept(ctx context.Context, part tooloutput.KeptPart, bytes int64) error {
	if part == tooloutput.KeptText {
		return h.hold.ReserveFreeText(ctx, bytes)
	}
	return h.hold.ReserveFreeEntry(ctx, bytes)
}

func (h *spaceKeptHoldAdapter) Settle(commit func() error) error { return h.hold.Settle(commit) }
func (h *spaceKeptHoldAdapter) Close()                           { h.hold.Close() }

func TestRetainScreenedStreamAtLimitDoesNotDeleteOrCutOnSpeculation(t *testing.T) {
	cases := []struct {
		name      string
		payload   []byte
		textBytes int64
	}{
		{name: "empty", payload: nil, textBytes: 0},
		{name: "short", payload: bytes.Repeat([]byte("a"), 100), textBytes: 200},
		{name: "exact_block", payload: bytes.Repeat([]byte("b"), 64<<10), textBytes: 2 * (64 << 10)},
	}
	for _, tc := range cases {
		for _, withOlder := range []bool{false, true} {
			sub := tc.name + "_without_older"
			if withOlder {
				sub = tc.name + "_with_older"
			}
			t.Run(sub, func(t *testing.T) {
				f := newOutputsFixture(t)
				var olderKept int64
				if withOlder {
					_, err := f.outputs.Attach(t.Context(), f.program, invocation.RetainedOutput{
						ExecutionID: f.call,
						Stream:      "stdout",
						Reference:   "output:older",
						Complete:    true,
					}, f.store(t, "older kept output"))
					testutil.FailErr(t, "attach older output", err)
					_, err = f.database.ExecContext(t.Context(), `UPDATE invocation_programs SET settled_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now') WHERE id = ?`, f.program)
					testutil.FailErr(t, "settle older program", err)
					for step := 1; step <= 2; step++ {
						id := fmt.Sprintf("step-%d", step)
						now := time.Now().UTC().Add(time.Duration(step) * time.Minute).Format(time.RFC3339Nano)
						_, err := f.database.ExecContext(t.Context(), `INSERT INTO session_entries (id, session_id, ord, created_at) VALUES (?, ?, ?, ?)`, id, f.session, step, now)
						testutil.FailErr(t, "insert session entry", err)
						_, err = f.database.ExecContext(t.Context(),
							`INSERT INTO messages (id, entry_id, session_id, role, content, origin, authority, trust_tier, seq, ord, ts, tool_calls_json)
							VALUES (?, ?, ?, 'assistant', '', 'model', 'none', 'untrusted', ?, ?, ?, '[{}]')`,
							id, id, f.session, step, step, now)
						testutil.FailErr(t, "insert model step", err)
					}
					testutil.FailErr(t, "sum older kept", f.database.QueryRowContext(t.Context(), `SELECT COALESCE(SUM(retained_bytes), 0) FROM invocation_program_outputs`).Scan(&olderKept))
					if olderKept <= 0 {
						t.Fatalf("older kept bytes = %d, want > 0", olderKept)
					}
				}

				// Frame bytes for a published entry (2 * RetainedFrameBytes) plus the exact
				// text bytes the stream actually reads, with zero extra room for a speculative
				// ahead-of-read block.
				const entryFrame = 2 * tooloutput.RetainedFrameBytes
				total := olderKept + entryFrame + tc.textBytes
				space := f.recorder.OutputSpace(f.session, outputspace.Limits{Total: total, Result: 0, Start: 0})
				var removed []string
				testutil.FailErr(t, "connect output space", space.Connect(t.Context(), func(ctx context.Context, id string) error {
					removed = append(removed, id)
					return f.outputs.Remove(ctx, id)
				}))

				out, err := tooloutput.RetainScreenedStream(t.Context(), tooloutput.ScreenedReader(io.NopCloser(bytes.NewReader(tc.payload))), tooloutput.StreamSpillOptions{
					Store:         blobstore.Store{Root: f.root, Dir: tooloutput.ToolOutputSpillDir},
					ClaimID:       "stream-at-limit-" + sub,
					MaximumBytes:  1 << 20,
					PreviewBytes:  64,
					Published:     true,
					Admission:     spaceAdmission{space: space},
					WorkingMemory: f.quota,
					RetainedState: f.quota,
				})
				testutil.FailErr(t, "retain stream at limit", err)
				defer func() { _ = out.Close() }()

				if !out.Complete || out.Failure != nil {
					t.Fatalf("stream at limit was cut: complete=%t failure=%v", out.Complete, out.Failure)
				}
				if out.Blob.Size != int64(len(tc.payload)) {
					t.Fatalf("retained size = %d, want %d", out.Blob.Size, len(tc.payload))
				}
				if len(removed) != 0 {
					t.Fatalf("older output deleted on speculation: removed=%v", removed)
				}
				if withOlder {
					var present int
					testutil.FailErr(t, "count present older rows", f.database.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM invocation_program_outputs WHERE state = 'present'`).Scan(&present))
					if present != 1 {
						t.Fatalf("older output state changed: present=%d, want 1", present)
					}
				}
			})
		}
	}
}
