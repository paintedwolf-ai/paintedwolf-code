package command

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/sourcenav"
)

func TestReadParseAdmissionRetainsOnlyDeliveredSpanUntilComplete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		release := make(chan struct{})
		entered := make(chan struct{})
		units := &guidance.SourceNavParsedUnits{RootID: "r", ViewID: "v", Path: "a.go", Revision: "one"}
		pool := readParsePool{slots: make(chan struct{}, 1)}
		var calls int
		pool.parse = func(ctx context.Context, in areaReadInput) (string, []string, *guidance.SourceNavParsedUnits) {
			calls++
			if calls == 1 {
				close(entered)
				<-release // Non-interruptible cold initialization.
				if ctx.Err() == nil || string(in.captured) != "alpha" || in.allowRead != nil {
					t.Error("worker lost cancellation or retained borrowed command state")
				}
			}
			return "go", []string{"Alpha"}, units
		}
		in := areaReadInput{rootID: "r", viewID: "v", fileRel: "a.go", revision: "one", firstLine: 2, lastLine: 3,
			captured: []byte("alpha"), allowRead: func(string) bool { return true }}
		var slow, saturated, fast guidance.SourceNavObservation
		started := time.Now()
		if _, ok := pool.record(ctx, &slow, in); ok || time.Since(started) != sourcenav.DefaultForegroundBudget {
			t.Fatalf("foreground did not stop on its deadline after %v", time.Since(started))
		}
		<-entered
		in.captured[0] = 'X'
		if _, ok := pool.record(ctx, &saturated, in); ok || len(pool.slots) != 1 || time.Since(started) != sourcenav.DefaultForegroundBudget {
			t.Fatal("a second miss queued behind or displaced the blocked parse")
		}
		close(release)
		synctest.Wait()
		if calls != 1 || len(pool.slots) != 0 || slow.CaptureWorkElapsed != sourcenav.DefaultForegroundBudget {
			t.Fatalf("calls=%d occupied=%d elapsed=%v", calls, len(pool.slots), slow.CaptureWorkElapsed)
		}
		for _, nav := range []*guidance.SourceNavObservation{&slow, &saturated} {
			if len(nav.Reads) != 1 || len(nav.AreaReads) != 0 {
				t.Fatalf("lost settlement or published optional facts: %+v", nav)
			}
			w := nav.Reads[0]
			_, _, cached := nav.LookupReadCache("r", "v", "a.go", "one")
			if w.FirstLine != 2 || w.LastLine != 3 || w.SourceBytes != nil || w.ParsedUnits != nil || cached {
				t.Fatalf("late or unadmitted work reached the observation: %+v", w)
			}
		}
		in.captured[0] = 'a'
		first, ok := pool.record(ctx, &fast, in)
		if !ok || first.units != units || first.lang != "go" || len(first.callables) != 1 {
			t.Fatalf("fast parse missing after release: %+v", first)
		}
		synctest.Wait()
		in.captured[0] = 'X'
		pool.slots <- struct{}{}
		again, ok := pool.record(ctx, &fast, in)
		<-pool.slots
		if !ok || calls != 2 || again.units != units || string(again.source) != "alpha" || &again.source[0] != &first.source[0] {
			t.Fatalf("same-revision cache hit was copied or required a new slot: %+v", again)
		}
	})
}

func TestReadParseParentCancellationAndWorkerExit(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pool := readParsePool{slots: make(chan struct{}, 1)}
		in := areaReadInput{fileRel: "read.go", firstLine: 1, lastLine: 2, captured: []byte("package demo")}
		release := make(chan struct{})
		pool.parse = func(context.Context, areaReadInput) (string, []string, *guidance.SourceNavParsedUnits) {
			cancel()
			<-release
			return "go", nil, &guidance.SourceNavParsedUnits{}
		}
		var nav guidance.SourceNavObservation
		before := time.Now()
		if _, ok := pool.record(ctx, &nav, in); ok || !time.Now().Equal(before) || len(pool.slots) != 1 {
			t.Fatal("parent cancellation did not release the foreground immediately")
		}
		close(release)
		synctest.Wait()
		if len(pool.slots) != 0 || nav.Reads[0].ParsedUnits != nil {
			t.Fatal("canceled work left a slot or published units")
		}
		if _, ok := pool.capture(ctx, in); ok || len(pool.slots) != 0 {
			t.Fatal("pre-canceled parse admitted")
		}
		pool.parse = func(context.Context, areaReadInput) (string, []string, *guidance.SourceNavParsedUnits) {
			panic("optional analysis failure")
		}
		if _, ok := pool.record(t.Context(), &guidance.SourceNavObservation{}, in); ok || len(pool.slots) != 0 {
			t.Fatal("analysis failure escaped or leaked admission")
		}
	})
}
