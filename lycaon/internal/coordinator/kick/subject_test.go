package kick

import (
	"context"
	"slices"
	"testing"
)

func TestKicksForDifferentSubjectsQueueSeparately(t *testing.T) {
	engine := &stubEngine{render: func(name string, data map[string]any) (string, error) {
		return name + ":" + data["worker"].(string), nil
	}}
	kicks := &KickEngine{}
	kicks.SetPromptEngine(engine)
	for _, job := range []string{"job-a", "job-b", "job-a"} {
		kicks.QueueDeferred("s1", "coordinator-worker-round-notice",
			WithSubject(job), WithWorkerRoundNotice(WorkerRoundNoticeFacts{JobID: job, Worker: job}))
	}
	var rendered []string
	for kicks.TakePendingKickIDUnless("s1", nil) != "" {
		text, lease, ok, err := kicks.RenderPendingNudge(t.Context(), "s1", CoordinatorKickRenderContext{Reader: kickTestReader(t)})
		if err != nil || !ok {
			t.Fatalf("render = %v %v", ok, err)
		}
		rendered = append(rendered, text)
		kicks.AckPendingNudge("s1", lease)
	}
	want := []string{"coordinator-worker-round-notice:job-a", "coordinator-worker-round-notice:job-b"}
	if !slices.Equal(rendered, want) {
		t.Fatalf("rendered = %v, want one kick per job in arrival order %v", rendered, want)
	}
}

func TestSubjectlessKickCoversEverySubject(t *testing.T) {
	kicks := &KickEngine{}
	kicks.QueueDeferred("s1", "coordinator-worker-task-finished")
	kicks.QueueDeferred("s1", "coordinator-worker-task-finished", WithSubject("job-a"))
	kicks.QueueDeferred("s1", "coordinator-leg-finished", WithSubject("leg-1"))
	got := kicks.PendingKickIDsUnless("s1", nil)
	want := []string{"coordinator-worker-task-finished", "coordinator-leg-finished"}
	if !slices.Equal(got, want) {
		t.Fatalf("pending = %v, want the cycle kick to carry job-a's finish: %v", got, want)
	}
}

func TestPendingKickIDsDropsClearedSubjects(t *testing.T) {
	kicks := &KickEngine{}
	kicks.QueueDeferred("s1", "coordinator-worker-task-finished", WithSubject("job-a"))
	kicks.QueueDeferred("s1", "coordinator-worker-budget-requested", WithSubject("job-a"))
	kicks.QueueDeferred("s1", "coordinator-worker-budget-requested", WithSubject("job-b"))
	answered := func(kickID, subject string) bool {
		return kickID == "coordinator-worker-budget-requested" && subject == "job-a"
	}
	want := []string{"coordinator-worker-task-finished", "coordinator-worker-budget-requested"}
	if got := kicks.PendingKickIDsUnless("s1", answered); !slices.Equal(got, want) {
		t.Fatalf("pending = %v, want %v", got, want)
	}
	if !kicks.HasQueuedKick("s1", "coordinator-worker-budget-requested") {
		t.Fatal("job-b's open request was dropped with job-a's answered one")
	}
}

func TestAckReturnsTheSubjectOfItsOwnLease(t *testing.T) {
	var nilKicks *KickEngine
	if got := nilKicks.AckPendingNudge("s1", 1); got != "" {
		t.Fatalf("nil KickEngine AckPendingNudge = %q, want empty", got)
	}
	kicks := &KickEngine{}
	kicks.SetPromptEngine(&stubEngine{render: func(name string, _ map[string]any) (string, error) { return name, nil }})
	if got := kicks.AckPendingNudge("s1", 0); got != "" {
		t.Fatalf("zero lease AckPendingNudge = %q, want empty", got)
	}
	kicks.QueueDeferred("s1", "coordinator-process-refused", WithSubject("bg-3"), WithCommandRefusal(func(context.Context) string { return "handle=bg-3" }))
	_ = kicks.TakePendingKickIDUnless("s1", nil)
	_, lease, ok, err := kicks.RenderPendingNudge(t.Context(), "s1", CoordinatorKickRenderContext{})
	if err != nil || !ok {
		t.Fatalf("render bg-3 = (%v, %v)", ok, err)
	}
	if got := kicks.AckPendingNudge("s1", lease+99); got != "" {
		t.Fatalf("mismatched lease AckPendingNudge = %q, want empty", got)
	}
	if got := kicks.AckPendingNudge("s1", lease); got != "bg-3" {
		t.Fatalf("AckPendingNudge subject = %q, want bg-3", got)
	}
}
