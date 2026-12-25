package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/session/store"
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
	t.Cleanup(func() { _ = host.Close() })
	testutil.FailErr(t, "start recovered host", host.startRunners(t.Context()))
	got, err := project.NewSQLRegistry(host.DB).Get(t.Context(), projectID)
	testutil.FailErr(t, "read project", err)
	if got.IsDraft || got.Promotion != nil {
		t.Fatalf("the save did not go on: %#v", got.Promotion)
	}
}
