package scratch_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/lycaon/lycaon/internal/enginepaths"
	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/scratch"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// sessionNames maps work-area names to session ids.
type sessionNames struct {
	sessions map[string]string
	err      error
}

func (n sessionNames) WorkAreas(_ context.Context, rootID string) ([]scratch.WorkArea, error) {
	var rows []scratch.WorkArea
	for name, id := range n.sessions {
		if rootID == "" || rootID == id {
			rows = append(rows, scratch.WorkArea{ID: id, ScratchName: name, RootSessionID: id, EffectiveMode: string(api.SessionModeAgent)})
		}
	}
	return rows, n.err
}

func (n sessionNames) NameFor(_ context.Context, id string) (string, bool, error) {
	for name, session := range n.sessions {
		if session == id {
			return name, true, nil
		}
	}
	return "", false, nil
}

func (n sessionNames) SessionFor(_ context.Context, name string) (string, bool, error) {
	if n.err != nil {
		return "", false, n.err
	}
	id, ok := n.sessions[name]
	return id, ok, nil
}

type restored struct{ session, name, dir string }

func bindRecorded(t *testing.T, f *scratch.Folders) ([]restored, error) {
	t.Helper()
	var got []restored
	err := f.BindDatabases(t.Context(), func(session, name, dir string) error {
		got = append(got, restored{session, name, dir})
		return nil
	}, nil)
	return got, err
}

func TestDatabaseBindingRestoresOnlyAssignedMigratedWorkAreas(t *testing.T) {
	state := t.TempDir()
	root := filepath.Join(state, enginepaths.SessionDatabaseDirName)
	for _, dir := range []string{"assigned", "unknown", "pending", "renamed", "misnamed"} {
		testutil.FailErr(t, "database dir", os.MkdirAll(filepath.Join(root, dir), 0o700))
	}
	testutil.FailErr(t, "stray file", os.WriteFile(filepath.Join(root, "assigned.lock"), nil, 0o600))
	// A session whose legacy work area has not moved yet restores nothing, nor
	// does one whose id can name no folder. Neither keeps the others waiting.
	testutil.FailErr(t, "legacy scratch", os.MkdirAll(filepath.Join(state, enginepaths.ScratchDirName, "legacy-session"), 0o700))
	f := scratch.New(state)
	f.BindNames(sessionNames{sessions: map[string]string{"assigned": "assigned", "pending": "legacy-session", "renamed": "moved-session", "misnamed": "no/session"}})

	got, err := bindRecorded(t, f)
	testutil.FailErr(t, "bind", err)
	want := map[string]restored{
		"assigned": {"assigned", "assigned", filepath.Join(root, "assigned")},
		"renamed":  {"moved-session", "renamed", filepath.Join(root, "renamed")},
	}
	if len(got) != len(want) {
		t.Fatalf("restored %v, want %v", got, want)
	}
	for _, r := range got {
		if want[r.name] != r {
			t.Fatalf("restored %+v, want %+v", r, want[r.name])
		}
	}
}

func TestDatabaseBindingRefusesUnusableNamespaces(t *testing.T) {
	lookup := errors.New("session store unavailable")
	restore := errors.New("restore refused")
	for _, tc := range []struct {
		name    string
		plant   func(t *testing.T, root string)
		names   scratch.Names
		restore error
		want    error
	}{
		{name: "absent namespace", plant: func(*testing.T, string) {}, names: sessionNames{}},
		{name: "namespace is a file", plant: func(t *testing.T, root string) {
			testutil.FailErr(t, "plant", os.WriteFile(root, nil, 0o600))
		}, names: sessionNames{}, want: scratch.ErrNameUnavailable},
		{name: "session lookup fails", plant: func(t *testing.T, root string) {
			testutil.FailErr(t, "plant", os.MkdirAll(filepath.Join(root, "chat"), 0o700))
		}, names: sessionNames{err: lookup}, want: lookup},
		{name: "names unbound", plant: func(t *testing.T, root string) {
			testutil.FailErr(t, "plant", os.MkdirAll(filepath.Join(root, "chat"), 0o700))
		}, want: scratch.ErrNameUnavailable},
		{name: "restore fails", plant: func(t *testing.T, root string) {
			testutil.FailErr(t, "plant", os.MkdirAll(filepath.Join(root, "chat"), 0o700))
		}, names: sessionNames{sessions: map[string]string{"chat": "chat"}}, restore: restore, want: restore},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			tc.plant(t, filepath.Join(state, enginepaths.SessionDatabaseDirName))
			f := scratch.New(state)
			if tc.names != nil {
				f.BindNames(tc.names)
			}
			calls := 0
			err := f.BindDatabases(t.Context(), func(string, string, string) error {
				calls++
				return tc.restore
			}, nil)
			if !errors.Is(err, tc.want) || tc.want == nil && err != nil {
				t.Fatalf("bind err = %v, want %v", err, tc.want)
			}
			if wantCalls := map[bool]int{true: 1}[tc.restore != nil]; calls != wantCalls {
				t.Fatalf("restore calls = %d, want %d", calls, wantCalls)
			}
		})
	}
}

func TestDatabasePathNamesOnlyAPrivateDirectoryUnderTheNamespace(t *testing.T) {
	state := t.TempDir()
	f := scratch.New(state)
	path, err := f.DatabasePath("chat")
	testutil.FailErr(t, "path", err)
	if want := filepath.Join(fspath.CanonicalPath(state), enginepaths.SessionDatabaseDirName, "chat"); path != want {
		t.Fatalf("path = %q, want %q", path, want)
	}
	for _, invalid := range []string{"", "..", "a/b"} {
		if _, err := f.DatabasePath(invalid); !errors.Is(err, scratch.ErrInvalidSessionID) {
			t.Fatalf("DatabasePath(%q) err = %v", invalid, err)
		}
		if err := f.CreateDatabase(invalid); !errors.Is(err, scratch.ErrInvalidSessionID) {
			t.Fatalf("CreateDatabase(%q) err = %v", invalid, err)
		}
	}
	testutil.FailErr(t, "plant file namespace", os.WriteFile(filepath.Join(state, enginepaths.SessionDatabaseDirName), nil, 0o600))
	if _, err := f.DatabasePath("chat"); !errors.Is(err, scratch.ErrNameUnavailable) {
		t.Fatalf("file namespace err = %v", err)
	}
	if err := f.CreateDatabase("chat"); err == nil {
		t.Fatal("created a database beneath a file namespace")
	}
}

func TestRemoveSettlesTheDatabaseReservationWithTheCleanupOutcome(t *testing.T) {
	refused := errors.New("reservation busy")
	settle := errors.New("settle failed")
	for _, tc := range []struct {
		name        string
		releaseErr  error
		settleErr   error
		wantSettled []bool
		wantGone    bool
		want        error
	}{
		{name: "released", wantSettled: []bool{true}, wantGone: true},
		{name: "reservation refused", releaseErr: refused, want: refused},
		{name: "settle fails", settleErr: settle, wantSettled: []bool{true}, wantGone: true, want: settle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state := t.TempDir()
			f := scratch.New(state)
			var released []string
			var settled []bool
			testutil.FailErr(t, "bind", f.BindDatabases(t.Context(), nil, func(id string) (func(bool) error, error) {
				released = append(released, id)
				if tc.releaseErr != nil {
					return nil, tc.releaseErr
				}
				return func(ok bool) error {
					settled = append(settled, ok)
					return tc.settleErr
				}, nil
			}))
			dirs, err := f.Ensure("chat")
			testutil.FailErr(t, "ensure", err)
			testutil.FailErr(t, "create", f.CreateDatabase("chat"))

			err = f.Remove(t.Context(), "chat")
			if !errors.Is(err, tc.want) || tc.want == nil && err != nil {
				t.Fatalf("remove err = %v, want %v", err, tc.want)
			}
			if len(released) != 1 || released[0] != "chat" || len(settled) != len(tc.wantSettled) {
				t.Fatalf("released=%v settled=%v, want settled %v", released, settled, tc.wantSettled)
			}
			for i := range settled {
				if settled[i] != tc.wantSettled[i] {
					t.Fatalf("settled=%v, want %v", settled, tc.wantSettled)
				}
			}
			for _, dir := range []string{dirs.Scratch, dirs.Output, dirs.Database} {
				_, statErr := os.Stat(dir)
				if gone := os.IsNotExist(statErr); gone != tc.wantGone {
					t.Fatalf("%s gone=%v, want %v", dir, gone, tc.wantGone)
				}
			}
		})
	}
}

func TestCleanupKeepsTheReservationForANewDatabase(t *testing.T) {
	f := scratch.New(t.TempDir())
	dirs, err := f.Ensure("chat")
	testutil.FailErr(t, "create work areas", err)
	var finished []bool
	testutil.FailErr(t, "bind database release", f.BindDatabases(t.Context(), nil, func(name string) (func(bool) error, error) {
		testutil.FailErr(t, "create database after listing", f.CreateDatabase(name))
		return func(success bool) error {
			finished = append(finished, success)
			return nil
		}, nil
	}))
	if err := f.Remove(t.Context(), "chat"); err == nil || len(finished) != 1 || finished[0] {
		t.Fatalf("database release: %v, err=%v", finished, err)
	}
	if _, err := os.Stat(dirs.Database); err != nil {
		t.Fatalf("lost new database: %v", err)
	}
}

func TestReclaimChecksALoneDatabaseAgainstTheAssignedName(t *testing.T) {
	f := scratch.New(t.TempDir())
	f.BindNames(sessionNames{sessions: map[string]string{"a": "session"}})
	testutil.FailErr(t, "create lone database", f.CreateDatabase("A"))
	listed, err := f.DatabasePath("A")
	testutil.FailErr(t, "listed path", err)
	assigned, err := f.DatabasePath("a")
	testutil.FailErr(t, "assigned path", err)
	info, err := os.Stat(listed)
	testutil.FailErr(t, "check listed database", err)
	target, err := os.Stat(assigned)
	if !os.IsNotExist(err) {
		testutil.FailErr(t, "check assigned database", err)
	}
	shared := err == nil && os.SameFile(info, target)
	if !shared {
		testutil.FailErr(t, "create distinct assigned database", f.CreateDatabase("a"))
	}
	_, err = f.Reclaim(t.Context(), func(id string) (func(), bool) {
		return func() {}, shared || id != "session"
	})
	testutil.FailErr(t, "reclaim unassigned database", err)
	if _, err := os.Stat(assigned); err != nil {
		t.Fatalf("assigned database lost: %v", err)
	}
	if !shared {
		if _, err := os.Stat(listed); !os.IsNotExist(err) {
			t.Fatalf("unassigned database survived: %v", err)
		}
	}
	testutil.FailErr(t, "delete assigned chat", f.Remove(t.Context(), "a"))
	if _, err := os.Stat(assigned); !os.IsNotExist(err) {
		t.Fatalf("deleted chat retained its database: %v", err)
	}
}
