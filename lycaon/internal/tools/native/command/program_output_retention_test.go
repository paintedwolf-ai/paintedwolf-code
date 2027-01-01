package command

import (
	"bytes"
	"errors"
	"testing"

	"github.com/lycaon/lycaon/internal/blobstore"
	"github.com/lycaon/lycaon/internal/captureprojection"
	"github.com/lycaon/lycaon/internal/invocation"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

type failAfterReader struct {
	data []byte
	err  error
}

func (r *failAfterReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, r.err
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func TestRetainScreenedOutputFailureReleasesQuotaAndClaim(t *testing.T) {
	runtime := &ProgramRuntime{
		Recorder:  invocation.NewSQLRecorder(testdbfixture.Open(t, "output-fail.db")),
		Blobs:     blobstore.Store{Root: t.TempDir()},
		Projector: captureprojection.New(&secretmatch.Matcher{}, nil),
	}
	account := runtime.sessionResources("session")
	memory, err := toolcontract.NewProgramMemory(toolcontract.ProgramMemoryLimits{Working: 32 << 20, State: 64 << 20})
	testutil.FailErr(t, "program memory", err)
	run := &programRun{memory: memory}
	run.root.Identity.ProgramID = "program-fail"

	// Non-limit mid-stream failure after spilling past the 4 KiB preview must close
	// the spill and return its session quota.
	readFault := errors.New("stream read fault")
	payload := bytes.Repeat([]byte("screened data\n"), 2048)
	spill, _, err := runtime.retainScreenedOutput(
		t.Context(), run,
		&failAfterReader{data: payload, err: readFault},
		false, "stdout", 1<<20, captureprojection.Scope{SessionID: "session"}, nil,
	)
	if spill != nil {
		_ = spill.Close()
		t.Fatalf("failed stream returned non-nil spill: %+v", spill)
	}
	if !errors.Is(err, readFault) {
		t.Fatalf("err = %v, want %v", err, readFault)
	}
	_ = account

	// Valid contrast: a clean stream retains and closes cleanly.
	run.root.Identity.ProgramID = "program-ok"
	cleanSpill, _, err := runtime.retainScreenedOutput(
		t.Context(), run,
		bytes.NewReader(payload),
		false, "stdout", 1<<20, captureprojection.Scope{SessionID: "session"}, nil,
	)
	testutil.FailErr(t, "retain clean stream", err)
	if cleanSpill == nil {
		t.Fatal("clean stream returned nil spill")
	}
	testutil.FailErr(t, "close clean spill", cleanSpill.Close())
}
