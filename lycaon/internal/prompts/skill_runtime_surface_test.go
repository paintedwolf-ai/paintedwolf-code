package prompts

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolsurface"
)

func TestSkillRuntimePlanBoundsCatalogCapabilities(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	for _, profile := range []string{CoordinatorProfileID, "web_research", "implement"} {
		for _, state := range []struct {
			name          string
			plan          toolsurface.Plan
			search, fetch bool
		}{
			{"closed", toolsurface.Compile(nil, nil), false, false},
			{"research disabled", toolsurface.Compile([]string{"recall"}, nil), false, false},
			{"search only", toolsurface.Compile([]string{"web_search"}, nil), true, false},
			{"family", toolsurface.Compile([]string{"web_search", "fetch_url"}, nil), true, true},
		} {
			t.Run(profile+"/"+state.name, func(t *testing.T) {
				turn := TurnProjection{ProfileID: profile, Plan: state.plan, Offered: state.plan.ImmediateNames()}
				if profile == CoordinatorProfileID {
					turn.SurfaceID = "implement_investigate"
				}
				reader, err := NewReader(HostFacts{Profiles: profiles, RootCount: 1, WebSearch: true, SessionMode: "agent"}, turn)
				testutil.FailErr(t, "new reader", err)
				vars, err := SkillVars(reader)
				testutil.FailErr(t, "skill vars", err)
				for name, want := range map[string]bool{"web_search": state.search, "fetch_url": state.fetch, "command": false} {
					if vars["profile_has_"+name] != want {
						t.Fatalf("%s=%v want=%v", name, vars["profile_has_"+name], want)
					}
					if requestable, _ := vars["profile_can_request"].(map[string]bool); !state.plan.Addressable(name) && requestable[name] {
						t.Fatalf("absent %s advertised as requestable", name)
					}
				}
				for _, name := range reader.Offered() {
					if !state.plan.Addressable(name) {
						t.Fatalf("catalog reintroduced %s", name)
					}
				}
			})
		}
	}
}

func TestCoordinatorSkillCanTeachDeferredToolWithinRuntimePlan(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	plan := toolsurface.Compile([]string{"request_tools"}, []string{"fetch_url", "web_search"})
	reader, err := NewReader(HostFacts{
		Profiles:    profiles,
		WebSearch:   true,
		SessionMode: "agent",
	}, TurnProjection{
		ProfileID: CoordinatorProfileID,
		SurfaceID: "implement_investigate",
		Plan:      readerLoadedPlan(plan, toolNameSet(plan.AddressableNames())),
		Offered:   readerLoadedOffer(plan, nil, toolNameSet(plan.AddressableNames())),
	})
	testutil.FailErr(t, "new reader", err)
	vars, err := SkillVars(reader)
	testutil.FailErr(t, "skill vars", err)
	if vars["profile_has_fetch_url"] != true || vars["profile_has_web_search"] != true {
		t.Fatal("reachable research workflow was blanked")
	}
	if slices.Contains(reader.Offered(), "command") {
		t.Fatal("runtime-excluded command was taught")
	}
}

func TestPromptSurfaceRespectsClosedRuntimePlan(t *testing.T) {
	profiles, err := sandbox.LoadToolProfiles()
	testutil.FailErr(t, "load tool profiles", err)
	reader, err := NewReader(HostFacts{
		Profiles:    profiles,
		RootCount:   1,
		WebSearch:   true,
		SessionMode: "agent",
	}, TurnProjection{
		ProfileID: CoordinatorProfileID,
		SurfaceID: "implement_investigate",
		Plan:      readerLoadedPlan(toolsurface.Compile(nil, nil), map[string]bool{"web_search": true, "fetch_url": true, "command": true}),
		Offered:   readerLoadedOffer(toolsurface.Compile(nil, nil), nil, map[string]bool{"web_search": true, "fetch_url": true, "command": true}),
	})
	testutil.FailErr(t, "closed runtime surface", err)
	vars := reader.Facts()
	if len(reader.Offered()) != 0 || len(reader.Requestable()) != 0 {
		t.Fatalf("closed plan widened: %v", vars)
	}
}
