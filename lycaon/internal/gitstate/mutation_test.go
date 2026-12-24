package gitstate

import (
	"context"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

// A listener hears of a running change for as long as any runs, and never of a
// request that was refused.
func TestListenersHearOfRunningChanges(t *testing.T) {
	var heard []bool
	hear := func(changing bool) { heard = append(heard, changing) }
	begin := func(command string) func() {
		t.Helper()
		_, finish, err := BeginMutation(t.Context(), Change{Command: command, Dir: "repo"}, nil)
		testutil.FailErr(t, "begin "+command, err)
		return finish
	}
	expect := func(step string, wantHeard []bool, wantRunning ...string) {
		t.Helper()
		changes, idle := Running()
		var commands []string
		for _, change := range changes {
			commands = append(commands, change.Command)
		}
		if !slices.Equal(heard, wantHeard) || !slices.Equal(commands, wantRunning) || (idle != nil) != (len(wantRunning) > 0) {
			t.Fatalf("%s: heard %v, running %v, want %v and %v", step, heard, commands, wantHeard, wantRunning)
		}
	}

	merge := begin("merge")
	stop := Listen(hear)
	expect("listening during a change", []bool{true}, "merge")
	commit := begin("commit")
	merge()
	expect("the first of two ended", []bool{true}, "commit")
	_, idle := Running()
	commit()
	<-idle
	expect("both ended", []bool{true, false})

	ended, end := context.WithCancel(t.Context())
	end()
	if _, _, err := BeginMutation(ended, Change{Command: "reset"}, nil); err == nil {
		t.Fatal("a request that ended began a change")
	}
	stop()
	begin("add")()
	if _, idle := Running(); idle != nil {
		t.Fatal("a change is still running")
	}
	if last := heard[len(heard)-1]; last {
		t.Fatalf("heard %v, want the refused request to be over", heard)
	}
}
