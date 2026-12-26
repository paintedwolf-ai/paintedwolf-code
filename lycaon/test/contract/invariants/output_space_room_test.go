package invariants_test

import (
	"strings"
	"testing"

	"github.com/lycaon/lycaon/test/contract/invariants"
	"github.com/lycaon/lycaon/test/contract/invariants/forbiddencalls"
	"github.com/lycaon/lycaon/test/contract/invariants/invariantstest"
)

func TestOutputSpaceAheadGrowsThroughRoom(t *testing.T) {
	t.Parallel()
	const tooloutputSource = `package tooloutput
import "context"
type KeptPart int
type KeptAdmission interface {
	ReserveKept(context.Context, KeptPart, int64) (func(), error)
	ReserveFreeKept(context.Context, KeptPart, int64) (func(), error)
}
type SpillAdmission interface {
	ReserveSpill(context.Context, int64) (func(), error)
	ReserveFreeSpill(context.Context, int64) (func(), error)
}
type Room struct{}
func NewSpillRoom(ctx context.Context, a SpillAdmission) *Room {
	_, _ = a.ReserveSpill(ctx, 1)
	_, _ = a.ReserveFreeSpill(ctx, 1)
	return &Room{}
}
func (*Room) Grow(int64) error { return nil }
`
	const sortSource = `package textutil
import (
	"context"
	"github.com/lycaon/lycaon/internal/tooloutput"
)
type sorter struct{ admit tooloutput.SpillAdmission }
func (s *sorter) newRun(ctx context.Context, size int64) {
	_, _ = s.admit.ReserveSpill(ctx, size)
}
`
	const badCaller = `package search
import (
	"context"
	"github.com/lycaon/lycaon/internal/tooloutput"
)
func reserveWholeLimit(ctx context.Context, a tooloutput.SpillAdmission, spillBytes int64) {
	_, _ = a.ReserveSpill(ctx, spillBytes)
	_, _ = a.ReserveFreeSpill(ctx, spillBytes)
}
`
	rule := invariantstest.Rule(t, forbiddencalls.Family, "output-space-ahead-grows-through-room")

	t.Run("permitted room and known-size sort", func(t *testing.T) {
		t.Parallel()
		files := map[string]string{
			"lycaon/internal/tooloutput/room.go":            tooloutputSource,
			"lycaon/internal/tools/native/textutil/sort.go": sortSource,
		}
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Passes, 0)
	})

	t.Run("caller reserving spill_bytes as a whole fails", func(t *testing.T) {
		t.Parallel()
		files := map[string]string{
			"lycaon/internal/tooloutput/room.go":                  tooloutputSource,
			"lycaon/internal/tools/native/textutil/sort.go":       sortSource,
			"lycaon/internal/tools/native/search/grep_aligned.go": badCaller,
		}
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Violates, 2)
	})

	t.Run("renamed anchor fails", func(t *testing.T) {
		t.Parallel()
		files := map[string]string{
			"lycaon/internal/tooloutput/room.go":            strings.ReplaceAll(tooloutputSource, "NewSpillRoom", "RenamedRoom"),
			"lycaon/internal/tools/native/textutil/sort.go": sortSource,
		}
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.MissesAnchor, 0)
	})
}
