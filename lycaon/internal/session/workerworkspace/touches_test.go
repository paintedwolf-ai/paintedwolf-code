package workerworkspace

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/layeredfs"
)

func TestTouchLedgerDropsOnlySettledJobAndReturnsDetachedPaths(t *testing.T) {
	ledger := &TouchLedger{}
	for _, path := range []string{" b.go ", "b.go", "a.go", "a.go", " ", "../outside", ""} {
		ledger.RecordTouch("job", layeredfs.QualifiedPath{Rel: path}, nil, "")
	}
	ledger.RecordTouch("other", layeredfs.QualifiedPath{Rel: "a.go"}, nil, "")
	paths := ledger.Paths(" job ")
	if !reflect.DeepEqual(paths, []string{" ", " b.go ", "a.go", "b.go"}) {
		t.Fatalf("live touched paths=%v", paths)
	}
	paths[0] = "modified"
	if ledger.Paths("job")[0] != " " {
		t.Fatal("reader modified live rewind fence")
	}
	ledger.ClearJob(" job ")
	if len(ledger.Paths("job")) != 0 || !reflect.DeepEqual(ledger.Paths("other"), []string{"a.go"}) {
		t.Fatal("settled job cleanup changed another active job")
	}
}

func TestTouchLedgerCompletenessTracksFreshRunningClearedAndRestartedRounds(t *testing.T) {
	ledger := NewTouchLedger()

	// Fresh running round with no writes: empty and complete.
	ledger.BeginJob("job-running-clean")
	if paths, complete := ledger.Lookup("job-running-clean"); len(paths) != 0 || !complete {
		t.Fatalf("running clean round = (%v, %v), want (nil, true)", paths, complete)
	}

	// Fresh round with writes: complete until cleared.
	ledger.BeginJob("job-written")
	ledger.RecordTouch("job-written", layeredfs.QualifiedPath{Rel: "src/changed.go"}, nil, "")
	if paths, complete := ledger.Lookup("job-written"); !reflect.DeepEqual(paths, []layeredfs.QualifiedPath{{Rel: "src/changed.go"}}) || !complete {
		t.Fatalf("written round = (%v, %v), want ([src/changed.go], true)", paths, complete)
	}

	// Cleared round: empty and incomplete (gap).
	ledger.ClearJob("job-written")
	if paths, complete := ledger.Lookup("job-written"); len(paths) != 0 || complete {
		t.Fatalf("cleared round = (%v, %v), want (nil, false)", paths, complete)
	}

	// Resumed round after restart (new ledger, no BeginJob): new write recorded, but incomplete (gap).
	restarted := NewTouchLedger()
	restarted.RecordTouch("job-restarted", layeredfs.QualifiedPath{Rel: "src/after_restart.go"}, nil, "")
	if paths, complete := restarted.Lookup("job-restarted"); !reflect.DeepEqual(paths, []layeredfs.QualifiedPath{{Rel: "src/after_restart.go"}}) || complete {
		t.Fatalf("restarted round = (%v, %v), want ([src/after_restart.go], false)", paths, complete)
	}
}

func TestWorkerLaunchCoverageBelongsToOneRound(t *testing.T) {
	svc := &Service{Touches: NewTouchLedger()}
	svc.Touches.BeginJob("job")
	check := func(want bool) {
		t.Helper()
		if _, complete := svc.Touches.Lookup("job"); complete != want {
			t.Fatalf("complete = %v, want %v", complete, want)
		}
	}
	first := svc.BeginWorkerEffect("job")
	second := svc.BeginWorkerEffect("job")
	check(false)
	second(false)
	check(false)
	first(false)
	check(true)

	late := svc.BeginWorkerEffect("job")
	svc.Touches.ClearJob("job")
	check(false)
	svc.Touches.BeginJob("job")
	late(true)
	check(true)

	first = svc.BeginWorkerEffect("job")
	second = svc.BeginWorkerEffect("job")
	first(true)
	second(false)
	svc.Touches.BeginJob("job")
	check(false)
	if settle := svc.BeginWorkerEffect("job"); settle != nil {
		t.Fatal("a later launch can still settle a known gap")
	}
}
