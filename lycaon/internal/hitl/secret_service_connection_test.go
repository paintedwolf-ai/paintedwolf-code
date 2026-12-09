package hitl

import (
	"slices"
	"testing"
)

func TestSecretServiceConnectionAddsOnlyUncoveredPorts(t *testing.T) {
	ports := []uint16{8080, 9090}
	for _, test := range []struct {
		name      string
		authority []ApprovalAuthorityDelta
		want      []uint16
	}{
		{name: "no connection authority", want: ports},
		{name: "chat connections", authority: []ApprovalAuthorityDelta{{Kind: AuthorityGenericGrant, Grant: &ApprovalGrant{ID: "g1", Scope: ApprovalGrantScopeChat, ChatSessionID: "chat", Predicate: ApprovalGrantPredicate{Category: ApprovalGrantCategoryLocalPort, LocalPort: &LocalPort{Port: 0, Connect: true}}}}}},
		{name: "partial ports", authority: []ApprovalAuthorityDelta{{Kind: AuthorityGenericGrant, Grant: &ApprovalGrant{ID: "g2", Scope: ApprovalGrantScopeChat, ChatSessionID: "chat", Predicate: ApprovalGrantPredicate{Category: ApprovalGrantCategoryLocalPort, LocalPort: &LocalPort{Port: 8080, Connect: true}}}}}, want: []uint16{9090}},
		{name: "other chat", authority: []ApprovalAuthorityDelta{{Kind: AuthorityGenericGrant, Grant: &ApprovalGrant{ID: "g3", Scope: ApprovalGrantScopeChat, ChatSessionID: "other", Predicate: ApprovalGrantPredicate{Category: ApprovalGrantCategoryLocalPort, LocalPort: &LocalPort{Port: 0, Connect: true}}}}}, want: ports},
		{name: "listener only", authority: []ApprovalAuthorityDelta{{Kind: AuthorityGenericGrant, Grant: &ApprovalGrant{ID: "g4", Scope: ApprovalGrantScopeChat, ChatSessionID: "chat", Predicate: ApprovalGrantPredicate{Category: ApprovalGrantCategoryLocalPort, LocalPort: &LocalPort{Port: 0, Listen: true}}}}}, want: ports},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := uncoveredServicePorts(ports, test.authority, "chat"); !slices.Equal(got, test.want) {
				t.Fatalf("additional ports = %v, want %v", got, test.want)
			}
			if !slices.Equal(ports, []uint16{8080, 9090}) {
				t.Fatal("connection composition changed its input ports")
			}
		})
	}
}
