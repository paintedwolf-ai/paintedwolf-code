package toolcontract_test

import (
	"slices"
	"testing"

	"github.com/lycaon/lycaon/internal/nativemanifest"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

func TestExpandFamiliesGrantsCompanions(t *testing.T) {
	got := toolcontract.ExpandFamilies([]string{"terminal_read", "read"})
	slices.Sort(got)
	want := []string{"read", "terminal_close", "terminal_read", "terminal_send", "terminal_snapshot"}
	if !slices.Equal(got, want) {
		t.Fatalf("expand = %v, want %v", got, want)
	}
}

// Every live resource's own controls form one family, and each tool that starts
// the resource brings all of them, so none joins when the resource does.
func TestLaunchersBringTheControlsOfWhatTheyStart(t *testing.T) {
	cfg, err := nativemanifest.Load()
	testutil.FailErr(t, "load native manifest", err)
	implied := map[string][]string{}
	for _, fact := range cfg.ResourceImpliedFacts() {
		implied[fact] = cfg.ResourceImpliedTools(fact)
	}
	controls := nativemanifest.ExclusiveImplied(implied)
	if len(controls) != len(implied) {
		t.Fatalf("every resource needs its own controls: %v", controls)
	}
	presence := map[string]toolcontract.ResourcePresence{
		nativemanifest.ResourceFactCommandJobs: {CommandJobs: true},
		nativemanifest.ResourceFactTerminals:   {Terminals: true},
		nativemanifest.ResourceFactPages:       {Pages: true},
		nativemanifest.ResourceFactHeldCalls:   {HeldCalls: true},
		nativemanifest.ResourceFactWatches:     {Watches: true},
	}
	for fact, want := range controls {
		live := toolcontract.Implied(presence[fact])
		for _, control := range want {
			got := toolcontract.ExpandFamilies([]string{control})
			slices.Sort(got)
			if !slices.Equal(got, want) {
				t.Fatalf("%s: family of %s = %v, want %v", fact, control, got, want)
			}
			if !toolcontract.ResourceControl(control) || !slices.Contains(live, control) {
				t.Fatalf("%s: %s must be a control the live resource implies", fact, control)
			}
		}
	}
	for fact, live := range presence {
		for _, launcher := range cfg.ResourceLaunchers(fact) {
			offered := toolcontract.ExpandFamilies([]string{launcher})
			for _, control := range toolcontract.Implied(live) {
				if !slices.Contains(offered, control) {
					t.Errorf("%s starts %s and leaves out %s", launcher, fact, control)
				}
			}
			if toolcontract.ResourceControl(launcher) {
				t.Errorf("%s is not a resource control", launcher)
			}
		}
	}
	if got := toolcontract.ExpandFamilies([]string{"wait"}); !slices.Equal(got, []string{"wait"}) {
		t.Fatalf("wait starts nothing and expands to %v", got)
	}
}

func TestIsCatalogDistinguishesStockFromOpenWorld(t *testing.T) {
	if !toolcontract.IsCatalog("command_output") {
		t.Fatal("command_output must be catalog")
	}
	if toolcontract.IsCatalog("mcp_github_create_pr") {
		t.Fatal("MCP names must not be catalog")
	}
}
