package policyfacts

import (
	"testing"

	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/pkg/api"
)

// A password typed in parts is seen once, by the call that completes it.
func TestCredentialTypedInPartsIsSeenOnce(t *testing.T) {
	mgr, _ := newWeakSecretMintObserveManager(t)
	inspector := mgr.credentialSlots(t.Context(), &api.Session{ID: "typed"})
	const command = "export MYSQL_PASSWORD=password"
	whole := len(newTypedCandidates(inspector, "terminal_send", hitl.HeldTyping{}.Continue("input", map[string]any{"input": command + "{Enter}"})))
	if whole != 1 {
		t.Fatalf("typed in one call: %d passwords, want 1", whole)
	}
	for at := range command {
		var held hitl.HeldTyping
		complete := 0
		for _, input := range []string{command[:at], command[at:], "{Enter}"} {
			typed := held.Continue("input", map[string]any{"input": input})
			held = typed.Next
			for _, candidate := range newTypedCandidates(inspector, "terminal_send", typed) {
				if candidate.Value == "password" {
					complete++
				}
			}
		}
		if complete != 1 {
			t.Errorf("split at %d: the password is seen %d times, want 1", at, complete)
		}
	}
}
