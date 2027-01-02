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
type KeptHold interface {
	ReserveKept(context.Context, KeptPart, int64) error
	ReserveFreeKept(context.Context, KeptPart, int64) error
}
type SpillHold interface {
	ReserveSpill(context.Context, int64) error
	ReserveFreeSpill(context.Context, int64) error
}
type Room struct{}
func NewSpillRoom(ctx context.Context, a SpillHold) *Room {
	_ = a.ReserveSpill
	_ = a.ReserveFreeSpill(ctx, 1)
	return &Room{}
}
func newKeptRoom(ctx context.Context, h KeptHold) *Room {
	_ = h.ReserveKept(ctx, 0, 1)
	_ = h.ReserveFreeKept(ctx, 0, 1)
	return &Room{}
}
func (*Room) Grow(int64) error { return nil }
`
	const sortSource = `package textutil
import (
	"context"
	"github.com/lycaon/lycaon/internal/tooloutput"
)
type ExternalSort struct{ admit tooloutput.SpillHold }
func (s *ExternalSort) newRun(ctx context.Context, size int64) {
	_ = s.admit.ReserveSpill(ctx, size)
}
`
	const badCaller = `package search
import (
	"context"
	"github.com/lycaon/lycaon/internal/tooloutput"
)
func reserveWholeLimit(ctx context.Context, a tooloutput.SpillHold, k tooloutput.KeptHold, spillBytes int64) {
	_ = a.ReserveSpill(ctx, spillBytes)
	_ = a.ReserveFreeSpill(ctx, spillBytes)
	_ = k.ReserveKept(ctx, 0, spillBytes)
	_ = k.ReserveFreeKept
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
		invariantstest.Expect(t, invariants.Evaluate(invariantstest.Fixture(t, files), rule), invariantstest.Violates, 4)
	})

	t.Run("sort cannot reserve ahead", func(t *testing.T) {
		t.Parallel()
		files := map[string]string{
			"lycaon/internal/tooloutput/room.go":            tooloutputSource,
			"lycaon/internal/tools/native/textutil/sort.go": strings.ReplaceAll(sortSource, "ReserveSpill", "ReserveFreeSpill"),
		}
		res := invariants.Evaluate(invariantstest.Fixture(t, files), rule)
		invariantstest.Expect(t, res, invariantstest.Violates, 1)
		invariantstest.ExpectSite(t, res.Violations, "lycaon/internal/tools/native/textutil/sort.go", 8, 14, invariants.ID{Call: "check", Finding: "violation", Key: "internal/tools/native/textutil/sort.go:(*ExternalSort).newRun"})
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
