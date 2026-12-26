package layeredfs

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/lycaon/lycaon/internal/testutil"
)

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
					_, err = file.Write([]byte("bad"))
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
					if diff := cmp.Diff(want, got); diff != "" {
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
