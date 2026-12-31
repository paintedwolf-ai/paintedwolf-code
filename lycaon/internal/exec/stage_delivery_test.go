package exec

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/testutil"
)

type countedStage func()

func (s countedStage) Commit(context.Context) { s() }
func (s countedStage) Unconfirmed()           {}

func TestNativeStageRequiresConfirmedExec(t *testing.T) {
	for _, stop := range []int{0, 1, 2} {
		plan := HostLaunch("stage accounting test")
		var prepared, acknowledged []int
		var launched []bool
		plan.BeginWriteAccess = func(*confine.Confinement) func(bool) {
			return func(ran bool) { launched = append(launched, ran) }
		}
		refusal := errors.New("fixture gate closed")
		plan.PrepareStage = func(_ context.Context, i int) (confine.ProcessDelivery, error) {
			prepared = append(prepared, i)
			if i == stop {
				return nil, refusal
			}
			return countedStage(func() { acknowledged = append(acknowledged, i) }), nil
		}
		_, err := RunPipeline(t.Context(), []Stage{{Name: "true"}, {Name: "true"}}, ExecOpts{Launch: plan, Dir: t.TempDir()})
		if stop < 2 && !errors.Is(err, refusal) || stop == 2 && err != nil {
			t.Fatalf("stage %d: %v", stop, err)
		}
		if len(launched) != stop || slices.Contains(launched, false) {
			t.Fatalf("stage %d: launch notices %v", stop, launched)
		}
		indexes := []int{0, 1}
		if !slices.Equal(acknowledged, indexes[:stop]) || !slices.Equal(prepared, indexes[:min(stop+1, 2)]) {
			t.Fatalf("stage %d: prepared %v acknowledged %v", stop, prepared, acknowledged)
		}
	}
}

func TestNativeStageRequiresConfirmedExecAfterHelperRelease(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "unstartable")
	if err := os.WriteFile(path, []byte("#!/missing-fixture-interpreter\n"), 0700); err != nil {
		testutil.FailErr(t, "write file", err)
	}
	plan := HostLaunch("failed exec receipt fixture")
	var starts, prepared, confirmed int
	var launched []bool
	plan.BeginWriteAccess = func(*confine.Confinement) func(bool) {
		return func(ran bool) { launched = append(launched, ran) }
	}
	plan.RecordStart = func(int) error { starts++; return nil }
	plan.PrepareStage = func(context.Context, int) (confine.ProcessDelivery, error) {
		prepared++
		return countedStage(func() { confirmed++ }), nil
	}
	_, err := RunPipeline(t.Context(), []Stage{{Name: path}}, ExecOpts{Dir: dir, Launch: plan})
	if !slices.Equal(launched, []bool{false}) {
		t.Fatalf("exec refusal launch notices %v", launched)
	}
	if err == nil || starts != 1 || prepared != 1 || confirmed != 0 {
		t.Fatalf("start=%d prepare=%d confirm=%d err=%v", starts, prepared, confirmed, err)
	}
}

type recordingStageDelivery struct {
	committed   int
	unconfirmed int
}

func (r *recordingStageDelivery) Commit(context.Context) { r.committed++ }
func (r *recordingStageDelivery) Unconfirmed()           { r.unconfirmed++ }

func TestNativeStageBeginWriteAccessOnlyAndUnconfirmed(t *testing.T) {
	t.Run("BeginWriteAccess without PrepareStage through StartPreparedWith", func(t *testing.T) {
		dir := t.TempDir()
		var launched []bool
		plan := HostLaunch("begin-write-access-only")
		plan.BeginWriteAccess = func(*confine.Confinement) func(bool) {
			return func(ran bool) { launched = append(launched, ran) }
		}

		cmd, cleanup, err := PrepareCommand(t.Context(), "true", nil, ExecOpts{Dir: dir, Launch: plan})
		testutil.FailErr(t, "PrepareCommand true", err)
		defer cleanup()
		testutil.FailErr(t, "StartPreparedWith true", StartPreparedWith(t.Context(), cmd, cmd.Start, TrackProcess))
		testutil.FailErr(t, "Wait true", cmd.Wait())
		if !slices.Equal(launched, []bool{true}) {
			t.Fatalf("confirmed launch notices = %v, want [true]", launched)
		}

		unstartable := filepath.Join(dir, "unstartable-begin-only")
		testutil.FailErr(t, "write unstartable", os.WriteFile(unstartable, []byte("#!/missing-fixture-interpreter\n"), 0o700))
		cmdFail, cleanupFail, err := PrepareCommand(t.Context(), unstartable, nil, ExecOpts{Dir: dir, Launch: plan})
		testutil.FailErr(t, "PrepareCommand unstartable", err)
		defer cleanupFail()
		if err := StartPreparedWith(t.Context(), cmdFail, cmdFail.Start, TrackProcess); err == nil {
			t.Fatal("expected StartPreparedWith failure for unstartable executable")
		}
		if !slices.Equal(launched, []bool{true, false}) {
			t.Fatalf("launch notices after exec refusal = %v, want [true false]", launched)
		}
	})

	t.Run("Unconfirmed sets mayHaveRun and forwards delivery", func(t *testing.T) {
		rec := &recordingStageDelivery{}
		withDelivery := &stageLaunch{delivery: rec}
		if withDelivery.mayHaveRun {
			t.Fatal("fresh stageLaunch must start with mayHaveRun=false")
		}
		withDelivery.Unconfirmed()
		if !withDelivery.mayHaveRun {
			t.Fatal("Unconfirmed must mark mayHaveRun=true")
		}
		if rec.unconfirmed != 1 || rec.committed != 0 {
			t.Fatalf("delivery counts = {committed:%d unconfirmed:%d}, want {0 1}", rec.committed, rec.unconfirmed)
		}

		withoutDelivery := &stageLaunch{}
		withoutDelivery.Unconfirmed()
		if !withoutDelivery.mayHaveRun {
			t.Fatal("BeginWriteAccess-only Unconfirmed must mark mayHaveRun=true")
		}
	})
}
