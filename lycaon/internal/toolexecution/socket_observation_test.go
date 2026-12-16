package toolexecution

import (
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/socketref"
)

func TestSocketObservationFieldsProjectScopeAndState(t *testing.T) {
	var grants []confine.SocketGrant
	for _, id := range []confine.SocketScope{"durable", "chat", "once"} {
		grants = append(grants, confine.SocketGrant{ApprovedPath: "alias", ResolvedPath: "destination", Binding: socketref.Binding{ID: id, Enforcement: socketref.RetainedObject}})
	}
	beforeApproval := socketObservationFields(grants, grants, grants[:2], grants[:1], nil)
	if !reflect.DeepEqual(beforeApproval.scopes, []confine.SocketScope{"durable", "chat", "requested"}) ||
		!reflect.DeepEqual(beforeApproval.states, []string{"existing", "existing", "new"}) {
		t.Fatalf("before approval = %+v", beforeApproval)
	}

	afterApproval := socketObservationFields(grants, grants, grants[:2], grants[:1], grants)
	if !reflect.DeepEqual(afterApproval.scopes, []confine.SocketScope{"durable", "chat", "current_action"}) ||
		!reflect.DeepEqual(afterApproval.states, []string{"existing", "existing", "existing"}) {
		t.Fatalf("after approval = %+v", afterApproval)
	}
}
