package app

import (
	"bytes"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/credentialstore"
	"github.com/lycaon/lycaon/internal/credentialstore/credentialstoretest"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/secretharvest"
	"github.com/lycaon/lycaon/internal/secretmatch"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A start finishes what the last run left, in chats that nobody opens.
func TestStartScreensWhatTheLastRunLeft(t *testing.T) {
	testutil.SkipIfShort(t, "assembles the full app graph twice")
	const token = "orchard-left-token-9f31"
	for _, test := range []struct {
		name string
		// stopped are the sessions whose pass the last run did not come to.
		stopped string
		// late is a value found after the last run swept.
		late bool
	}{
		{name: "stopped before the first pass", stopped: "'root-1', 'worker-1'"},
		{name: "stopped before a worker's pass", stopped: "'worker-1'"},
		{name: "a credential file's value", late: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Setenv("LYCAON_LLM_MOCK", "1")
			t.Setenv("LYCAON_API_TOKEN", "test-token")
			t.Setenv("LYCAON_TEST", "1")
			cfg := testBuildConfig(t, configlayout.FindModuleRoot())
			learn := func() { rememberFileValue(t, filepath.Dir(cfg.DBPath), token) }
			if !test.late {
				learn()
			}
			if !t.Run("last run", func(t *testing.T) {
				if !t.Run("chat", func(t *testing.T) {
					seed := testdbfixture.OpenPath(t, cfg.DBPath)
					testdbseed.InsertSession(t, seed, "root-1", testdbseed.DefaultProjectID)
					testdbseed.InsertChildSession(t, seed, "worker-1", "root-1")
					execute(t, seed, `UPDATE sessions SET title = 'about `+token+`'`)
					if test.stopped != "" {
						execute(t, seed, `CREATE TRIGGER stop_sweep BEFORE INSERT ON stored_text_screenings WHEN NEW.session_id IN (`+test.stopped+`) BEGIN SELECT RAISE(ABORT, 'stopped'); END`)
					}
				}) {
					return
				}
				built, err := Build(t.Context(), cfg)
				testutil.FailErr(t, "Build", err)
				built.Sessions.Manager.Runner.Transcript.SweepSessionTree(t.Context(), "root-1", 1)
				testutil.FailErr(t, "close the app", built.Close())
			}) {
				return
			}
			if test.late {
				learn()
			} else if !t.Run("restart", func(t *testing.T) {
				execute(t, testdbfixture.OpenPath(t, cfg.DBPath), `DROP TRIGGER stop_sweep`)
			}) {
				return
			}
			built, err := Build(t.Context(), cfg)
			testutil.FailErr(t, "start again", err)
			t.Cleanup(func() { testutil.FailErr(t, "close the app", built.Close()) })
			if titles := chatTitles(t, built.DB); test.stopped != "" && !strings.Contains(titles, token) {
				t.Fatalf("the last run finished: %s", titles)
			}
			testutil.FailErr(t, "run the app", built.startRunners(t.Context()))
			testutil.WaitFor(t, "the chats to lose the value", func() bool {
				return !strings.Contains(chatTitles(t, built.DB), token)
			})
		})
	}
}

func execute(t *testing.T, database db.DBTX, statement string) {
	t.Helper()
	_, err := database.ExecContext(t.Context(), statement)
	testutil.FailErr(t, statement, err)
}

func chatTitles(t *testing.T, database db.DBTX) string {
	t.Helper()
	var titles string
	testutil.FailErr(t, "read titles", database.QueryRowContext(t.Context(), `SELECT group_concat(title) FROM sessions`).Scan(&titles))
	return titles
}

// rememberFileValue keeps a value as reading a credential file does.
func rememberFileValue(t *testing.T, dataDir, value string) {
	t.Helper()
	fingerprinter, err := secretmatch.NewFingerprinter(bytes.Repeat([]byte{1}, 32))
	testutil.FailErr(t, "build fingerprinter", err)
	files := secretharvest.NewRuntime(fingerprinter)
	testutil.FailErr(t, "open file evidence", files.RestoreFiles(credentialstoretest.Open(t, credentialstore.Slot{
		Path: credentialstore.DefaultVaultPath(dataDir), Namespace: credentialstore.NamespaceCredentialFiles, Context: "credential-file evidence",
	}, nil)))
	capture := files.CaptureFiles(testdbseed.DefaultProjectID)
	testutil.FailErr(t, "read a credential file", capture.Observe(secretharvest.FileContent{ProjectID: testdbseed.DefaultProjectID, RootID: "root", Path: ".env", Content: []byte("TOKEN=" + value)}))
	testutil.FailErr(t, "keep its values", capture.Commit())
}
