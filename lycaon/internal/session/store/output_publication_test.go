package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strings"
	"syscall"
	"testing"

	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestRetryStagingOriginalModelOutput(t *testing.T) {
	// An injected system-wide shortage latches the process controller. Give that
	// state the same lifetime as this fixture.
	const child = "LYCAON_TEST_OUTPUT_STAGING_FAULTS"
	if os.Getenv(child) != "1" {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestRetryStagingOriginalModelOutput$", "-test.v")
		cmd.Env = append(os.Environ(), child+"=1")
		log, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("output staging child: %v\n%s", err, log)
		}
		t.Logf("%s", log)
		return
	}

	for _, tc := range []struct {
		name    string
		cause   error
		recover bool
		calls   int
	}{
		{"recover process limit", syscall.EMFILE, true, 3}, {"system limit", syscall.ENFILE, false, 3}, {"other storage failure", syscall.EACCES, false, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			input := ModelOutput{ID: "first", Content: "original response"}
			calls := 0
			output, err := publishModelOutput(context.Background(), input, func(_ context.Context, v ModelOutput) (ModelOutput, error) {
				calls++
				if !reflect.DeepEqual(v, input) {
					t.Fatal("response identity changed")
				}
				if tc.recover && calls == 3 {
					return v, nil
				}
				return ModelOutput{}, &outputStagingError{fmt.Errorf("private/path: %w", tc.cause)}
			})
			if calls != tc.calls {
				t.Fatalf("calls = %d", calls)
			}
			if tc.recover {
				if err != nil || !reflect.DeepEqual(output, input) {
					t.Fatalf("failed to publish: %v", err)
				}
			} else if !errors.Is(err, tc.cause) || strings.Contains(err.Error(), "private/path") {
				t.Fatalf("incorrect failure: %v", err)
			}
		})
	}
}

func TestModelOutputStagingFailureLeavesTheResponseUnpublished(t *testing.T) {
	st := openTurnSQLStore(t)
	ctx := t.Context()
	sess, err := st.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
	testutil.FailErr(t, "create session", err)
	turn, err := st.Turns.BeginTurn(ctx, TurnStart{SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: "{}", SubmissionIDs: []string{testdbseed.InsertPromptReceipt(t, st.DB(), sess.ID, string(TurnOriginUser))}})
	testutil.FailErr(t, "begin turn", err)
	input := ModelOutput{
		ID: "output", TurnAttemptID: turn.Attempt.ID, SessionID: sess.ID,
		Iteration: 1, MessageID: "message", Content: "Original response.",
	}

	dataDir := st.core.dataDir
	blocked := filepath.Join(t.TempDir(), "private-storage-path")
	testutil.FailErr(t, "obstruct output storage", os.WriteFile(blocked, nil, 0o600))
	st.SetDataDir(blocked)
	output, err := st.Turns.SettleModelOutput(ctx, input)
	var unpublished interface{ UnpublishedModelOutput() bool }
	if !reflect.DeepEqual(output, ModelOutput{}) || !errors.As(err, &unpublished) || !unpublished.UnpublishedModelOutput() ||
		!errors.Is(err, syscall.ENOTDIR) || strings.Contains(err.Error(), blocked) {
		t.Fatalf("expected a typed, path-free unpublished output failure: output=%+v err=%v", output, err)
	}
	iteration, err := st.Turns.SettledModelOutputIteration(ctx, turn.Attempt.ID)
	testutil.FailErr(t, "read iteration after blocked staging", err)
	if iteration != 0 {
		t.Fatalf("failed staging published iteration %d", iteration)
	}

	st.SetDataDir(dataDir)
	output, err = st.Turns.SettleModelOutput(ctx, input)
	testutil.FailErr(t, "publish same response after restoring storage", err)
	if output.ID != input.ID || output.Content != input.Content || output.Iteration != input.Iteration {
		t.Fatalf("publication changed the response: %+v", output)
	}
}
