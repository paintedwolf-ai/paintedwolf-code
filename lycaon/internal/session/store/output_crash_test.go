package store

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/eventoutbox"
	"github.com/lycaon/lycaon/internal/events"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestOutputCrashBoundary(t *testing.T) {
	ctx := t.Context()
	if dir := os.Getenv("LYCAON_TEST_OUTPUT_CRASH_DIR"); dir != "" {
		db := testdbfixture.OpenPath(t, filepath.Join(dir, "profile.db"))
		s := NewSQL(db)
		s.SetDataDir(dir)
		testdbseed.InsertProjectRoot(t, db, testdbseed.DefaultProjectID, dir)
		sess, err := s.Sessions.Create(ctx, api.CreateSessionRequest{Posture: api.SessionPostureBuild}, testdbseed.DefaultProjectID)
		testutil.FailErr(t, "session", err)
		_, _, err = s.Submissions.PutPromptSubmission(ctx, PromptSubmission{ID: "submission", SessionID: sess.ID, ProjectID: sess.ProjectID, InputDigest: "fixture", InputJSON: "{}", Origin: PromptSubmissionOriginUser, SubmittedBy: sess.OwnerPersonID})
		testutil.FailErr(t, "submit", err)
		_, won, err := s.Submissions.ClaimPromptSubmission(ctx, "submission")
		testutil.FailErr(t, "claim", err)
		if !won {
			t.Fatal("claim lost")
		}
		run, err := s.Turns.BeginTurn(ctx, TurnStart{ID: "turn", SessionID: sess.ID, ProjectID: sess.ProjectID, Origin: TurnOriginUser, InputJSON: "{}", SubmissionIDs: []string{"submission"}})
		testutil.FailErr(t, "turn", err)
		marker := "{}"
		if os.Getenv("LYCAON_TEST_OUTPUT_MARKER") == "yes" {
			marker = fmt.Sprintf(`{"provider_completed_attempt_id":%q,"provider_completed_output_id":"gated-output"}`, run.Attempt.ID)
		}
		testutil.FailErr(t, "checkpoint", s.Turns.CheckpointTurn(ctx, run.Turn.ID, run.Attempt.ID, TurnPhaseModel, marker))
		// Terminate before defers, store Close or additional writes can run.
		os.Exit(72)
	}
	for _, tc := range []struct{ marker, want string }{{"no", "unconfirmed"}, {"yes", "provider completed"}} {
		t.Run(tc.marker, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv("LYCAON_CONFIG_DIR", dir)
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestOutputCrashBoundary$")
			cmd.Env = append(os.Environ(), "LYCAON_TEST_OUTPUT_CRASH_DIR="+dir, "LYCAON_TEST_OUTPUT_MARKER="+tc.marker)
			raw, err := cmd.CombinedOutput()
			var exitErr *exec.ExitError
			if !errors.As(err, &exitErr) || exitErr.ExitCode() != 72 {
				t.Fatalf("helper: %v %s", err, raw)
			}
			db := testdbfixture.OpenPath(t, filepath.Join(dir, "profile.db"))
			s := NewSQL(db)
			s.SetDataDir(dir)
			s.SetEventOutbox(eventoutbox.New(db, events.NewMemoryHub()), &events.Publisher{})
			var eventCount int
			testutil.FailErr(t, "read existing outbox", db.QueryRowContext(ctx, `SELECT count(*) FROM event_outbox`).Scan(&eventCount))
			queued, err := s.Submissions.RecoverPromptSubmissions(ctx, nil)
			testutil.FailErr(t, "submission recovery", err)
			if len(queued) != 0 {
				t.Fatalf("automatic redispatch: %v", queued)
			}
			for range 2 {
				recovering, err := s.Turns.RecoverTurns(ctx)
				testutil.FailErr(t, "turn recovery", err)
				if len(recovering) != 0 {
					t.Fatalf("unpublished turn offered for recovery: %+v", recovering)
				}
			}
			var eventsAfter int
			testutil.FailErr(t, "read recovered outbox", db.QueryRowContext(ctx, `SELECT count(*) FROM event_outbox`).Scan(&eventsAfter))
			if eventsAfter != eventCount {
				t.Fatalf("private recovery changed outbox size: before=%d after=%d", eventCount, eventsAfter)
			}
			var head, attempt, submission, reason, attemptReason, submissionReason string
			var outputs int
			testutil.FailErr(t, "audit", db.QueryRowContext(ctx, `SELECT t.status,a.status,p.status,t.error,a.error,p.error,(SELECT count(*) FROM model_outputs) FROM turns t JOIN turn_attempts a ON a.id=t.active_attempt_id JOIN turn_submissions ts ON ts.turn_id=t.id JOIN prompt_submissions p ON p.id=ts.submission_id WHERE t.id='turn'`).Scan(&head, &attempt, &submission, &reason, &attemptReason, &submissionReason, &outputs))
			if head != "interrupted" || attempt != head || submission != head || outputs != 0 || reason != attemptReason || reason != submissionReason || !strings.Contains(strings.ToLower(reason), tc.want) {
				t.Fatalf("states=%s/%s/%s reason=%q/%q/%q outputs=%d", head, attempt, submission, reason, attemptReason, submissionReason, outputs)
			}
		})
	}
}
