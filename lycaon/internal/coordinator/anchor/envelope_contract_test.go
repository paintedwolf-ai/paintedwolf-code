package anchor_test

import (
	"context"
	"regexp"
	"strings"
	"testing"
	"time"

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

var (
	pongoVarRe      = regexp.MustCompile(`\{\{\s*([a-zA-Z_][a-zA-Z0-9_]*)`)
	pongoIfRe       = regexp.MustCompile(`\{%\s*(?:if|elif)\s+([^%]+)%\}`)
	pongoForRe      = regexp.MustCompile(`\{%\s*for\s+([a-zA-Z_][a-zA-Z0-9_]*)(?:\s*,\s*([a-zA-Z_][a-zA-Z0-9_]*))?\s+in\s+([a-zA-Z_][a-zA-Z0-9_]*)`)
	pongoSetRe      = regexp.MustCompile(`\{%\s*with\s+([a-zA-Z_][a-zA-Z0-9_]*)\s*=`)
	pongoQuotedRe   = regexp.MustCompile(`"[^"]*"|'[^']*'`)
	pongoIdentRe    = regexp.MustCompile(`(^|[^a-zA-Z0-9_.])([a-zA-Z_][a-zA-Z0-9_]*)`)
	pongoIfKeywords = map[string]bool{
		"and": true, "or": true, "not": true, "in": true,
		"true": true, "false": true, "True": true, "False": true,
		"nil": true, "null": true, "none": true, "None": true,
		"forloop": true,
	}
)

func TestKickTemplateVarsSubsetOfEnvelopeKeys(t *testing.T) {
	rawCatalog, err := config.Read(config.AnchorCatalog)
	testutil.FailErr(t, "read catalog", err)
	var catalog struct {
		Anchors []struct {
			Envelope struct {
				Vars map[string]any `yaml:"vars"`
			} `yaml:"envelope"`
		} `yaml:"anchors"`
	}
	testutil.FailErr(t, "unmarshal catalog", yaml.Unmarshal(rawCatalog, &catalog))

	allowed := make(map[string]bool)
	for _, a := range catalog.Anchors {
		for k := range a.Envelope.Vars {
			allowed[k] = true
		}
	}
	reader := declaredRequestReader(t)
	if readerVars, err := prompts.Vars(reader, nil); err == nil {
		for k := range readerVars {
			allowed[k] = true
		}
	}
	// Live render-context keys supplied outside catalog.yaml envelope.vars.
	for _, k := range []string{
		"active_root", "after_count", "after_omitted_count", "allowed_top_level_keys", "attempt",
		"can_recall", "changes", "changes_omitted", "command_completion", "command_refusal", "current_phase",
		"document_citation_targets", "document_issues", "drafted_synthesis", "label", "leg_id",
		"max_attempts", "mints", "new_primary",
		"observed_handles_omitted", "observed_handles_sample",
		"observed_paths_omitted", "observed_paths_sample",
		"observed_urls_omitted", "observed_urls_sample",
		"offenders_omitted", "offenders_sample", "offending_keys", "overlays", "pinned_body_chars",
		"primary_changed", "progress_closure_armed", "progress_open_items",
		"repair_observations", "repair_targets", "resume_work_allowed", "retained_document",
		"run_report", "session_folder_changed", "workers",
	} {
		allowed[k] = true
	}

	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})

	entries, err := config.List(config.PlatformGuidance)
	testutil.FailErr(t, "readdir kicks", err)
	compiled := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".md") {
			continue
		}
		name := e.Name()
		if !strings.HasPrefix(name, "coordinator-") && !strings.HasPrefix(name, "worker-") && !strings.HasPrefix(name, "survey-") {
			continue
		}
		if _, err := engine.RenderKick(t.Context(), reader, strings.TrimSuffix(name, ".md"), map[string]any{}); err != nil {
			t.Errorf("%s failed product RenderKick compile: %v", name, err)
		}
		compiled++

		raw, err := config.Read(config.PlatformGuidance.Join(name))
		testutil.FailErr(t, "read "+name, err)
		src := string(raw)
		locals := map[string]bool{"forloop": true}
		checkVar := func(v, kind string) {
			if locals[v] || pongoIfKeywords[v] {
				return
			}
			if !allowed[v] {
				t.Errorf("%s references %s %q not in Envelope/reader/live allowlist", name, kind, v)
			}
		}
		for _, m := range pongoForRe.FindAllStringSubmatch(src, -1) {
			locals[m[1]] = true
			if m[2] != "" {
				locals[m[2]] = true
			}
			checkVar(m[3], "for-in")
		}
		for _, m := range pongoSetRe.FindAllStringSubmatch(src, -1) {
			locals[m[1]] = true
		}
		for _, m := range pongoVarRe.FindAllStringSubmatch(src, -1) {
			checkVar(m[1], "{{ }}")
		}
		for _, m := range pongoIfRe.FindAllStringSubmatch(src, -1) {
			expr := pongoQuotedRe.ReplaceAllString(m[1], " ")
			for _, id := range pongoIdentRe.FindAllStringSubmatch(expr, -1) {
				checkVar(id[2], "{% if %}")
			}
		}
	}
	if compiled == 0 {
		t.Fatal("expected platform kick templates")
	}
}

func TestPhaseAdvancedBranchControls(t *testing.T) {
	reg := loadTestRegistry(t)
	engine := prompts.NewFileTemplateEngineLayers(prompts.PromptLayers{ModuleRoot: configlayout.FindModuleRoot()})
	kicks := &kick.KickEngine{}
	kicks.SetPromptEngine(engine)
	bus := anchor.NewBus(kicks)
	bus.SetRegistry(reg)

	cases := []struct {
		name         string
		session      string
		env          anchor.Envelope
		currentPhase string
		want         []string
		forbid       []string
	}{
		{
			name:    "held-with-phase",
			session: "sess-held-phase",
			env: anchor.Envelope{
				AdvanceHeld: &anchor.PhaseEntryPrompt{RunID: "run-1", PhaseID: "hunt", EntryID: 3},
				Vars: map[string]any{
					"advance_held":       true,
					"advance_held_phase": "hunt",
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
				},
			},
			want:   []string{"could not advance the current phase", "wf-alpha"},
			forbid: []string{"Phase advanced to"},
		},
		{
			name:         "committed-advanced",
			session:      "sess-committed",
			currentPhase: "verify",
			env:          anchor.Envelope{},
			want:         []string{"Phase advanced to `verify`", "wf-alpha"},
			forbid:       []string{"could not advance"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			bus.Emit(t.Context(), tc.session, anchor.PhaseAdvanced, tc.env)
			gotID := kicks.TakePendingKickIDUnless(tc.session, nil)
			if gotID != anchor.InformRender(anchor.PhaseAdvanced) {
				t.Fatalf("pending id = %q, want %q", gotID, anchor.InformRender(anchor.PhaseAdvanced))
			}
			// Supply workflow_id and current_phase as live facts so the product's own assignment is exercised.
			text, lease, ok, _ := kicks.RenderPendingNudge(t.Context(), tc.session, kick.CoordinatorKickRenderContext{
				Reader:       declaredRequestReader(t),
				WorkflowID:   "wf-alpha",
				CurrentPhase: tc.currentPhase,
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
