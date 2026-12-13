package session

import (
	"context"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/guidance"
	_ "github.com/lycaon/lycaon/internal/repomap/gtsqueries"
	"github.com/lycaon/lycaon/internal/sourcenav"
	"github.com/lycaon/lycaon/pkg/api"
)

func TestSourceNavPoliciesFireThroughPostToolOAR(t *testing.T) {
	mgr := newPostToolGuidanceManager(t)
	sess := &api.Session{ID: "sess-nav-1"}

	goSrc := "package demo\n\nfunc Outer() {\n\tx := 1\n\ty := 2\n\t_ = x + y\n}\n"
	raised := guidance.ToolResultFacts{
		SourceNav: sourcenav.Observation{
			InvocationID: "inv-read-1",
			Reads: []sourcenav.ReadWindow{{
				RootID:      "root-1",
				ViewID:      "view-1",
				Path:        "demo.go",
				Revision:    "rev-1",
				FirstLine:   4,
				LastLine:    6,
				SourceBytes: []byte(goSrc),
			}},
		},
	}

	out, facts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "command", map[string]any{"command": "sed -n '4,6p' demo.go"}, "x := 1", 1, raised)
	if !facts.HasCode(sourcenav.PolicyReadContext) {
		t.Fatalf("expected %s code in facts, got codes=%v out=%q", sourcenav.PolicyReadContext, facts.Codes, out)
	}
	if !strings.Contains(out, "Outer") {
		t.Fatalf("expected rendered OAR warning with Outer, got %q", out)
	}

	// Worker child sessions must not receive coordinator source navigation notes.
	workerSess := &api.Session{ID: "sess-worker-1", ParentSessionID: "sess-nav-1"}
	wOut, wFacts := mgr.ToolPolicy.AfterTool(context.Background(), workerSess, "command", map[string]any{"command": "sed -n '4,6p' demo.go"}, "x := 1", 1, raised)
	if wFacts.HasCode(sourcenav.PolicyReadContext) || wOut != "x := 1" {
		t.Fatalf("worker session should not emit source nav note: codes=%v out=%q", wFacts.Codes, wOut)
	}

	// First-area context fires on SOURCE_AREA_CONTEXT through OAR.
	areaRaised := guidance.ToolResultFacts{
		SourceNav: sourcenav.Observation{
			InvocationID: "inv-area-1",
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
	aOut, aFacts := mgr.ToolPolicy.AfterTool(context.Background(), sess, "python", map[string]any{"code": "open('internal/demo/a.go').read()"}, "ok", 1, areaRaised)
	if !aFacts.HasCode(sourcenav.PolicyAreaContext) {
		t.Fatalf("expected %s code in facts, got codes=%v out=%q", sourcenav.PolicyAreaContext, aFacts.Codes, aOut)
	}
	if !strings.Contains(aOut, "internal/demo") {
		t.Fatalf("expected rendered area warning, got %q", aOut)
	}
}
