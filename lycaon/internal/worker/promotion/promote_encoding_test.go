package promotion

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/testbaseline"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/textfile"
	"github.com/lycaon/lycaon/internal/worker"
	"github.com/lycaon/lycaon/pkg/api"
)

// Two different changes in two encodings need a choice.
func TestWorkerPromoteRefusesEncodingChangesWithoutWriting(t *testing.T) {
	primary := t.TempDir()
	branch := t.TempDir()
	path := "notes.txt"
	before := testutil.EncodeTextFixture(t, "before\n", textfile.UTF16LEBOM)
	after := testutil.EncodeTextFixture(t, "after\n", textfile.UTF8)
	testutil.FailErr(t, "write primary", os.WriteFile(filepath.Join(primary, path), before, 0o600))
	baseline := testbaseline.Capture(t, "root", primary)
	before = testutil.EncodeTextFixture(t, "changed in the project\n", textfile.UTF16LEBOM)
	testutil.FailErr(t, "change primary", os.WriteFile(filepath.Join(primary, path), before, 0o600))
	testutil.FailErr(t, "write branch", os.WriteFile(filepath.Join(branch, path), after, 0o600))

	task := promoteTask(t, primary, branch, nil, []string{path})
	task.WorkspaceBaselinePath = baseline
	assessment, err := worker.AssessPromotePaths3Way(
		context.Background(), nil, worker.ChatResults{SessionID: "sess-1"}, task, []string{path},
	)
	testutil.FailErr(t, "assess promote", err)
	if len(assessment.Conflicts) != 1 || len(assessment.MergeResults) != 0 {
		t.Fatalf("assessment=%+v", assessment)
	}
	if assessment.Conflicts[0].Reason != api.WorkerPromoteReasonEncodingChanged {
		t.Fatalf("reason=%q", assessment.Conflicts[0].Reason)
	}
	got, err := os.ReadFile(filepath.Join(primary, path))
	testutil.FailErr(t, "read unchanged primary", err)
	if !bytes.Equal(got, before) {
		t.Fatalf("primary changed: got=%x want=%x", got, before)
	}
}
