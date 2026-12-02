package descriptors_test

import (
	"testing"

	"github.com/lycaon/lycaon/internal/testutil/resourceguard"
)

func TestMain(m *testing.M) { resourceguard.VerifyNoLeaks(m, nil) }
