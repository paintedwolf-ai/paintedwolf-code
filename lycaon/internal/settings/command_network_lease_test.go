package settings_test

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/settings/settingstest"
	"github.com/lycaon/lycaon/internal/testutil"
)

// A command-network lease covers the command and folder its card names, in the
// chat that approved it, and nothing else.
func TestCommandNetworkLeaseCoversWhatItsCardNames(t *testing.T) {
	type launch struct{ command, dir, chat string }
	var launches []launch
	for _, command := range []string{"make test", "make deploy", ""} {
		for _, dir := range []string{"/work/app", "/work/app/tools", "/work/other", ""} {
			for _, chat := range []string{"chat-a", "chat-b"} {
				launches = append(launches, launch{command, dir, chat})
			}
		}
	}
	dial := func(l launch, host string) hitl.ProposedAction {
		return hitl.ProposedAction{
			Invocation:   hitl.ActionInvocation{Tool: hitl.NetworkEgressTool, Args: map[string]any{"host": host}, WorkingDir: l.dir},
			Presentation: hitl.ActionPresentation{Command: l.command},
			Scope:        hitl.ActionScope{ProjectID: "project", ProjectDir: "/work/app", SessionID: l.chat, RootSessionID: l.chat},
		}
	}
	for _, approved := range launches {
		offer, offered := hitl.CommandNetworkOffer(dial(approved, "first.example"))
		if want := approved.command != "" && approved.dir != ""; offered != want {
			t.Fatalf("%+v: offered = %t, want %t", approved, offered, want)
		}
		if !offered {
			continue
		}
		if !strings.Contains(offer.Coverage, "`"+approved.command+"`") || !strings.Contains(offer.Coverage, "`"+approved.dir+"`") {
			t.Fatalf("%+v: the card does not name what it covers: %q", approved, offer.Coverage)
		}
		store, err := settings.NewApprovalStoreAt(filepath.Join(t.TempDir(), "approvals.yaml"))
		testutil.FailErr(t, "load approval store", err)
		gate := settings.NewRuleApprovalGate(store, settingstest.EmptySources())
		_, err = gate.ApplyGrant(offer.Grant)
		testutil.FailErr(t, "save lease", err)
		for _, later := range launches {
			if got, want := gate.GrantCovers(dial(later, "second.example")), later == approved; got != want {
				t.Errorf("approved %+v: covers %+v = %t, want %t", approved, later, got, want)
			}
		}
	}
}
