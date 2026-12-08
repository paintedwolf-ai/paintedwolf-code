package toolexecution

import (
	"testing"

	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

// An operation runs exactly where its scope admits it; an addressed-session
// operation called from a worker refuses with a code naming the operation.
func TestSessionScopeRefusalFollowsDeclaredScope(t *testing.T) {
	for _, scope := range []toolcontract.SessionScope{toolcontract.SessionScopeAny, toolcontract.SessionScopeWorkerChild, toolcontract.SessionScopeAddressed} {
		contract := toolcontract.Contract{SessionScope: scope}
		for _, workerChild := range []bool{false, true} {
			err := sessionScopeRefusal(contract, "git_checkout", workerChild)
			if admitted := contract.AdmitsSession(workerChild); admitted != (err == nil) {
				t.Fatalf("scope %q worker=%v: admitted=%v err=%v", scope, workerChild, admitted, err)
			}
			if err == nil {
				continue
			}
			rejected := toolrejection.AsToolReject(err)
			coded := rejected != nil && rejected.Code == OperationAddressedSessionOnlyCode && rejected.Data["tool"] == "git_checkout"
			if coded != (scope == toolcontract.SessionScopeAddressed) {
				t.Fatalf("scope %q worker=%v: refusal %v", scope, workerChild, err)
			}
		}
	}
}
