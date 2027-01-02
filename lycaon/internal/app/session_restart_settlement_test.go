package app

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/project"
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
	closeApp(t, host)
	testutil.FailErr(t, "start recovered host", host.startRunners(t.Context()))
	var status api.SessionStatus
	testutil.FailErr(t, "read recovered status", host.DB.QueryRowContext(t.Context(), "SELECT status FROM sessions WHERE id = 'interrupted'").Scan(&status))
	if status != api.SessionStatusIdle {
		t.Fatalf("recovered status = %q", status)
	}
}

// The engine starts and serves the other chats when the record of one chat with
// saved databases cannot be read.
func TestEngineStartsBesideAnUnreadableChatRecord(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	t.Setenv("LYCAON_TEST", "1")
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	if !t.Run("saved chats", func(t *testing.T) {
		seed := testdbfixture.OpenPath(t, cfg.DBPath)
		for id, name := range map[string]string{"damaged": "abcdefghij", "whole": "klmnopqrst"} {
			testdbseed.InsertSession(t, seed, id, testdbseed.DefaultProjectID)
			_, err := seed.ExecContext(t.Context(), "UPDATE sessions SET scratch_name = ? WHERE id = ?", name, id)
			testutil.FailErr(t, "folder assignment", err)
			dir := filepath.Join(filepath.Dir(cfg.DBPath), enginepaths.SessionDatabaseDirName, name)
			testutil.FailErr(t, "database folder", os.MkdirAll(dir, 0o700))
		}
		_, err := seed.ExecContext(t.Context(), "UPDATE sessions SET created_at = 'no date' WHERE id = 'damaged'")
		testutil.FailErr(t, "damage one record", err)
	}) {
		return
	}
	host, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "start", err)
	closeApp(t, host)
	testutil.FailErr(t, "serve", host.startRunners(t.Context()))
	sessions := store.NewSQL(host.DB).Sessions
	if _, err := sessions.Get(t.Context(), "whole"); err != nil {
		t.Errorf("the other chat: %v", err)
	}
	if _, err := sessions.Get(t.Context(), "damaged"); err == nil {
		t.Error("the damaged record was read")
	}
}

// The engine starts when the record of a project with a queued save is damaged.
// That project stays listed with its reason, its save says that it stopped, and
// the save of a whole project goes on.
func TestEngineStartsBesideASaveItCannotRead(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	t.Setenv("LYCAON_TEST", "1")
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	damages := map[string]string{
		"save's date":             `UPDATE project_promotions SET created_at = 'never' WHERE project_id = ?`,
		"project's date":          `UPDATE projects SET created_at = 'never' WHERE id = ?`,
		"trust":                   `UPDATE projects SET trust_enabled = '[1]' WHERE id = ?`,
		"folder's label":          `UPDATE project_roots SET label = 'scratch' WHERE project_id = ?`,
		"canceled save's folders": `UPDATE project_promotions SET stage_path = '/elsewhere', cancel_requested = 1 WHERE project_id = ?`,
		"whole":                   "",
	}
	ids, destinations := map[string]string{}, map[string]string{}
	for name := range damages {
		destinations[name] = t.TempDir()
	}
	if !t.Run("engine that ended", func(t *testing.T) {
		seed := testdbfixture.OpenPath(t, cfg.DBPath)
		projects := project.NewSQLRegistry(seed)
		for name, damage := range damages {
			draft, err := projects.Create(t.Context(), project.CreateParams{Draft: true})
			testutil.FailErr(t, "create draft", err)
			ids[name] = draft.ID
			_, err = project.NewPromotionEngine(projects, nil).Create(t.Context(), draft.ID, destinations[name], false)
			testutil.FailErr(t, "queue the save", err)
			if damage != "" {
				_, err = seed.ExecContext(t.Context(), damage, draft.ID)
				testutil.FailErr(t, "damage "+name, err)
			}
		}
	}) {
		return
	}
	host, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "start", err)
	closeApp(t, host)
	testutil.FailErr(t, "serve", host.startRunners(t.Context()))
	response := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/v1/projects", http.NoBody)
	request.Header.Set("Authorization", "Bearer test-token")
	host.Server.ServeHTTP(response, request)
	var listed api.ProjectListResponse
	testutil.FailErr(t, "read the projects", json.Unmarshal(response.Body.Bytes(), &listed))
	byID := map[string]api.Project{}
	for _, p := range listed.Projects {
		byID[p.ID] = p
	}
	for name, id := range ids {
		p, ok := byID[id]
		switch {
		case !ok:
			t.Errorf("%s: the project is not listed", name)
		case name == "whole":
			if p.IsDraft || p.Promotion != nil {
				t.Errorf("the save of the whole project did not go on: %+v", p.Promotion)
			}
		case p.Promotion == nil || p.Promotion.RecoveryCode == "":
			t.Errorf("%s: the save counts as running: %+v", name, p.Promotion)
		}
	}
}

// The save asked for during a turn goes on at the next start, though the engine
// ended in that turn.
func TestSaveGoesOnAfterACrashDuringATurn(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	t.Setenv("LYCAON_TEST", "1")
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	destination := t.TempDir()
	var projectID string
	if !t.Run("engine that crashed", func(t *testing.T) {
		seed := testdbfixture.OpenPath(t, cfg.DBPath)
		projects := project.NewSQLRegistry(seed)
		draft, err := projects.Create(t.Context(), project.CreateParams{Draft: true})
		testutil.FailErr(t, "create draft", err)
		projectID = draft.ID
		testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(draft.Roots[0].Path, "idea.txt"), []byte("idea"), 0o600))
		chats := store.NewSQL(seed).Sessions
		chat, err := chats.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, projectID)
		testutil.FailErr(t, "create chat", err)
		testutil.FailErr(t, "begin a turn", chats.SetSessionStatus(t.Context(), chat.ID, api.SessionStatusBusy))
		_, err = project.NewPromotionEngine(projects, nil).Create(t.Context(), projectID, destination, false)
		testutil.FailErr(t, "queue the save", err)
	}) {
		return
	}
	host, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "start again", err)
	closeApp(t, host)
	testutil.FailErr(t, "start recovered host", host.startRunners(t.Context()))
	got, err := project.NewSQLRegistry(host.DB).Get(t.Context(), projectID)
	testutil.FailErr(t, "read project", err)
	if got.IsDraft || got.Promotion != nil {
		t.Fatalf("the save did not go on: %#v", got.Promotion)
	}
}

// Messages sent before the engine ended run at the next start, before the save
// that was asked for after them.
func TestSaveAtAStartWaitsForTheMessagesBeforeIt(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	t.Setenv("LYCAON_TEST", "1")
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())
	destination := t.TempDir()
	messages := []string{uuid.NewString(), uuid.NewString()}
	var projectID string
	if !t.Run("engine that ended", func(t *testing.T) {
		seed := testdbfixture.OpenPath(t, cfg.DBPath)
		projects := project.NewSQLRegistry(seed)
		draft, err := projects.Create(t.Context(), project.CreateParams{Draft: true})
		testutil.FailErr(t, "create draft", err)
		projectID = draft.ID
		testutil.FailErr(t, "write draft", os.WriteFile(filepath.Join(draft.Roots[0].Path, "idea.txt"), []byte("idea"), 0o600))
		stores := store.NewSQL(seed)
		chat, err := stores.Sessions.Create(t.Context(), api.CreateSessionRequest{Posture: api.SessionPostureBuild}, projectID)
		testutil.FailErr(t, "create chat", err)
		for _, id := range messages {
			raw, err := json.Marshal(promptinput.Input{TurnKind: turnkind.User, Text: id, SubmissionID: id})
			testutil.FailErr(t, "encode a message", err)
			_, _, err = stores.Submissions.PutPromptSubmission(t.Context(), store.PromptSubmission{
				ID: id, SessionID: chat.ID, ProjectID: projectID, InputDigest: id, InputJSON: string(raw),
				Origin: store.PromptSubmissionOriginUser, SubmittedBy: chat.OwnerPersonID,
			})
			testutil.FailErr(t, "queue a message", err)
		}
		_, err = project.NewPromotionEngine(projects, nil).Create(t.Context(), projectID, destination, false)
		testutil.FailErr(t, "queue the save", err)
	}) {
		return
	}
	host, err := Build(t.Context(), cfg)
	testutil.FailErr(t, "start again", err)
	closeApp(t, host)
	// Each step of the save records how many messages were still open at that time.
	for _, statement := range []string{
		`CREATE TABLE save_steps (open_messages INTEGER NOT NULL)`,
		`CREATE TRIGGER record_save_step AFTER UPDATE OF phase ON project_promotions
			WHEN NEW.phase <> OLD.phase BEGIN
				INSERT INTO save_steps SELECT COUNT(*) FROM prompt_submissions
				WHERE project_id = NEW.project_id AND status <> 'complete';
			END`,
	} {
		_, err = host.DB.ExecContext(t.Context(), statement)
		testutil.FailErr(t, "record the steps of the save", err)
	}
	testutil.FailErr(t, "start recovered host", host.startRunners(t.Context()))
	testutil.FailErr(t, "wait for the background", host.Server.WaitForBackground(t.Context()))
	for i, id := range messages {
		var status, reason string
		testutil.FailErr(t, "read a message", host.DB.QueryRowContext(t.Context(), "SELECT status, error FROM prompt_submissions WHERE id = ?", id).Scan(&status, &reason))
		if status != string(store.PromptSubmissionComplete) {
			t.Errorf("message %d = %s %q", i, status, reason)
		}
	}
	got, err := project.NewSQLRegistry(host.DB).Get(t.Context(), projectID)
	testutil.FailErr(t, "read project", err)
	if got.IsDraft || got.Promotion != nil {
		t.Fatalf("the save did not go on: %#v", got.Promotion)
	}
	published, err := os.ReadFile(filepath.Join(destination, "idea.txt"))
	testutil.FailErr(t, "read promoted draft file", err)
	if string(published) != "idea" {
		t.Fatalf("promoted idea.txt = %q, want %q", string(published), "idea")
	}
	var steps, early int
	testutil.FailErr(t, "read the steps of the save", host.DB.QueryRowContext(t.Context(),
		"SELECT COUNT(*), COUNT(*) FILTER (WHERE open_messages > 0) FROM save_steps").Scan(&steps, &early))
	if steps == 0 || early != 0 {
		t.Fatalf("%d of %d steps of the save ran before the messages were complete", early, steps)
	}
	var transcriptCount int
	testutil.FailErr(t, "count settled chat messages", host.DB.QueryRowContext(
		t.Context(),
		"SELECT COUNT(*) FROM messages WHERE session_id IN (SELECT id FROM sessions WHERE project_id = ?)",
		projectID,
	).Scan(&transcriptCount))
	if transcriptCount < len(messages) {
		t.Fatalf("settled transcript messages = %d, want at least %d", transcriptCount, len(messages))
	}
}

func TestServeRecoveryRunsHealthyChatAlongsideUnreadableAndSealedPrompts(t *testing.T) {
	t.Setenv("LYCAON_LLM_MOCK", "1")
	t.Setenv("LYCAON_API_TOKEN", "test-token")
	t.Setenv("LYCAON_TEST", "1")
	cfg := testBuildConfig(t, configlayout.FindModuleRoot())

	healthyRaw, err := json.Marshal(promptinput.Input{
		TurnKind:     turnkind.User,
		SubmissionID: "sub-healthy",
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
	closeApp(t, host)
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
