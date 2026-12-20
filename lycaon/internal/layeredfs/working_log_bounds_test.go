package layeredfs

import (
	"errors"
	"math"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
)

func TestWorkingRecordFrameSizeBounds(t *testing.T) {
	t.Parallel()

	maxValid := min(int64(math.MaxUint32), int64(math.MaxInt-workingRecordHeader))

	for _, valid := range []int64{0, 1, 4096, maxValid} {
		payloadLen, frameLen, err := workingRecordFrameSize(valid)
		testutil.FailErr(t, "valid payload size", err)
		if int64(payloadLen) != valid {
			t.Fatalf("payloadLen(%d) = %d, want %d", valid, payloadLen, valid)
		}
		if int64(frameLen) != valid+workingRecordHeader {
			t.Fatalf("frameLen(%d) = %d, want %d", valid, frameLen, valid+workingRecordHeader)
		}
	}

	for _, invalid := range []int64{-1, maxValid + 1, math.MaxInt64} {
		if _, _, err := workingRecordFrameSize(invalid); !errors.Is(err, ErrWorkingRecordTooLarge) {
			t.Fatalf("workingRecordFrameSize(%d) err = %v, want ErrWorkingRecordTooLarge", invalid, err)
		}
	}
}
