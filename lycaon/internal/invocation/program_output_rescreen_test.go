package invocation_test

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/tooloutput"
)

// scanFor finds text the way a screen reports it: as byte ranges of its input.
func scanFor(text string) invocation.OutputScan {
	return func(_ context.Context, output io.Reader) ([]invocation.ByteRange, error) {
		raw, err := io.ReadAll(output)
		if at := bytes.Index(raw, []byte(text)); at >= 0 {
			return []invocation.ByteRange{{Start: int64(at), End: int64(at + len(text))}}, err
		}
		return nil, err
	}
}

func TestRescreenMasksARetainedOutputInPlace(t *testing.T) {
	f := newProgramReceiptFixture(t)
	child := f.child(t)
	quota := &outputQuota{}
	root := t.TempDir()
	store := f.recorder.ProgramBlobStore(t.Context(), blobstore.Store{Root: root, Dir: tooloutput.ToolOutputSpillDir})
	outputs, err := invocation.NewProgramOutputRetention(t.Context(), f.recorder, store, f.session, quota)
	testutil.FailErr(t, "admit outputs", err)
	testutil.FailErr(t, "restore outputs", outputs.Restore(t.Context()))
	const secret = "late first\nlate second"
	text := "public opening\n" + secret + "\npublic closing\n"
	execution := child.Invocation().Identity.ExecutionID
	spill, err := tooloutput.RetainScreenedStream(t.Context(), tooloutput.ScreenedReader(io.NopCloser(strings.NewReader(text))), tooloutput.StreamSpillOptions{
		Store: store, ClaimID: execution, MaximumBytes: 256, PreviewBytes: 128, Admission: quota, WorkingMemory: quota, RetainedState: quota,
	})
	testutil.FailErr(t, "retain output", err)
	earlier := spill.Blob.ID
	output := invocation.RetainedOutput{ExecutionID: execution, Stream: "stdout", Reference: "output:late", Complete: true}
	_, err = outputs.Attach(t.Context(), f.program, output, spill)
	testutil.FailErr(t, "attach output", err)

	changed, err := outputs.Rescreen(t.Context(), scanFor(secret))
	testutil.FailErr(t, "screen again", err)
	if changed != 1 {
		t.Fatalf("%d outputs changed, want 1", changed)
	}
	const want = "public opening\n**********\n***********\npublic closing\n"
	read := func(from *invocation.ProgramOutputRetention) string {
		t.Helper()
		opened, err := from.Open(t.Context(), f.session, f.program, output.Reference)
		testutil.FailErr(t, "open output", err)
		raw, err := io.ReadAll(opened.Reader)
		testutil.FailErr(t, "read output", err)
		testutil.FailErr(t, "close output", opened.Reader.Close())
		return string(raw)
	}
	if got := read(outputs); got != want {
		t.Fatalf("output is %q, want %q", got, want)
	}
	var preview string
	var redacted bool
	testutil.FailErr(t, "read preview", f.database.QueryRowContext(t.Context(), `SELECT preview, redacted FROM invocation_program_outputs WHERE reference = ?`, output.Reference).Scan(&preview, &redacted))
	if preview != want || !redacted {
		t.Fatalf("preview is %q, redacted %v", preview, redacted)
	}
	if _, err := store.Resolve(earlier); err == nil {
		t.Fatal("the earlier body is still stored")
	}
	restarted, err := invocation.NewProgramOutputRetention(t.Context(), f.recorder, store, f.session, &outputQuota{})
	testutil.FailErr(t, "admit outputs after a restart", err)
	testutil.FailErr(t, "restore after a restart", restarted.Restore(t.Context()))
	if got := read(restarted); got != want {
		t.Fatalf("output after a restart is %q, want %q", got, want)
	}
	if again, err := outputs.Rescreen(t.Context(), scanFor(secret)); err != nil || again != 0 {
		t.Fatalf("a second pass changed %d outputs: %v", again, err)
	}
}
