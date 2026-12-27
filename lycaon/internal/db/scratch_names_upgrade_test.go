//go:build darwin || linux

package db

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
)

type scratchQueries struct{ *Queries }

func (q scratchQueries) WorkAreas(ctx context.Context, rootID string) ([]scratch.WorkArea, error) {
	rows, err := q.ListSessionWorkAreas(ctx, rootID)
	if err != nil {
		return nil, err
	}
	areas := make([]scratch.WorkArea, len(rows))
	for i, row := range rows {
		areas[i] = scratch.WorkArea(row)
	}
	return areas, nil
}

func (q scratchQueries) NameFor(ctx context.Context, id string) (string, bool, error) {
	name, err := q.SessionScratchName(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return name, err == nil, err
}

func (q scratchQueries) SessionFor(ctx context.Context, name string) (string, bool, error) {
	id, err := q.SessionByScratchName(ctx, name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	return id, err == nil, err
}

func TestScratchNamesUpgradeReleasedChatAndWorker(t *testing.T) {
	for _, version := range []string{"1.0.2", "1.0.3-rc1"} {
		t.Run(version, func(t *testing.T) {
			testScratchNamesUpgrade(t, version)
		})
	}
}

func testScratchNamesUpgrade(t *testing.T, version string) {
	const chat = "98d8331b-13dc-4d11-826f-ecd447bae640"
	const worker = "89424fa1-22d0-41c1-8459-bdeda09325ca"
	ctx := t.Context()
	state := fspath.CanonicalPath(t.TempDir())
	path := filepath.Join(state, "store.db")
	bytes, err := os.ReadFile(filepath.Join(corpusDir(), version, "store.db"))
	testutil.FailErr(t, "read released store", err)
	testutil.FailErr(t, "copy released store", os.WriteFile(path, bytes, 0600))
	old, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open released store", err)
	_, err = old.ExecContext(ctx, `
INSERT INTO projects(id,last_opened_at,created_at) VALUES('scratch-test','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');
INSERT INTO sessions(id,project_id,owner_person_id,posture,parent_session_id,created_at,activity_at,updated_at) VALUES
 (?,'scratch-test',(SELECT id FROM people WHERE role='owner'),'build',NULL,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z'),
 (?,'scratch-test',(SELECT id FROM people WHERE role='owner'),'build',?,'2026-01-01T00:00:00Z','2026-01-01T00:00:00Z','2026-01-01T00:00:00Z');`, chat, worker, chat)
	testutil.FailErr(t, "seed a released chat tree", err)
	testutil.FailErr(t, "close released store", old.Close())

	folders := scratch.New(state)
	legacy := make(map[string]scratch.Directories)
	for _, id := range []string{chat, worker} {
		dirs, err := folders.Ensure(id)
		testutil.FailErr(t, "prepare UUID folders", err)
		legacy[id] = dirs
		testutil.FailErr(t, "write UUID scratch", os.WriteFile(filepath.Join(dirs.Scratch, "scratch.txt"), []byte(id), 0600))
		testutil.FailErr(t, "write UUID output", os.WriteFile(filepath.Join(dirs.Output, "output.txt"), []byte(id), 0600))
	}
	testutil.FailErr(t, "upgrade released store", UpgradeStaged(ctx, path))
	installed, err := sql.Open("sqlite", path)
	testutil.FailErr(t, "open upgraded store", err)
	names := scratchQueries{New(installed)}
	folders.BindNames(names)
	assigned := make(map[string]string)
	for _, id := range []string{chat, worker} {
		name, found, err := names.NameFor(ctx, id)
		testutil.FailErr(t, "read assigned name", err)
		if !found || !regexp.MustCompile("^[a-z2-7]{10}$").MatchString(name) {
			t.Fatalf("invalid workspace name %q for %s", name, id)
		}
		assigned[id] = name
	}
	if assigned[chat] == assigned[worker] {
		t.Fatal("chat and worker received the same work-area name")
	}

	// A collision in either parent preserves both legacy directories.
	collision := enginepaths.SessionOutputUnder(state, assigned[worker])
	testutil.FailErr(t, "create existing destination", os.Mkdir(collision, 0700))
	testutil.FailErr(t, "write destination fixture", os.WriteFile(filepath.Join(collision, "foreign.txt"), []byte("foreign"), 0600))
	if err := folders.MigrateLegacy(ctx); !errors.Is(err, scratch.ErrMigrationPending) {
		t.Fatalf("migration with existing destination = %v", err)
	}
	if _, err := folders.SessionName(ctx, worker); !errors.Is(err, scratch.ErrMigrationPending) {
		t.Fatalf("launch through failed migration = %v", err)
	}
	checkScratchFile(t, filepath.Join(legacy[worker].Scratch, "scratch.txt"), worker)
	checkScratchFile(t, filepath.Join(legacy[worker].Output, "output.txt"), worker)
	checkScratchFile(t, filepath.Join(collision, "foreign.txt"), "foreign")
	testutil.FailErr(t, "move collision aside", os.Rename(collision, collision+"-preserved"))

	// Simulate a restart between the two independent directory renames.
	movedScratch := enginepaths.SessionScratchUnder(state, assigned[worker])
	testutil.FailErr(t, "move one worker work area", os.Rename(legacy[worker].Scratch, movedScratch))
	testutil.FailErr(t, "close after interrupted directory migration", installed.Close())
	testutil.FailErr(t, "reopen upgraded store", UpgradeStaged(ctx, path))
	installed, err = sql.Open("sqlite", path)
	testutil.FailErr(t, "reopen database", err)
	defer installed.Close()
	names = scratchQueries{New(installed)}
	folders = scratch.New(state)
	folders.BindNames(names)
	testutil.FailErr(t, "resume directory migration", folders.MigrateLegacy(ctx))
	testutil.FailErr(t, "repeat directory migration", folders.MigrateLegacy(ctx))
	for _, id := range []string{chat, worker} {
		name, err := folders.SessionName(ctx, id)
		testutil.FailErr(t, "load usable scratch assignment", err)
		actual, found, err := folders.SessionFor(ctx, name)
		testutil.FailErr(t, "reverse scratch assignment", err)
		if name != assigned[id] || !found || actual != id {
			t.Fatalf("scratch assignment after restart: %q, %q, %v", name, actual, found)
		}
		checkScratchFile(t, filepath.Join(enginepaths.SessionScratchUnder(state, name), "scratch.txt"), id)
		checkScratchFile(t, filepath.Join(enginepaths.SessionOutputUnder(state, name), "output.txt"), id)
		for _, old := range []string{legacy[id].Scratch, legacy[id].Output} {
			if _, err := os.Stat(old); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("legacy work area still exists: %q: %v", old, err)
			}
		}
	}
	diff, err := BaselineShapeDiff(ctx, installed)
	testutil.FailErr(t, "compare upgraded and fresh schema", err)
	if len(diff) > 0 {
		t.Fatalf("scratch migration shape drift: %v", diff)
	}
}

func checkScratchFile(t *testing.T, path, want string) {
	t.Helper()
	got, err := os.ReadFile(path)
	testutil.FailErr(t, "read retained scratch payload", err)
	if string(got) != want {
		t.Fatalf("%q contains %q, want %q", path, got, want)
	}
}
