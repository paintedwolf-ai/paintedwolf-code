//go:build darwin || linux

package toolhost

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/sourceledger"
	"github.com/lycaon/lycaon/internal/testdbseed"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/pkg/api"
)

// A program writes unseen, so nothing stops it from taking away what a person
// saved while it ran. The result then names the file and where the saved text is.
func TestASaveDuringAProgramIsNotLostInSilence(t *testing.T) {
	const pause = "echo > ready; cat go; "
	for _, state := range []struct {
		name, script, left string
		saves, lost        bool
	}{
		{name: "written over", script: pause + "echo agent > notes.txt", left: "agent\n", saves: true, lost: true},
		{name: "edited", script: pause + "echo four >> notes.txt", left: personText + "four\n", saves: true, lost: true},
		{name: "removed", script: pause + "rm notes.txt", left: "gone", saves: true, lost: true},
		{name: "person saved last", script: "echo agent > notes.txt; " + pause, left: personText, saves: true},
		{name: "nobody saved", script: pause + "echo agent > notes.txt", left: "agent\n"},
	} {
		t.Run(state.name, func(t *testing.T) {
			u := newUnreadChange(t)
			u.record(t, "notes.txt", api.SourceChangeOriginExternal, "", "", readText)
			u.run(t, "cat notes.txt")
			for _, gate := range []string{"ready", "go"} {
				testutil.FailErr(t, "create gate", syscall.Mkfifo(filepath.Join(u.Dir, gate), 0o600))
			}
			var asked []string
			u.onRead = func(path string) { asked = append(asked, path) }
			saved := make(chan error, 1)
			go func() { saved <- u.saveAtPause(t, state.saves) }()
			if out := u.run(t, "external -- /bin/sh -c '"+state.script+"'"); !ran(out) || u.text("notes.txt") != state.left {
				t.Fatalf("outcome %+v %+v, text %q", out, out.Refusal, u.text("notes.txt"))
			}
			testutil.FailErr(t, "save during the program", <-saved)
			details := u.notice()
			if !state.saves && len(asked) != 0 {
				t.Errorf("nobody saved, and the host still looked at %v", asked)
			}
			if !state.lost {
				if details != nil {
					t.Fatalf("notice %v", details)
				}
				return
			}
			lost, _ := details["unread_saved_during_run"].([]string)
			by, _ := details["changed_by_person"].([]string)
			kept, _ := details["earlier_content"].([]string)
			if want := []string{"notes.txt"}; !slices.Equal(lost, want) || !slices.Equal(by, want) || len(kept) != 1 {
				t.Fatalf("notice %v", details)
			}
			if out := u.run(t, "cat "+kept[0]); !ran(out) || out.Stdout != personText {
				t.Fatalf("the saved text is not readable: %+v %+v", out, out.Refusal)
			}
		})
	}
}

// saveAtPause waits for the program to pause, saves as the editor does where a
// person saves, and lets the program go on.
func (u *unreadChange) saveAtPause(t *testing.T, saves bool) error {
	_, err := os.ReadFile(filepath.Join(u.Dir, "ready"))
	if err == nil && saves {
		err = errors.Join(os.WriteFile(filepath.Join(u.Dir, "notes.txt"), []byte(personText), 0o644),
			u.ledger.Record(t.Context(), sourceledger.RecordInput{
				RecordLocation: sourceledger.RecordLocation{RootID: "r1", Path: "notes.txt", EntryKind: sourceledger.EntryKindFile},
				ProjectID:      testdbseed.DefaultProjectID, Op: api.SourceChangeOpWrite, Origin: api.SourceChangeOriginUser,
				Before: []byte(readText), After: []byte(personText), TS: time.Now().UTC(),
			}))
	}
	return errors.Join(err, os.WriteFile(filepath.Join(u.Dir, "go"), nil, 0o600))
}
