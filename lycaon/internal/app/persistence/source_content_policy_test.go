//go:build !windows

package persistence

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/db"
	"github.com/lycaon/lycaon/internal/project"
	"github.com/lycaon/lycaon/internal/project/projecttest"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/testdbfixture"
	"github.com/lycaon/lycaon/internal/testutil"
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
			if got := withheld(t.Context(), proj.ID, tc.rootID, tc.path); got != tc.want {
				t.Fatalf("content withheld = %t, want %t", got, tc.want)
			}
		})
	}
}

// Whichever read fails, an ordinary file counts as protected: its root could
// be one the floors cover.
func TestSourceContentIsWithheldWhileItsRootCannotBeRead(t *testing.T) {
	database := testdbfixture.Open(t, "store.db")
	proj, err := projecttest.CreateWithRoot(t.Context(), project.NewSQLRegistry(database), t.TempDir())
	testutil.FailErr(t, "create project", err)
	outside, ok := proj.OutsideRef()
	if !ok {
		t.Fatal("missing project outside namespace")
	}
	for _, rootID := range []string{proj.Roots[0].ID, outside.ID} {
		store := &oneFailedRead{DBTX: database, failing: -1}
		withheld := floorCatalogContent(db.New(store))
		if withheld(t.Context(), proj.ID, rootID, "notes.txt") {
			t.Fatalf("root %s: ordinary content withheld from a readable store", rootID)
		}
		for read := range store.reads {
			failed := &oneFailedRead{DBTX: database, failing: read}
			if !floorCatalogContent(db.New(failed))(t.Context(), proj.ID, rootID, "notes.txt") {
				t.Errorf("root %s: content kept after read %d failed", rootID, read)
			}
		}
	}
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
