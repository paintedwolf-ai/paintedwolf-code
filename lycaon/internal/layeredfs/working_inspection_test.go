package layeredfs

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/lycaon/lycaon/internal/testutil"
)

// stored is changes as a later process reads them. Writes are counted only while the view is open.
func stored(changes []ChangeEntry) []ChangeEntry {
	changes = slices.Clone(changes)
	for i := range changes {
		changes[i].Writes = 0
	}
	return changes
}

func TestInspectDisconnectedWorkingState(t *testing.T) {
	for _, end := range []string{"exit", "disconnect"} {
		for _, damage := range []string{"intact", "torn", "extra", "missing", "redirected"} {
			t.Run(end+"/"+damage, func(t *testing.T) {
				f := newLogFixture(t, map[string]string{"a": "old", "b": "same", "gone": "gone"})
				c := f.open(t)
				q := func(name string) QualifiedPath { return QualifiedPath{RootID: "primary", Rel: name} }
				_, err := c.WriteFile(q("a"), []byte("new"), 0o644)
				testutil.FailErr(t, "replace", err)
				mode := os.FileMode(0o755)
				_, err = c.SetAttr(q("b"), SetAttrRequest{Mode: &mode})
				testutil.FailErr(t, "change mode", err)
				testutil.FailErr(t, "unlink", c.Unlink(q("gone"), false))
				_, err = c.Symlink("target", q("link"))
				testutil.FailErr(t, "link", err)
				want, err := c.EnumerateChanges(true)
				testutil.FailErr(t, "read live changes", err)
				if len(want) != 4 {
					t.Fatalf("missing live changes: %+v", want)
				}
				if end == "exit" {
					exit(c)
				} else {
					testutil.FailErr(t, "disconnect", c.ReleaseView())
				}
				work := filepath.Join(f.backing, "working")
				log := filepath.Join(f.backing, "journal", workingLogName)
				switch damage {
				case "torn":
					file, err := os.OpenFile(log, os.O_APPEND|os.O_WRONLY, 0)
					testutil.FailErr(t, "open log", err)
					_, err = file.WriteString("bad")
					testutil.FailErr(t, "tear log", err)
					testutil.FailErr(t, "close log", file.Close())
				case "extra":
					testutil.FailErr(t, "untracked storage", os.WriteFile(filepath.Join(work, "extra"), nil, 0o600))
				case "missing", "redirected":
					testutil.FailErr(t, "move storage", os.Rename(work, work+".saved"))
					if damage == "redirected" {
						testutil.FailErr(t, "redirect", os.Symlink(work+".saved", work))
					}
				}
				before, err := os.ReadFile(log)
				testutil.FailErr(t, "read log", err)
				got, err := ReadWorkingChanges(f.backing)
				if damage == "intact" {
					testutil.FailErr(t, "inspect", err)
					if diff := cmp.Diff(stored(want), got.Changes); diff != "" {
						t.Fatalf("changed after disconnect (-live +stored):\n%s", diff)
					}
				} else if err == nil {
					t.Fatalf("accepted %s", damage)
				}
				after, err := os.ReadFile(log)
				testutil.FailErr(t, "read after inspection", err)
				if string(before) != string(after) {
					t.Fatal("inspection repaired the log")
				}
				if _, err := os.Lstat(work); damage == "missing" && !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("inspection recreated working storage: %v", err)
				}
			})
		}
	}
}

func TestDisconnectedUnlinkSurvivesCompaction(t *testing.T) {
	f := newLogFixture(t, nil)
	c := f.open(t)
	path := primary("held")
	_, err := c.WriteFile(path, []byte("old"), 0o644)
	testutil.FailErr(t, "write", err)
	fd, _, err := c.Open(path, OpenReadWrite, 0)
	testutil.FailErr(t, "hold across unlink", err)
	testutil.FailErr(t, "unlink", c.Unlink(path, false))
	exit(c)
	testutil.FailErr(t, "drop process descriptor", c.state.handles[fd].file.Close())
	assertChanges := func(want []ChangeEntry) {
		t.Helper()
		inspected, err := ReadWorkingChanges(f.backing)
		testutil.FailErr(t, "inspect", err)
		got := inspected.Changes
		if len(got) != len(want) || len(want) > 0 && !cmp.Equal(got, stored(want)) {
			t.Fatalf("unexpected changes: %+v, want %+v", got, want)
		}
	}
	assertChanges(nil)
	resumed, _ := f.resume(t)
	_, err = resumed.WriteFile(path, []byte("new"), 0o644)
	testutil.FailErr(t, "reuse name", err)
	want, err := resumed.EnumerateChanges(true)
	testutil.FailErr(t, "read changes", err)
	if len(want) != 1 {
		t.Fatalf("recreated file missing: %+v", want)
	}
	resumed.wal.seq++
	snap := resumed.state.snapshot(resumed.cfg.ViewID, resumed.wal.seq)
	testutil.FailErr(t, "compact", resumed.wal.writeSnapshot(snap))
	testutil.FailErr(t, "disconnect", resumed.ReleaseView())
	assertChanges(want)
	snapshot := filepath.Join(f.backing, "journal", workingSnapshotName)
	testutil.FailErr(t, "move snapshot", os.Rename(snapshot, snapshot+".saved"))
	testutil.FailErr(t, "block snapshot", os.Mkdir(snapshot, 0o700))
	if got, err := ReadWorkingChanges(f.backing); err == nil || got.Changes != nil || got.Touched != nil {
		t.Fatalf("unreadable compacted snapshot: %+v err=%v", got, err)
	}
	testutil.FailErr(t, "unblock snapshot", os.Remove(snapshot))
	testutil.FailErr(t, "restore snapshot", os.Rename(snapshot+".saved", snapshot))
	assertChanges(want)
	testutil.FailErr(t, "add unknown file", os.WriteFile(filepath.Join(f.backing, "working", "work-99999999"), nil, 0o600))
	if _, err := ReadWorkingChanges(f.backing); !errors.Is(err, ErrWorkingStateUnusable) {
		t.Fatalf("unknown working file: %v", err)
	}
}

func TestIncompleteWorkingLogNamesSurviveWithoutReleaseProof(t *testing.T) {
	for _, damage := range []string{"missing", "unreadable", "gap", "torn", "intact"} {
		t.Run(damage, func(t *testing.T) {
			f := newLogFixture(t, nil)
			c := f.open(t)
			write := func(name string) {
				t.Helper()
				_, err := c.WriteFile(primary(name), []byte(name), 0o600)
				testutil.FailErr(t, "working file", err)
			}
			write("first")
			c.wal.seq++
			testutil.FailErr(t, "compact", c.wal.writeSnapshot(c.state.snapshot(c.cfg.ViewID, c.wal.seq)))
			write("second")
			if damage == "gap" {
				c.wal.seq++
			}
			write("third")
			exit(c)

			snapshot := filepath.Join(f.backing, "journal", workingSnapshotName)
			want := []QualifiedPath{primary("first"), primary("second"), primary("third")}
			switch damage {
			case "missing", "unreadable":
				testutil.FailErr(t, "remove snapshot", os.Remove(snapshot))
				if damage == "unreadable" {
					testutil.FailErr(t, "block snapshot", os.Mkdir(snapshot, 0o700))
				}
				want = want[1:]
			case "torn":
				log, err := os.OpenFile(filepath.Join(f.backing, "journal", workingLogName), os.O_APPEND|os.O_WRONLY, 0)
				testutil.FailErr(t, "open log", err)
				_, err = log.WriteString("end")
				testutil.FailErr(t, "tear log", errors.Join(err, log.Close()))
			}

			read, err := ReadWorkingChanges(f.backing)
			changes, paths := read.Changes, read.Touched
			if diff := cmp.Diff(want, paths); diff != "" {
				t.Fatalf("known paths (-want +got):\n%s", diff)
			}
			if damage == "intact" {
				testutil.FailErr(t, "inspect", err)
				if len(changes) != len(want) {
					t.Fatalf("changes: %+v", changes)
				}
			} else if changes != nil || !errors.Is(err, ErrWorkingStateUnusable) {
				t.Fatalf("damage authorized removal: %v, %v", changes, err)
			}
			resumed, report, err := Resume(f.config())
			if damage == "intact" || damage == "torn" {
				testutil.FailErr(t, "resume valid prefix", err)
				defer exit(resumed)
				if (report.TruncatedBytes > 0) != (damage == "torn") {
					t.Fatalf("resume report %+v", report)
				}
			} else if !errors.Is(err, ErrWorkingStateUnusable) {
				t.Fatalf("resumed an incomplete log: %+v, %v", report, err)
			}
		})
	}
}
