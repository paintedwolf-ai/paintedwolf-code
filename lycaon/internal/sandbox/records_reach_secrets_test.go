package sandbox

import (
	"testing"

	"github.com/lycaon/lycaon/internal/recordrelations"
	"github.com/lycaon/lycaon/internal/testutil"
	"github.com/lycaon/lycaon/internal/toolcontract"
)

// A shipped profile lists the project's secrets through the records only when
// it may use the managed-secret tools.
func TestSecretRecordsFollowTheSecretTools(t *testing.T) {
	profiles, err := LoadToolProfiles()
	testutil.FailErr(t, "load shipped profiles", err)
	readers, others := 0, 0
	for _, profile := range profiles {
		holds := false
		for name := range profile.Tools {
			contract, ok := toolcontract.Lookup(name)
			holds = holds || ok && contract.Owner == "secrets" && profile.ToolAllowed(name)
		}
		reach := ProfileReach(profile, nil, recordrelations.CommandScopeUnscoped, recordrelations.Topology{})
		if got := reach.CanRead(recordrelations.Secrets); got != holds {
			t.Errorf("%s reads secrets = %v, holds a secret tool = %v", profile.ID, got, holds)
		}
		if holds {
			readers++
			narrow := profile
			narrow.DenyTools = append([]string{"secret_*"}, profile.DenyTools...)
			if reach := ProfileReach(profile, &narrow, recordrelations.CommandScopeUnscoped, recordrelations.Topology{}); reach.CanRead(recordrelations.Secrets) {
				t.Errorf("%s: a frozen profile without the tools still reads secrets", profile.ID)
			}
		} else {
			others++
		}
	}
	if readers == 0 || others == 0 {
		t.Fatalf("profiles that hold secret tools: %d, that do not: %d", readers, others)
	}
}
