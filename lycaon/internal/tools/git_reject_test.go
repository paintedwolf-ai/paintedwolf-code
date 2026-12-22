package tools_test

import (
	"errors"
	"fmt"
	"reflect"
	"testing"

	"github.com/lycaon/lycaon/internal/gitengine"
	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/oar"
	"github.com/lycaon/lycaon/internal/toolrejection"
)

func TestGitSerializedFailuresKeepPolicyIdentity(t *testing.T) {
	for _, tc := range []struct {
		cause error
		code  string
	}{
		{&gitexec.UnsafeRepoConfigError{Keys: []string{"merge.custom.driver"}}, "GIT_REPO_CONFIG_UNSAFE"},
		{&gitexec.SigningUnsupportedError{Detail: "signer unavailable"}, "GIT_SIGNING_UNSUPPORTED"},
		{&gitengine.UnavailableError{Reason: "missing"}, "GIT_ENGINE_UNAVAILABLE"},
	} {
		err := fmt.Errorf("git operation: %w", tc.cause)
		reject := toolrejection.GitFailureObservation(err)
		if reject == nil || reject.Code.String() != tc.code {
			t.Fatalf("typed failure lost its OAR identity: %#v", reject)
		}
		gc := oar.NewGuardContext()
		gc.ObservationData = reject.Data
		if _, err := oar.ProjectActivation(gc); err != nil {
			t.Fatalf("diagnostic projection for %v: %v", reject.Code, err)
		}
		if tc.code == "GIT_REPO_CONFIG_UNSAFE" && !reflect.DeepEqual(reject.Data["keys"], []string{"merge.custom.driver"}) {
			t.Fatalf("unsafe keys lost: %#v", reject.Data)
		}
	}
	if reject := toolrejection.GitFailureObservation(errors.New("GIT_REPO_CONFIG_UNSAFE")); reject != nil {
		t.Fatal("ordinary error text became host authority")
	}
}
