package session

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/repomap"
	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSourceNavPoliciesFireThroughPostToolOAR(t *testing.T) {
	// Warm the Go tree-sitter grammar so steady-state 25 ms foreground budget is exercised.
	_ = repomap.TagsFromBytes(t.Context(), "warm.go", []byte("package warm\nfunc w() {}\n"))
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-nav-1"}

	goSrc := "package demo\n\nfunc Outer() {\n\tx := 1\n\ty := 2\n\t_ = x + y\n}\n"
	makeRead := func(invID, turnID string, first, last int) guidance.ToolResultFacts {
		return guidance.ToolResultFacts{
			SourceNav: sourcenav.Observation{
				InvocationID: invID,
				TurnID:       turnID,
				CallerID:     sess.ID,
				Reads: []sourcenav.ReadWindow{{
					RootID:      "root-1",
					ViewID:      "view-1",
					Path:        "demo.go",
					Revision:    "rev-1",
					FirstLine:   first,
					LastLine:    last,
					SourceBytes: []byte(goSrc),
				}},
			},
		}
	}

	// 1. Disabled SOURCE_READ_CONTEXT must not emit and must not claim dedup state.
	for _, rule := range mgr.ToolPolicy.Pipeline.Rules().All() {
		if rule.ID == sourcenav.PolicyReadContext {
			rule.Disabled = true
		}
	}
	disOut, disFacts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command", map[string]any{"command": "sed -n '4,6p' demo.go"}, "x := 1", 1, makeRead("inv-dis", "turn-1", 4, 6))
	if disFacts.HasCode(sourcenav.PolicyReadContext) || disOut != "x := 1" {
		t.Fatalf("disabled policy should not emit: codes=%v out=%q", disFacts.Codes, disOut)
	}

	// Re-enable SOURCE_READ_CONTEXT: next call in the same turn must emit cleanly.
	for _, rule := range mgr.ToolPolicy.Pipeline.Rules().All() {
		if rule.ID == sourcenav.PolicyReadContext {
			rule.Disabled = false
		}
	}
	out, facts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command", map[string]any{"command": "sed -n '4,6p' demo.go"}, "x := 1", 1, makeRead("inv-1", "turn-1", 4, 6))
	if !facts.HasCode(sourcenav.PolicyReadContext) || !strings.Contains(out, "Outer") {
		t.Fatalf("expected %s with Outer, got codes=%v out=%q", sourcenav.PolicyReadContext, facts.Codes, out)
	}

	// 2. Distinct invocation in SAME turn (turn-1) is deduplicated per unit.
	dupOut, dupFacts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command", map[string]any{"command": "sed -n '3,4p' demo.go"}, "func Outer", 1, makeRead("inv-2", "turn-1", 3, 4))
	if dupFacts.HasCode(sourcenav.PolicyReadContext) || dupOut != "func Outer" {
		t.Fatalf("same-turn distinct invocation must deduplicate unit: codes=%v out=%q", dupFacts.Codes, dupOut)
	}

	// 3. Next turn (turn-2) allows re-emission for the unit (missing_boundary).
	nextOut, nextFacts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command", map[string]any{"command": "sed -n '3,4p' demo.go"}, "func Outer", 1, makeRead("inv-3", "turn-2", 3, 4))
	if !nextFacts.HasCode(sourcenav.PolicyReadContext) || !strings.Contains(nextOut, "3-7") {
		t.Fatalf("next turn should emit missing_boundary note, got codes=%v out=%q", nextFacts.Codes, nextOut)
	}

	// 4. Higher-priority OAR warning (DOOM_LOOP_REPEAT_WARN) suppresses SOURCE_AREA_CONTEXT
	// without claiming the first-area slot, so the next ordinary call still emits it.
	areaRaised := guidance.ToolResultFacts{
		SourceNav: sourcenav.Observation{
			InvocationID: "inv-area-1",
			TurnID:       "turn-3",
			CallerID:     sess.ID,
			AreaReads: []sourcenav.AreaRead{{
				RootID:        "root-1",
				ViewID:        "view-1",
				Dir:           "internal/demo",
				ObservedLines: 12,
				DirectFiles:   4,
				DirectDirs:    1,
				NearestGuides: []string{"AGENTS.md"},
			}},
		},
	}
	warnFloor := doomLoopWarnAfter(t, mgr)
	_, doomFacts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command", map[string]any{"command": "cat internal/demo/a.go"}, "ok", warnFloor, areaRaised)
	if !doomFacts.HasCode("DOOM_LOOP_REPEAT_WARN") || doomFacts.HasCode(sourcenav.PolicyAreaContext) {
		t.Fatalf("higher-priority doom warn must supersede area note: codes=%v", doomFacts.Codes)
	}

	// Next eligible call receives SOURCE_AREA_CONTEXT because the suppressed one released its reservation.
	areaRaised.SourceNav.InvocationID = "inv-area-2"
	aOut, aFacts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "python", map[string]any{"code": "open('internal/demo/a.go').read()"}, "ok", 1, areaRaised)
	if !aFacts.HasCode(sourcenav.PolicyAreaContext) || !strings.Contains(aOut, "internal/demo") {
		t.Fatalf("expected SOURCE_AREA_CONTEXT after higher-priority suppression, got codes=%v out=%q", aFacts.Codes, aOut)
	}

	// 5. ForgetSession cleans up session state so internal/demo can fire again after reset.
	mgr.ToolPolicy.ForgetSession(sess.ID)
	areaRaised.SourceNav.InvocationID = "inv-area-3"
	rOut, rFacts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "python", map[string]any{"code": "open('internal/demo/a.go').read()"}, "ok", 1, areaRaised)
	if !rFacts.HasCode(sourcenav.PolicyAreaContext) || !strings.Contains(rOut, "internal/demo") {
		t.Fatalf("expected SOURCE_AREA_CONTEXT after ForgetSession, got codes=%v out=%q", rFacts.Codes, rOut)
	}

	// 6. Worker child sessions never receive coordinator source navigation notes.
	workerSess := &api.Session{ID: "sess-worker-1", ParentSessionID: "sess-nav-1"}
	wOut, wFacts := mgr.ToolPolicy.AfterTool(context.Background(), workerSess, "command", map[string]any{"command": "sed -n '4,6p' demo.go"}, "x := 1", 1, makeRead("inv-w", "turn-1", 4, 6))
	if wFacts.HasCode(sourcenav.PolicyReadContext) || wOut != "x := 1" {
		t.Fatalf("worker session must not emit source nav note: codes=%v out=%q", wFacts.Codes, wOut)
	}
}
