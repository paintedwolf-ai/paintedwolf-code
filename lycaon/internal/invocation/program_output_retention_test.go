package invocation_test

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/invocation"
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
