package toolexecution

import (
	"testing"

	"github.com/lycaon/lycaon/internal/capabilitygrants"
	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/socketref"
)

func TestSocketReviewSelectsScopeByBinding(t *testing.T) {
	var grants []confine.SocketGrant
	for _, id := range []string{"first", "second", "third"} {
		grants = append(grants, confine.SocketGrant{ApprovedPath: "alias", ResolvedPath: "destination", Binding: socketref.Binding{ID: id, Enforcement: socketref.RetainedObject}})
	}
	for _, approved := range []bool{false, true} {
		var authorized []confine.SocketGrant
		last := confine.SocketScopeRequested
		if approved {
			authorized = grants
			last = confine.SocketScopeCurrentAction
		}
		got := socketReviewScopes(grants, grants[:2], grants[:1], authorized)
		for i, want := range []confine.SocketScope{confine.SocketScopeDurable, confine.SocketScopeChat, last} {
			if scope := got[capabilitygrants.SocketGrantPairKey(grants[i])]; scope != want {
				t.Fatalf("socket %d approval %v scope %q, want %q", i, approved, scope, want)
			}
		}
	}
}
