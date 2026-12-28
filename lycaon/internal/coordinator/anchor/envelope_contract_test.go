package anchor_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/flosch/pongo2/v6"
	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/configlayout"
	"github.com/lycaon/lycaon/internal/coordinator/anchor"
	"github.com/lycaon/lycaon/internal/coordinator/kick"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
)

func loadTestRegistry(t *testing.T) *anchor.Registry {
	t.Helper()
	reg, err := anchor.LoadRegistryFromConfigRoot()
	testutil.FailErr(t, "LoadRegistryFromConfigRoot", err)
	anchor.SetDefaultRegistry(reg)
	t.Cleanup(func() { anchor.SetDefaultRegistry(nil) })
	return reg
}

func TestKickTemplateIDRoundTrip(t *testing.T) {
	loadTestRegistry(t)
	for _, id := range []anchor.ID{
		anchor.GateBlocked, anchor.ComposeDone, anchor.LegFinished, anchor.WorkerTaskFinished,
		anchor.PhaseAdvanced, anchor.WaitTimerFired, anchor.ScanFinished, anchor.ProcessFinished,
		anchor.WorkerRoundNotice, anchor.FeedbackPending, anchor.FeedbackReceived,
		anchor.OverlayPromoteComplete,
	} {
		if got, ok := anchor.ParseID(string(id)); !ok || got != id {
			t.Fatalf("ParseID(%q)=%q ok=%v want %s", id, got, ok, id)
		}
		tmpl := anchor.InformRender(id)
		if tmpl == "" {
			t.Fatalf("%s: empty InformRender", id)
		}
		parsed, ok := anchor.ParseID(tmpl)
		if !ok || parsed != id {
			t.Fatalf("ParseID(%q)=%q ok=%v want %s", tmpl, parsed, ok, id)
		}
	}
}

func TestBindingFilenameIsNotAnchorIdentity(t *testing.T) {
	loadTestRegistry(t)
	if _, ok := anchor.ParseID("leg-finished"); ok {
		t.Fatal("binding filenames must not resolve as anchor identities")
	}
}

func TestCatalogContainsKickMappedAnchors(t *testing.T) {
	raw, err := config.Read(config.AnchorCatalog)
	testutil.FailErr(t, "read catalog", err)
	var doc struct {
		Anchors []struct {
			ID string `yaml:"id"`
		} `yaml:"anchors"`
	}
	testutil.FailErr(t, "yaml", yaml.Unmarshal(raw, &doc))
	have := map[string]bool{}
	for _, a := range doc.Anchors {
		have[a.ID] = true
	}
	required := []anchor.ID{
		anchor.GateBlocked, anchor.ComposeDone, anchor.LegFinished, anchor.WorkerTaskFinished,
		anchor.PhaseAdvanced,
		anchor.ReviewLoopContinue, anchor.ReviewLoopDecide,
		anchor.FeedbackPending, anchor.FeedbackReceived, anchor.WorkerTaskStarted,
		anchor.WaitTimerFired, anchor.OverlayPromoteComplete, anchor.ScanFinished, anchor.ScanDelta, anchor.ProcessFinished,
		anchor.WorkerRoundNotice, anchor.CoordinatorCloseout,
		anchor.CoordinatorCitationGrounding, anchor.CoordinatorReportDocument, anchor.ProjectRootsChanged, anchor.ProjectPostureChanged, anchor.ProjectRootDetachCanceled,
		anchor.WorkerCloseout, anchor.WorkerCancelCloseout,
		anchor.WorkerCitationGrounding, anchor.LoopWake, anchor.BoardChanged,
		anchor.ProgressMissing, anchor.ProgressStale, anchor.PhaseExitRequired,
		anchor.AuthzSealFailed, anchor.TurnCloseout, anchor.TurnIterationsLow,
		anchor.TurnSpendRunwayLow, anchor.TurnSpendSoftStop, anchor.OutboundSecretWithheld,
		"tool.pre_invoke", "coordinator.post_turn",
	}
	for _, id := range required {
		if !have[string(id)] {
			t.Fatalf("catalog missing %s", id)
		}
	}
}

func TestEmittedKickRendersConsistentlyAcrossSessions(t *testing.T) {
	reg := loadTestRegistry(t)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(engine)
	bus := anchor.NewBus(kicks)
	bus.SetRegistry(reg)

	done := time.Now().UTC().Add(-2 * time.Minute)
	cases := []struct {
		name string
		id   anchor.ID
		env  anchor.Envelope
		live kick.CoordinatorKickRenderContext
	}{
		{name: "compose-done", id: anchor.ComposeDone},
		{
			name: "gate-blocked",
			id:   anchor.GateBlocked,
			live: kick.CoordinatorKickRenderContext{
				FailedLeaves: []string{"gate.evidence"},
				GateObligations: []prompts.GateObligation{{
					ID: "gate.evidence", Purpose: "prove", Satisfy: []string{"x"}, Missing: []string{"x"},
				}},
			},
		},
		{
			name: "leg-finished",
			id:   anchor.LegFinished,
			env:  anchor.Envelope{CompletedAt: &done, WorkerDigest: "Host worker digest — agent=implementer status=complete"},
		},
		{
			name: "scan-finished",
			id:   anchor.ScanFinished,
			env: anchor.Envelope{
				ScanID: "scan-1", ScanStatus: "completed", ScanCategories: "secrets", ScanFindingsCount: 2,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bus.Emit(context.Background(), "first", tc.id, tc.env)
			id := kicks.TakePendingKickIDUnless("first", nil)
			if id != anchor.InformRender(tc.id) {
				t.Fatalf("pending id = %q want %q", id, anchor.InformRender(tc.id))
			}
			tc.live.Reader = declaredRequestReader(t)
			text, lease, ok, _ := kicks.RenderPendingNudge(t.Context(), "first", tc.live)
			if !ok || strings.TrimSpace(text) == "" {
				t.Fatal("expected rendered nudge text")
			}
			kicks.AckPendingNudge("first", lease)
			bus.Emit(context.Background(), "second", tc.id, tc.env)
			_ = kicks.TakePendingKickIDUnless("second", nil)
			text2, lease2, ok, _ := kicks.RenderPendingNudge(t.Context(), "second", tc.live)
			if !ok {
				t.Fatal("second render missing")
			}
			kicks.AckPendingNudge("second", lease2)
			if text != text2 {
				t.Fatalf("render drift:\n---\n%s\n---\n%s", text, text2)
			}
		})
	}
}

func TestKickTemplateReceivesStructuredContext(t *testing.T) {
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "LoadToolProfiles", err)
	reader, err := prompts.NewReader(prompts.HostFacts{
		Profiles:  profiles,
		RootCount: 1,
		WebSearch: true,
	}, prompts.TurnProjection{
		ProfileID: prompts.CoordinatorProfileID,
		Declared:  true,
	})
	testutil.FailErr(t, "NewReader coordinator", err)
	out, err := engine.RenderKick(t.Context(), reader, "coordinator-gate-blocked", map[string]any{
		"gate_obligations": []map[string]any{{
			"id": "gate.evidence", "purpose": "prove", "missing": []string{"missing-input"}, "satisfy": []string{"required-input"},
		}},
	})
	testutil.FailErr(t, "render structured kick", err)
	for _, want := range []string{"gate.evidence", "missing-input", "required-input"} {
		if !strings.Contains(out, want) {
			t.Fatalf("structured kick %q missing %q", out, want)
		}
	}
}

func TestKickTemplatesParseAndPhaseAdvancedBranchControls(t *testing.T) {
	// Parse every platform kick template with the real pongo2 parser instead of regex scanning.
	entries, err := config.List(config.PlatformGuidance)
	testutil.FailErr(t, "readdir kicks", err)
	parsedCount := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "coordinator-") && !strings.HasPrefix(name, "worker-") && !strings.HasPrefix(name, "survey-") {
			continue
		}
		raw, err := config.Read(config.PlatformGuidance.Join(name))
		testutil.FailErr(t, "read "+name, err)
		if _, err := pongo2.FromString(string(raw)); err != nil {
			t.Errorf("%s failed pongo2 parse: %v", name, err)
		}
		parsedCount++
	}
	if parsedCount == 0 {
		t.Fatal("expected platform kick templates")
	}

	// Producer + renderer controls for branch-only inputs on anchor.PhaseAdvanced (held vs committed).
	reg := loadTestRegistry(t)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(engine)
	bus := anchor.NewBus(kicks)
	bus.SetRegistry(reg)

	cases := []struct {
		name    string
		session string
		env     anchor.Envelope
		want    []string
		forbid  []string
	}{
		{
			name:    "held-with-phase",
			session: "sess-held-phase",
			env: anchor.Envelope{
				AdvanceHeld: &anchor.PhaseEntryPrompt{RunID: "run-1", PhaseID: "hunt", EntryID: 3},
				Vars: map[string]any{
					"advance_held":       true,
					"advance_held_phase": "hunt",
					"workflow_id":        "wf-alpha",
				},
			},
			want:   []string{"could not advance phase `hunt`", "wf-alpha"},
			forbid: []string{"Phase advanced to", "could not advance the current phase"},
		},
		{
			name:    "held-without-phase",
			session: "sess-held-generic",
			env: anchor.Envelope{
				AdvanceHeld: &anchor.PhaseEntryPrompt{RunID: "run-1", PhaseID: "hunt", EntryID: 4},
				Vars: map[string]any{
					"advance_held": true,
					"workflow_id":  "wf-alpha",
				},
			},
			want:   []string{"could not advance the current phase", "wf-alpha"},
			forbid: []string{"Phase advanced to"},
		},
		{
			name:    "committed-advanced",
			session: "sess-committed",
			env: anchor.Envelope{
				Vars: map[string]any{
					"current_phase": "verify",
					"workflow_id":   "wf-alpha",
				},
			},
			want:   []string{"Phase advanced to `verify`", "wf-alpha"},
			forbid: []string{"could not advance"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bus.Emit(t.Context(), tc.session, anchor.PhaseAdvanced, tc.env)
			gotID := kicks.TakePendingKickIDUnless(tc.session, nil)
			if gotID != anchor.InformRender(anchor.PhaseAdvanced) {
				t.Fatalf("pending id = %q, want %q", gotID, anchor.InformRender(anchor.PhaseAdvanced))
			}
			text, lease, ok, _ := kicks.RenderPendingNudge(t.Context(), tc.session, kick.CoordinatorKickRenderContext{
				Reader: declaredRequestReader(t),
			})
			if !ok {
				t.Fatal("expected pending PhaseAdvanced nudge to render")
			}
			kicks.AckPendingNudge(tc.session, lease)
			for _, w := range tc.want {
				if !strings.Contains(text, w) {
					t.Errorf("%s: rendered %q missing %q", tc.name, text, w)
				}
			}
			for _, f := range tc.forbid {
				if strings.Contains(text, f) {
					t.Errorf("%s: rendered %q unexpectedly contains %q", tc.name, text, f)
				}
			}
		})
	}
}
