package contract

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/coordinator/surface"
	"github.com/lycaon/lycaon/internal/coordinator/surfacecatalog"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/toolcontract"
	contractcheck "github.com/lycaon/lycaon/test/contract/internal/check"
)

func TestProfileDeferredToolsGetRequestTools(t *testing.T) {
	t.Parallel()
	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "LoadToolProfiles", err)
	for _, prof := range profiles {
		if len(prof.DeferredTools) > 0 {
			if !prof.Tools["request_tools"] {
				t.Fatalf("profile %s defers tools but request_tools was not injected", prof.ID)
			}
			if prof.ToolDeferred("request_tools") {
				t.Fatalf("profile %s: injected request_tools must be sticky", prof.ID)
			}
		}
		for name := range prof.DeferredTools {
			if !prof.Tools[name] {
				t.Fatalf("profile %s defers %s but does not allow it", prof.ID, name)
			}
		}
	}
}

func TestCoordinatorSurfaceFamiliesCompileComplete(t *testing.T) {
	t.Parallel()
	catalog, err := surfacecatalog.Load()
	contractcheck.FailErr(t, "load surface catalog", err)
	for _, surfaceID := range catalog.SurfaceIDs() {
		declared, rowErr := catalog.Surface(surfaceID)
		contractcheck.FailErr(t, "load surface "+surfaceID, rowErr)
		plan, err := surface.CompileToolPlan(surface.TurnProfile{SurfaceID: surfaceID}, 1)
		contractcheck.FailErr(t, "CompileToolPlan "+surfaceID, err)
		compiled := plan.ImmediateNames()
		compiledSet := make(map[string]struct{}, len(compiled))
		for _, name := range compiled {
			compiledSet[name] = struct{}{}
		}
		for _, name := range declared.Floor {
			family, ok := toolcontract.FamilyOf(name)
			if !ok {
				continue
			}
			for _, member := range toolcontract.ExpandFamilies([]string{name}) {
				if _, ok := compiledSet[member]; !ok {
					t.Fatalf("surface %s lists %s but compile omitted family %s member %s", surfaceID, name, family, member)
				}
			}
		}
	}
}

func TestSkillsReadNeverDeferred(t *testing.T) {
	t.Parallel()
	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "LoadToolProfiles", err)
	granted := 0
	for _, prof := range profiles {
		if !prof.Tools["skills_read"] {
			continue
		}
		granted++
		if prof.ToolDeferred("skills_read") {
			t.Errorf("profile %s grants skills_read but defers it", prof.ID)
		}
	}
	if granted == 0 {
		t.Fatal("no profile grants skills_read")
	}
}

func TestCoordinatorProfileDefersMCPWildcards(t *testing.T) {
	t.Parallel()
	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "LoadToolProfiles", err)
	for _, prof := range profiles {
		if prof.ID != "coordinator" {
			continue
		}
		if !prof.ToolDeferred("mcp_coropa_intel_search") {
			t.Fatal("coordinator must defer mcp_* behind request_tools")
		}
		return
	}
	t.Fatal("coordinator profile missing")
}

func TestWorkerProfilesNeverPinMCPWildcardsSticky(t *testing.T) {
	t.Parallel()
	profiles, err := sandbox.LoadToolProfiles()
	contractcheck.FailErr(t, "LoadToolProfiles", err)
	for _, prof := range profiles {
		if prof.ID == "coordinator" {
			continue
		}
		for name := range prof.StickyTools {
			if strings.HasPrefix(name, "mcp_") && strings.HasSuffix(name, "*") {
				t.Fatalf("profile %s pins wildcard %s sticky", prof.ID, name)
			}
		}
	}
}
