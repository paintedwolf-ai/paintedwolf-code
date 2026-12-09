package clientnotice

import "testing"

func TestValidateStartFailureRecovery(t *testing.T) {
	base := Notice{Kind: "k", Scope: ScopeApp, Title: "Title", Message: "Message."}
	for _, recovery := range StartFailureRecoveries() {
		n := base
		n.StartFailure = &StartFailure{Recovery: recovery}
		if err := n.validate(); err != nil {
			t.Fatalf("%s refused: %v", recovery, err)
		}
	}
	for _, recovery := range []StartFailureRecovery{"", StartFailureRecovery("x" + string(RecoveryReconnect))} {
		n := base
		n.StartFailure = &StartFailure{Recovery: recovery}
		if err := n.validate(); err == nil {
			t.Fatalf("undeclared recovery %q accepted", recovery)
		}
	}
}
