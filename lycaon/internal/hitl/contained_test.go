package hitl_test

import (
	"path/filepath"
	"reflect"
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/confine/admissiontest"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/pathgrant"
	"github.com/lycaon/lycaon/internal/pathrule"
	"github.com/lycaon/lycaon/internal/testutil"
)

// TestContainedProvenanceMatchesDefaultConfinement asserts the Contained value the
// gate stamps equals the confinement exec.Run would apply for the same roots.
func TestContainedProvenanceMatchesDefaultConfinement(t *testing.T) {
	admissiontest.Enable(t)
	roots := []string{t.TempDir()}

	req := confine.Request{Roots: roots, GrantedWriteRoots: []string{t.TempDir()}}
	c, ok := confine.DefaultConfinement(req)
	got := hitl.ContainedForRequest(req)
	fromSame := hitl.ContainedFromConfinement(c, ok)

	if ok && !reflect.DeepEqual(got, fromSame) {
		t.Fatalf("ContainedForRequest diverged from ContainedFromConfinement: got=%+v fromSame=%+v", got, fromSame)
	}
	if ok {
		if !got.FSJailed {
			t.Fatal("Contained.FSJailed=false when DefaultConfinement returned ok")
		}
		if got.Egress != hitl.ContainedEgressLabel(c.Network) {
			t.Fatalf("Contained.Egress=%q want %q (network=%v)", got.Egress, hitl.ContainedEgressLabel(c.Network), c.Network)
		}
		if !reflect.DeepEqual(got.Roots, c.Roots) {
			t.Fatalf("Contained.Roots=%v want %v", got.Roots, c.Roots)
		}
	} else if got.FSJailed {
		t.Fatalf("Contained.FSJailed=true when DefaultConfinement returned !ok: %+v", got)
	}

	empty := hitl.ContainedForRequest(confine.Request{})
	if empty.FSJailed || empty.Egress != "" || len(empty.Roots) != 0 {
		t.Fatalf("empty roots must yield zero Contained, got %+v", empty)
	}
}

// TestContainedCarriesDirectIPNarrowing asserts the card and the executed box describe the
// same authority. The gate stamps Contained from its own DefaultConfinement call, so
// narrowing must reach this projection as well as the profile.
func TestContainedCarriesDirectIPNarrowing(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_BYPASS_APPROVALS", "")
	t.Setenv("LYCAON_SANDBOX", "")
	t.Setenv("LYCAON_SANDBOX_NETWORK", "")
	roots := []string{t.TempDir()}

	narrowed := confine.Request{
		Roots: roots, Egress: confine.EgressDirectIP,
		DirectIPDeclared: []string{"udp://time.nist.gov:123"},
	}
	c, ok := confine.DefaultConfinement(narrowed)
	gate := hitl.ContainedForRequest(narrowed)
	if !reflect.DeepEqual(gate, hitl.ContainedFromConfinement(c, ok)) {
		t.Fatal("gate stamp must equal the projection of the confinement the executor applies")
	}
	if !ok {
		t.Skip("confinement unavailable on this platform")
	}
	if !gate.DirectIP {
		t.Fatalf("narrowing must reach the approval fact: %+v", gate)
	}

	wide := confine.Request{Roots: roots, Egress: confine.EgressDirectIP}
	wideStamp := hitl.ContainedForRequest(wide)

	// Approving UDP/123 once must not license the open direct-IP box.
	narrow := gate.EffectiveBoundaryPermits()
	if len(narrow) == 0 || reflect.DeepEqual(narrow, wideStamp.EffectiveBoundaryPermits()) {
		t.Fatalf("narrowed and wide direct IP must be different authorities: %+v", narrow)
	}

	other := confine.Request{
		Roots: roots, Egress: confine.EgressDirectIP,
		DirectIPDeclared: []string{"tcp://db.internal:5432"},
	}
	if reflect.DeepEqual(hitl.ContainedForRequest(other).EffectiveBoundaryPermits(), narrow) {
		t.Fatal("udp/123 and tcp/5432 must be different authorities")
	}

	// A declaration on a mediated request must not influence anything: narrowing exists
	// only for the mode that would otherwise be wide open.
	mediated := hitl.ContainedForRequest(confine.Request{
		Roots: roots, DirectIPDeclared: []string{"udp://time.nist.gov:123"},
	})
	if mediated.DirectIP {
		t.Fatalf("declarations must be inert outside direct IP: %+v", mediated)
	}
}

func TestContainedWriteRootsCarryPathGrants(t *testing.T) {
	admissiontest.Enable(t)
	project := t.TempDir()
	granted := t.TempDir()
	if _, ok := confine.DefaultConfinement(confine.Request{Roots: []string{project}}); !ok {
		t.Skip("confinement unavailable on this platform")
	}

	got := hitl.ContainedForAction(hitl.ActionConfineInputs{
		Roots:      []string{project},
		PathGrants: []pathgrant.Path{{Path: granted, Access: pathgrant.AccessWrite, Tree: true}},
	})
	if !got.FSJailed {
		t.Fatalf("ContainedForAction returned unjailed confinement when DefaultConfinement is available: %+v", got)
	}
	if !confine.PathWithinRoots(granted, got.WriteRoots) {
		t.Fatalf("granted root missing from WriteRoots: %v", got.WriteRoots)
	}
	if !confine.PathWithinRoots(project, got.WriteRoots) {
		t.Fatalf("project root missing from WriteRoots: %v", got.WriteRoots)
	}
	for _, root := range got.Roots {
		if root == granted {
			t.Fatal("granted root leaked into Roots")
		}
	}
}

func TestContainedTaskOverlayStaysOutOfRoots(t *testing.T) {
	admissiontest.Enable(t)
	project := t.TempDir()
	overlay := filepath.Join(t.TempDir(), "not-yet-created")
	if _, ok := confine.DefaultConfinement(confine.Request{Roots: []string{project}}); !ok {
		t.Skip("confinement unavailable on this platform")
	}
	got := hitl.ContainedForAction(hitl.ActionConfineInputs{
		Roots:             []string{project},
		OverlayWriteRoots: []string{overlay},
	})
	if !got.FSJailed {
		t.Fatalf("ContainedForAction returned unjailed confinement for overlay when DefaultConfinement is available: %+v", got)
	}
	if !confine.PathWithinRoots(overlay, got.WriteRoots) {
		t.Fatalf("task overlay missing from WriteRoots: %v", got.WriteRoots)
	}
	for _, root := range got.Roots {
		if root == overlay {
			t.Fatal("task overlay leaked into Roots")
		}
	}
	plain := hitl.ContainedForAction(hitl.ActionConfineInputs{Roots: []string{project}})
	if !plain.FSJailed {
		t.Fatalf("ContainedForAction returned unjailed confinement for plain project when DefaultConfinement is available: %+v", plain)
	}
	if hitl.GrantKey(hitl.ProposedAction{
		Invocation: hitl.ActionInvocation{
			Tool: "command",
		},
		Execution: hitl.ActionExecution{
			Contained: got,
		},
	}).String() !=
		hitl.GrantKey(hitl.ProposedAction{
			Invocation: hitl.ActionInvocation{
				Tool: "command",
			},
			Execution: hitl.ActionExecution{
				Contained: plain,
			},
		}).String() {
		t.Fatal("GrantKey moved after a write-root overlay")
	}
}

func TestContainedProjectionRefusesDirectStateRoot(t *testing.T) {
	state := t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", state)
	got := hitl.ContainedFromConfinement(&confine.Confinement{Roots: []string{state}}, true)
	if !reflect.DeepEqual(got, hitl.Contained{}) {
		t.Fatalf("invalid roots claimed applied confinement: %+v", got)
	}
}

func TestContainedPreservesReadOnlyRootAuthority(t *testing.T) {
	admissiontest.Enable(t)
	state, project := t.TempDir(), t.TempDir()
	t.Setenv("LYCAON_CONFIG_DIR", state)
	output := filepath.Join(state, "session-output", "chat")
	c, ok := confine.DefaultConfinement(confine.Request{Roots: []string{project}, SessionOutputRoot: output})
	if !ok || c == nil {
		t.Fatal("confinement unavailable")
	}
	got := hitl.ContainedFromConfinement(c, ok)
	if !reflect.DeepEqual(got.ReadRoots, c.ReadRoots) || confine.PathWithinRoots(output, got.WriteRoots) {
		t.Fatalf("read-only authority projection = %+v", got)
	}
	c.ReadRoots[0] = project
	if !confine.PathWithinRoots(output, got.ReadRoots) {
		t.Fatal("projection shares mutable read roots")
	}
	if unavailable := hitl.ContainedFromConfinement(c, false); len(unavailable.ReadRoots) != 0 {
		t.Fatal("unapplied boundary exposed read authority")
	}
}

// With the sandbox switched off the card names the rules that do not hold.
func TestContainedNamesPathRulesWithoutASandbox(t *testing.T) {
	admissiontest.Enable(t)
	t.Setenv("LYCAON_SANDBOX", "off")
	rules := []pathrule.Rule{
		{Below: "/", Pattern: "/p/notes.txt", Named: "notes.txt"}, {Below: "/", Pattern: "/p/asked", Named: "asked", Asks: true},
		{Below: "/", Pattern: "/", Named: "/", Asks: true},
	}
	got := hitl.ContainedForRequest(confine.Request{Roots: []string{t.TempDir()}, PathRules: rules})
	if got.FSJailed || !slices.Equal(got.UnheldPathRules, []string{"/", "notes.txt"}) {
		t.Errorf("without a sandbox: %+v", got)
	}
}

// An approval of a file that does not exist yet is not one for what is put in a
// folder of that name.
func TestAnApprovedNewFileOpensNothingBelowIt(t *testing.T) {
	place := filepath.Join(pathgrant.Canonical(t.TempDir()), "new")
	for _, tree := range []bool{false, true} {
		req := hitl.ActionConfineRequest(hitl.ActionConfineInputs{
			PathRules:      []pathrule.Rule{{Below: "/", Pattern: place, Asks: true}},
			ApprovedAccess: []pathgrant.Path{{Path: place, Access: pathgrant.AccessWrite, Tree: tree}},
		})
		compiled, err := req.PathRules[0].Compile()
		testutil.FailErr(t, "compile the opened path rule", err)
		if compiled.Holds(place, pathrule.Write) || compiled.Holds(filepath.Join(place, "inside"), pathrule.Write) == tree {
			t.Errorf("approved with its contents %t: %+v", tree, req.PathRules[0])
		}
	}
}

// A standing grant opens only the path rules that its card named, also where
// the chat's own list of approved folders repeats it. An approval of this call
// opens any.
func TestAStandingGrantOpensOnlyThePathRulesItsCardNamed(t *testing.T) {
	folder := pathgrant.Canonical(t.TempDir())
	write := pathgrant.Path{Path: folder, Access: pathgrant.AccessWrite, Tree: true}
	read := pathgrant.Path{Path: folder, Access: pathgrant.AccessRead, Tree: true}
	named := func(grant pathgrant.Path) pathgrant.Path {
		grant.Rules = []string{"private"}
		return grant
	}
	for name, tc := range map[string]struct {
		in    hitl.ActionConfineInputs
		opens bool
	}{
		"a grant that names the rule":    {hitl.ActionConfineInputs{PathGrants: []pathgrant.Path{named(write)}}, true},
		"a grant that does not":          {hitl.ActionConfineInputs{PathGrants: []pathgrant.Path{write}, OverlayWriteRoots: []string{folder}}, false},
		"a grant to read that does not":  {hitl.ActionConfineInputs{PathGrants: []pathgrant.Path{read}, OverlayReadPaths: []string{folder + "/"}}, false},
		"an approval of this call alone": {hitl.ActionConfineInputs{PathGrants: []pathgrant.Path{write}, ApprovedAccess: []pathgrant.Path{write}}, true},
	} {
		tc.in.PathRules = []pathrule.Rule{{Below: "/", Pattern: folder, Named: "private", Asks: true}}
		access := pathrule.Write
		if len(tc.in.OverlayReadPaths) > 0 {
			access = pathrule.Read
		}
		compiled, err := hitl.ActionConfineRequest(tc.in).PathRules[0].Compile()
		if err != nil {
			t.Fatal(err)
		}
		if opens := !compiled.Holds(filepath.Join(folder, "inside"), access); opens != tc.opens {
			t.Errorf("%s: opens the rule %t, want %t", name, opens, tc.opens)
		}
	}
}
