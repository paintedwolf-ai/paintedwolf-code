package app

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/enginepaths"
	sessionstore "github.com/lycaon/lycaon/internal/session/store"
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
	t.Cleanup(func() { _ = host.Close() })
	testutil.FailErr(t, "serve", host.startRunners(t.Context()))
	sessions := sessionstore.NewSQL(host.DB).Sessions
	if _, err := sessions.Get(t.Context(), "whole"); err != nil {
		t.Errorf("the other chat: %v", err)
	}
	if _, err := sessions.Get(t.Context(), "damaged"); err == nil {
		t.Error("the damaged record was read")
	}
}
