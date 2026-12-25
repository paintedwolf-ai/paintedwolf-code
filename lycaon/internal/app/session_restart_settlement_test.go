package app

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/session/promptinput"
	"github.com/lycaon/lycaon/internal/session/store"
	"github.com/lycaon/lycaon/internal/session/turnkind"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestServeRecoverySettlesPersistedBusySession(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	t.Setenv("LYCAON_TEST", "1")
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	if !t.Run("first host", func(t *testing.T) {
		seed := testdbfixture.OpenPath(t, cfg.DBPath)
		testdbseed.InsertSession(t, seed, "interrupted", testdbseed.DefaultProjectID)
		_, err := seed.ExecContext(t.Context(), "UPDATE sessions SET status = 'busy' WHERE id = 'interrupted'")
		testutil.FailErr(t, "persist active session", err)
	}) {
		return
	}
	host, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "reopen host", err)
	t.Cleanup(func() { _ = host.Close() })
	testutil.FailErr(t, "start recovered host", host.startRunners(t.Context()))
	var status api.SessionStatus
	testutil.FailErr(t, "read recovered status", host.DB.QueryRowContext(t.Context(), "SELECT status FROM sessions WHERE id = 'interrupted'").Scan(&status))
	if status != api.SessionStatusIdle {
		t.Fatalf("recovered status = %q", status)
	}
}

func TestServeRecoveryRunsHealthyChatAlongsideUnreadableAndSealedPrompts(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	t.Setenv("LYCAON_TEST", "1")
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())

	healthyRaw, err := json.Marshal(promptinput.Input{
		TurnKind:     turnkind.User,
		Text:         "Explain main.go.",
		Continuation: true,
	})
	testutil.FailErr(t, "encode healthy prompt", err)

	workspaceDirs := map[string]string{
		"corrupt-chat": t.TempDir(),
		"sealed-chat":  t.TempDir(),
		"healthy-chat": t.TempDir(),
	}

	if !t.Run("seed three chats", func(t *testing.T) {
		seed := testdbfixture.OpenPath(t, cfg.DBPath)
		now := time.Now().UTC().Format(time.RFC3339Nano)
		for _, tc := range []struct {
			sessionID, scratchName, submissionID, inputJSON string
		}{
			{"corrupt-chat", "corruptaaa", "sub-corrupt", `"not-a-prompt-input"`},
			{"sealed-chat", "sealedaaaa", "sub-sealed", `"pw-recovery-v1:AAAA"`},
			{"healthy-chat", "healthyaaa", "sub-healthy", string(healthyRaw)},
		} {
			testdbseed.InsertSession(t, seed, tc.sessionID, testdbseed.DefaultProjectID)
			_, err := seed.ExecContext(t.Context(), `UPDATE sessions SET scratch_name = ? WHERE id = ?`, tc.scratchName, tc.sessionID)
			testutil.FailErr(t, "set scratch_name for "+tc.sessionID, err)
			testdbseed.BindSessionWorkspace(t, seed, tc.sessionID, workspaceDirs[tc.sessionID])
			_, err = seed.ExecContext(t.Context(),
				`INSERT INTO prompt_submissions (id, session_id, project_id, input_digest, input_json, status, origin, submitted_by, admission_seq, created_at)
				 VALUES (?, ?, ?, ?, ?, 'queued', 'user', ?, 1, ?)`,
				tc.submissionID, tc.sessionID, testdbseed.DefaultProjectID, tc.submissionID, tc.inputJSON, testdbseed.OwnerID(t, seed), now,
			)
			testutil.FailErr(t, "seed "+tc.submissionID, err)
		}
	}) {
		return
	}

	host, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "reopen host", err)
	t.Cleanup(func() { _ = host.Close() })
	testutil.FailErr(t, "start recovered host", host.startRunners(t.Context()))

	waitTerminal := func(submissionID string) (status store.PromptSubmissionStatus, errMsg string) {
		t.Helper()
		testutil.WaitFor(t, "wait for "+submissionID, func() bool {
			var s string
			err := host.DB.QueryRowContext(t.Context(),
				`SELECT status, error FROM prompt_submissions WHERE id = ?`, submissionID,
			).Scan(&s, &errMsg)
			if err != nil {
				return false
			}
			status = store.PromptSubmissionStatus(s)
			return status == store.PromptSubmissionComplete || status == store.PromptSubmissionFailed
		})
		return status, errMsg
	}

	healthyStatus, healthyErr := waitTerminal("sub-healthy")
	if healthyStatus != store.PromptSubmissionComplete {
		t.Fatalf("healthy chat status = %s (err=%q), want complete", healthyStatus, healthyErr)
	}
	var healthyKind string
	testutil.FailErr(t, "read healthy user message", host.DB.QueryRowContext(t.Context(),
		`SELECT kind FROM messages WHERE session_id = 'healthy-chat' AND role = 'user'`,
	).Scan(&healthyKind))
	if healthyKind == string(api.MessageKindUserContinuation) {
		t.Fatalf("healthy prompt ran as continuation after restart: kind=%q", healthyKind)
	}

	corruptStatus, corruptErr := waitTerminal("sub-corrupt")
	if corruptStatus != store.PromptSubmissionFailed || !strings.Contains(corruptErr, "stored prompt input is invalid") {
		t.Fatalf("corrupt chat = (%s, %q), want failed with invalid input error", corruptStatus, corruptErr)
	}

	sealedStatus, sealedErr := waitTerminal("sub-sealed")
	if sealedStatus != store.PromptSubmissionFailed || !strings.Contains(sealedErr, "protected recovery input is unavailable") {
		t.Fatalf("sealed chat = (%s, %q), want failed with unavailable recovery input error", sealedStatus, sealedErr)
	}
}
