package trainingcapture

import (
	"github.com/lycaon/lycaon/internal/testutil/resourceguard"
	"testing"
)

func TestMain(m *testing.M) { resourceguard.VerifyNoLeaks(m, nil) }
