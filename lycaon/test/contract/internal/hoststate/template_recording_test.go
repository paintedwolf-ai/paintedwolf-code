package hoststate_test

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/pongoplain"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/test/contract/internal/hoststate"
)

func TestForkedTemplateRecordingPreservesRenderOrder(t *testing.T) {
	const source = "{% if allowed and enabled %}yes{% else %}no{% endif %}"
	template, err := pongoplain.Compile(source)
	testutil.FailErr(t, "compile template", err)
	newTracker := func() *hoststate.CoverageTracker {
		tracker := hoststate.NewCoverageTracker()
		testutil.FailErr(t, "register template", tracker.RegisterTemplate("test/kick.md", source, pongoplain.Isolated))
		tracker.ObserveConditions(nil, nil)
		return tracker
	}
	early := map[string]any{"allowed": true, "enabled": true}
	late := map[string]any{"allowed": true, "enabled": false}
	sequential := newTracker()
	func() {
		defer sequential.Install()()
		sequential.SetCase("early")
		_, err := pongoplain.Execute(t.Context(), template, early)
		testutil.FailErr(t, "render early case", err)
		sequential.SetCase("late")
		for _, input := range []map[string]any{late, early} {
			_, err := pongoplain.Execute(t.Context(), template, input)
			testutil.FailErr(t, "render late case", err)
		}
	}()

	merged := newTracker()
	defer merged.Install()()
	merged.SetCase("early")
	earlyCtx, earlyFork := merged.ForkTemplateRecording(t.Context())
	merged.SetCase("late")
	lateCtx, lateFork := merged.ForkTemplateRecording(t.Context())
	for _, input := range []map[string]any{late, early} {
		_, err := pongoplain.Execute(lateCtx, template, input)
		testutil.FailErr(t, "render late fork", err)
	}
	_, err = pongoplain.Execute(earlyCtx, template, early)
	testutil.FailErr(t, "render early fork", err)
	merged.MergeTemplateRecording(earlyFork)
	merged.MergeTemplateRecording(lateFork)

	if got, want := merged.Report(), sequential.Report(); !reflect.DeepEqual(got, want) {
		t.Fatalf("merged coverage = %+v, want %+v", got, want)
	}
	got, want := merged.Conditions(), sequential.Conditions()
	if len(got) != 1 || len(want) != 1 || !reflect.DeepEqual(got[0].Vectors, want[0].Vectors) {
		t.Fatalf("merged conditions = %+v, want %+v", got, want)
	}
}
