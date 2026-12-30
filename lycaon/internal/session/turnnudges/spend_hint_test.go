package turnnudges

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/turnload"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/prompts"
	setupanchor "github.com/lycaon/lycaon/internal/testsetup/anchor"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/testutil/extpackstest"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSpendSoftStopDeliversItsHintOrNothing(t *testing.T) {
	setupanchor.Install()
	s := New(turnload.NewLedger(), nil)
	sess := &api.Session{ID: "spend-sess"}
	reader := surfaceReader(t, "implement_investigate", api.SessionModeAgent)

	// Stock hint binding resolves the full OAR hint message with its host marker.
	if invalid := s.SpendSoftStop(t.Context(), sess, prompts.Reader{}); !invalid.Empty() {
		t.Fatalf("SpendSoftStop with invalid reader returned %+v, want empty nudge", invalid)
	}
	nudge := s.SpendSoftStop(t.Context(), sess, reader)
	if nudge.Empty() {
		t.Fatal("expected stock spend soft-stop hint nudge")
	}
	if nudge.SignalID != string(anchor.TurnSpendSoftStop) {
		t.Fatalf("signal id = %q, want %q", nudge.SignalID, anchor.TurnSpendSoftStop)
	}
	if !strings.HasPrefix(nudge.Content, "[host:coordinator-spend-soft-stop]") {
		t.Fatalf("content missing host marker: %q", nudge.Content)
	}
	if !strings.Contains(nudge.Content, "one bounded wind-down round with tools") {
		t.Fatalf("content missing wind-down instructions: %q", nudge.Content)
	}

	// Without a binding there are no wind-down instructions, so the loop
	// must go to its prose closeout instead of granting a tool round.
	t.Cleanup(anchor.SetAnchorsFor(func(context.Context, string) *anchor.Registry { return &anchor.Registry{} }))
	if missing := s.SpendSoftStop(t.Context(), sess, reader); !missing.Empty() {
		t.Fatalf("SpendSoftStop without a binding returned %+v, want an empty nudge", missing)
	}
}

func useSpendSoftStopTemplate(t *testing.T) {
	t.Helper()
	tplReg, err := anchor.LoadRegistryFromConfigRootWithCatalog(extpackstest.WithUnit(&extpacks.EffectiveCatalog{}, "host/bindings/spend-soft-stop", `
on: turn.spend.soft_stop
selector: {surface: coordinator}
effect: inform
render: coordinator-spend-soft-stop
tier: builtin
`))
	testutil.FailErr(t, "load the template binding", err)
	release := anchor.SetAnchorsFor(func(context.Context, string) *anchor.Registry { return tplReg })
	t.Cleanup(release)
}

func TestSpendSoftStopTemplateOverrideRequiresFullCopy(t *testing.T) {
	useSpendSoftStopTemplate(t)
	sess := &api.Session{ID: "spend-tpl-sess"}
	reader := surfaceReader(t, "implement_investigate", api.SessionModeAgent)
	s := New(turnload.NewLedger(), nil)
	if got := s.SpendSoftStop(t.Context(), sess, reader); !got.Empty() {
		t.Fatalf("SpendSoftStop with nil prompts returned %+v, want empty", got)
	}

	r := &recordedKick{}
	s.SetPrompts(r)
	if got := s.SpendSoftStop(t.Context(), sess, prompts.Reader{}); !got.Empty() {
		t.Fatalf("SpendSoftStop with no request reader returned %+v, want empty", got)
	}
	got := s.SpendSoftStop(t.Context(), sess, reader)
	if got.Empty() || got.Content != "coordinator-spend-soft-stop" || got.SignalID != string(anchor.TurnSpendSoftStop) {
		t.Fatalf("SpendSoftStop template override = %+v, want rendered stem", got)
	}
}
