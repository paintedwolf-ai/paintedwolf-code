package sourceledger

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/session/store/checkpointrefs"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/workspacebaseline"
	"github.com/lycaon/lycaon/pkg/api"
)

// Recovery keeps the bytes of a file whose content history withholds. They
// lie in the same store, stay unreadable through history whichever came
// first, and go with the last purpose that kept them.
func TestRecoveryCopiesOfWithheldContentStayOutOfHistory(t *testing.T) {
	const secret, body = "id_ed25519", "private key\n"
	// Each copy returns what ends its purpose.
	copies := map[string]func(t *testing.T, store *Store, dir string) (end func()){
		"worker start": func(t *testing.T, store *Store, dir string) func() {
			_, err := store.sqlDB.ExecContext(t.Context(), `INSERT INTO worker_jobs(id,project_id,agent_type,prompt,brief,created_at) VALUES('job','p1','implementer','work','work','2026-01-01T00:00:00Z')`)
			testutil.FailErr(t, "insert worker", err)
			ref, err := store.Baselines.Capture(t.Context(), "job", workspacebaseline.Branch([]projectroot.RootRef{{ID: "r1", Path: dir, IsPrimary: true}}, dir))
			testutil.FailErr(t, "capture worker start", err)
			_, err = store.sqlDB.ExecContext(t.Context(), `UPDATE worker_jobs SET workspace_baseline_id=? WHERE id='job'`, strings.TrimSuffix(filepath.Base(ref), ".db"))
			testutil.FailErr(t, "attach worker start", err)
			return func() {
				_, err := store.sqlDB.ExecContext(t.Context(), `DELETE FROM worker_jobs WHERE id='job'`)
				testutil.FailErr(t, "delete worker", err)
			}
		},
		"checkpoint": func(t *testing.T, store *Store, _ string) func() {
			testdbseed.InsertSession(t, store.sqlDB, "chat", "p1")
			rel, stored, oids, err := store.Content.Put(t.Context(), sha(body), []byte(body))
			testutil.FailErr(t, "store checkpoint object", err)
			refs := checkpointrefs.New(store.sqlDB)
			testutil.FailErr(t, "publish checkpoint", refs.PutCheckpoint(t.Context(), "root", "chat", "anchor", "2026-01-01T00:00:00Z", "{}", []checkpointrefs.Object{{
				Path: secret, SHA256: sha(body), Rel: rel, GitSHA1: oids.SHA1, GitSHA256: oids.SHA256,
				Size: int64(len(body)), StoredSize: stored, Mode: 0o600,
			}}))
			return func() {
				testutil.FailErr(t, "drop checkpoint", refs.DropCheckpoint(t.Context(), "chat", "anchor"))
			}
		},
		"deletion": func(t *testing.T, store *Store, dir string) func() {
			root, err := os.OpenRoot(dir)
			testutil.FailErr(t, "open root", err)
			defer func() { _ = root.Close() }()
			writer, err := store.Retention.BeginRecovery(t.Context(), "p1", "deleted")
			testutil.FailErr(t, "begin recovery", err)
			defer writer.Close()
			_, err = writer.Append(t.Context(), RecoveryEntry{Path: secret, Mode: 0o600}, root, secret, nil)
			testutil.FailErr(t, "copy before deletion", err)
			testutil.FailErr(t, "publish recovery", writer.Flush(t.Context()))
			// No change names this recovery, so the next pass ends it.
			return func() {}
		},
	}
	for name, take := range copies {
		t.Run(name, func(t *testing.T) {
			store, ctx := openLedger(t)
			store.SetContentWithheld(func(_ context.Context, _, _, rel string) (bool, error) { return rel == secret, nil })
			dir := t.TempDir()
			testutil.FailErr(t, "write secret", os.WriteFile(filepath.Join(dir, secret), []byte(body), 0o600))
			before := track(t, store, ctx, secret, body)
			changed := track(t, store, ctx, secret, "rotated key\n")
			end := take(t, store, dir)
			after := track(t, store, ctx, secret, body)

			if raw, err := store.Content.GetSHA(sha(body)); err != nil || string(raw) != body {
				t.Fatalf("recovery copy = %q, %v", raw, err)
			}
			for _, version := range []TrackedFile{before, changed, after} {
				if got, err := store.History.ReadRestorableVersion(ctx, "p1", version.VersionID); !errors.Is(err, ErrVersionUnavailable) {
					t.Errorf("history returned %q, %v", got.Content, err)
				}
				side, err := store.Comparisons.comparisonSide(ctx, "p1", version.VersionID)
				testutil.FailErr(t, "compare", err)
				if side.Availability != api.SourceContentAvailabilityNotCaptured || side.Content != "" {
					t.Errorf("comparison side = %+v", side)
				}
			}

			end()
			testutil.FailErr(t, "sweep", store.Retention.SweepBlobs(ctx))
			rel, err := sourceblob.RelPath(sha(body))
			testutil.FailErr(t, "object path", err)
			if _, err := os.Stat(filepath.Join(store.Content.Root(), rel)); !os.IsNotExist(err) {
				t.Errorf("the copy outlives its purpose: %v", err)
			}
		})
	}
}
