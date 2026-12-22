package tools_test

import (
	"errors"
	"fmt"
	"strings"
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
		{&gitexec.UnsafeRepoConfigError{Keys: []string{"merge.custom.driver", "filter.local.clean"}}, "GIT_REPO_CONFIG_UNSAFE"},
		{&gitexec.SigningUnsupportedError{Detail: "signer unavailable"}, "GIT_SIGNING_UNSUPPORTED"},
		{&gitengine.UnavailableError{Reason: "missing"}, "GIT_ENGINE_UNAVAILABLE"},
	} {
		wrapped := fmt.Errorf("git operation: %w", tc.cause)
		reject := toolrejection.GitFailureObservation(wrapped)
		if reject == nil || reject.Code.String() != tc.code {
			t.Fatalf("typed failure lost its OAR identity: %#v", reject)
		}
		gc := oar.NewGuardContext()
		gc.ObservationData = reject.Data
		facts, err := oar.ProjectActivation(gc)
		if err != nil {
			t.Fatalf("diagnostic projection for %v: %v", reject.Code, err)
		}
		var unsafe *gitexec.UnsafeRepoConfigError
		if errors.As(wrapped, &unsafe) && facts["paintedwolf.keys"] != strings.Join(unsafe.Keys, ", ") {
			t.Fatalf("unsafe keys lost: %#v", reject.Data)
		}
	}
	if reject := toolrejection.GitFailureObservation(errors.New("GIT_REPO_CONFIG_UNSAFE")); reject != nil {
		t.Fatal("ordinary error text became host authority")
	}
}
