//go:build !windows

package persistence

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/sourceblob"
	"github.com/lycaon/lycaon/internal/sourcebranch"
	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSourceContentPolicyUsesProjectRootAndOutsideAddresses(t *testing.T) {
	ctx := t.Context()
	database := testdbfixture.Open(t, "store.db")
	registry := project.NewSQLRegistry(database)
	attached := t.TempDir()
	outside := t.TempDir()
	proj, err := projecttest.CreateWithRoot(ctx, registry, attached)
	testutil.FailErr(t, "create project", err)

	const protectedFile = "fixture-credential.json"
	previous := confine.SetCredentialStorePathsSource(func() []string {
		return []string{filepath.Join(attached, protectedFile), filepath.Join(outside, protectedFile)}
	})
	t.Cleanup(func() { confine.SetCredentialStorePathsSource(previous) })

	outsideRoot, ok := proj.OutsideRef()
	if !ok {
		t.Fatal("missing project outside namespace")
	}
	outsideFile, ok := projectroot.OutsideRel(filepath.Join(outside, protectedFile))
	if !ok {
		t.Fatal("could not build outside credential address")
	}
	outsideOrdinary, ok := projectroot.OutsideRel(filepath.Join(outside, "notes.txt"))
	if !ok {
		t.Fatal("could not build outside ordinary address")
	}

	withheld := floorCatalogContent(db.New(database))
	for _, tc := range []struct {
		name   string
		rootID string
		path   string
		want   bool
	}{
		{"attached credential", proj.Roots[0].ID, protectedFile, true},
		{"outside credential", outsideRoot.ID, outsideFile, true},
		{"outside ordinary file", outsideRoot.ID, outsideOrdinary, false},
		{"ordinary file below a root that is gone", "unknown", "notes.txt", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := withheld(t.Context(), proj.ID, tc.rootID, tc.path)
			testutil.FailErr(t, "classify content", err)
			if got != tc.want {
				t.Fatalf("content withheld = %t, want %t", got, tc.want)
			}
		})
	}
}

// Whichever read fails, a change is recorded neither with its content nor
// without it. The same change is recorded once the store answers.
func TestSourceHistoryWaitsWhileARootCannotBeRead(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	proj, err := projecttest.CreateWithRoot(t.Context(), project.NewSQLRegistry(database), t.TempDir())
	testutil.FailErr(t, "create project", err)
	outside, ok := proj.OutsideRef()
	if !ok {
		t.Fatal("missing project outside namespace")
	}
	outsideFile, ok := projectroot.OutsideRel(filepath.Join(t.TempDir(), "notes.txt"))
	if !ok {
		t.Fatal("could not build outside address")
	}
	for _, file := range []struct{ name, rootID, path string }{
		{"attached", proj.Roots[0].ID, "notes.txt"}, {"outside", outside.ID, outsideFile},
	} {
		t.Run(file.name, func(t *testing.T) {
			roots := &oneFailedRead{DBTX: database, failing: -1}
			ledger := sourceledger.New(database, t.TempDir(), sourceledger.Timing{After: time.After})
			ledger.SetContentWithheld(floorCatalogContent(db.New(roots)))
			write := func(content string) sourceledger.RecordInput {
				return sourceledger.RecordInput{
					RecordLocation: sourceledger.RecordLocation{RootID: file.rootID, Path: file.path, EntryKind: sourceledger.EntryKindFile},
					ProjectID:      proj.ID, BranchID: sourcebranch.Trunk, Op: api.SourceChangeOpWrite, Origin: api.SourceChangeOriginExternal,
					After: []byte(content), AfterSHA256: sourceblob.ContentSHA([]byte(content)), AfterSize: int64(len(content)),
				}
			}
			testutil.FailErr(t, "record a first version", ledger.Record(t.Context(), write("first")))
			roots.reads = 0
			testutil.FailErr(t, "record from a readable store", ledger.Record(t.Context(), write("second")))
			reads := roots.reads
			if reads == 0 {
				t.Fatal("recording a change did not ask for its root")
			}
			for read := range reads {
				content := fmt.Sprintf("%s after read %d", file.name, read)
				roots.reads, roots.failing = 0, read
				err := ledger.Record(t.Context(), write(content))
				roots.failing = -1
				if err == nil {
					t.Errorf("a change was recorded although read %d failed", read)
				}
				if states := captureStates(t, database, content); len(states) != 0 {
					t.Errorf("versions after failed read %d = %v, want none", read, states)
				}
				testutil.FailErr(t, "record once the store answers", ledger.Record(t.Context(), write(content)))
				if states := captureStates(t, database, content); len(states) != 1 || states[0] != string(api.SourceCaptureStateStored) {
					t.Errorf("versions after the store answers = %v, want one with its content", states)
				}
			}
		})
	}
}

func captureStates(t *testing.T, database db.DBTX, content string) []string {
	t.Helper()
	rows, err := database.QueryContext(t.Context(), `SELECT capture_state FROM source_versions WHERE content_sha256 = ?`, sourceblob.ContentSHA([]byte(content)))
	testutil.FailErr(t, "query versions", err)
	defer func() { _ = rows.Close() }()
	var states []string
	for rows.Next() {
		var state string
		testutil.FailErr(t, "scan version", rows.Scan(&state))
		states = append(states, state)
	}
	testutil.FailErr(t, "read versions", rows.Err())
	return states
}

// oneFailedRead fails the row query with the index failing.
type oneFailedRead struct {
	db.DBTX
	failing, reads int
}

func (s *oneFailedRead) QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row {
	if s.reads == s.failing {
		canceled, cancel := context.WithCancel(ctx)
		cancel()
		ctx = canceled
	}
	s.reads++
	return s.DBTX.QueryRowContext(ctx, query, args...)
}
