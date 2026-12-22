package repotest

import (
	"context"
	"errors"
	"runtime"
	"slices"
	"testing"
	"time"

	"github.com/lycaon/lycaon/internal/repoinfo"
)

type stubProvider struct {
	warmed     []string
	events     []string
	briefFn    func(ctx context.Context, projectDir string) (*repoinfo.Brief, error)
	waitFn     func(ctx context.Context) error
	busyFn     func() bool
	epochFn    func() uint64
	waitCalls  int
	briefCalls int
}

func (p *stubProvider) Brief(ctx context.Context, projectDir string) (*repoinfo.Brief, error) {
	p.events = append(p.events, "brief")
	p.briefCalls++
	return p.briefFn(ctx, projectDir)
}

func (p *stubProvider) KnownEmpty(context.Context, string) (bool, error) { return false, nil }
func (p *stubProvider) Warm(projectDir string) {
	p.events = append(p.events, "warm")
	p.warmed = append(p.warmed, projectDir)
}
func (p *stubProvider) Changed(context.Context, string) {}
func (p *stubProvider) SetOnSettled(func(string))       {}
func (p *stubProvider) Stop()                           {}
func (p *stubProvider) Close() error                    { return nil }

func (p *stubProvider) Wait(ctx context.Context) error {
	p.events = append(p.events, "wait")
	p.waitCalls++
	if p.waitFn != nil {
		return p.waitFn(ctx)
	}
	return nil
}

func (p *stubProvider) Busy() bool {
	p.events = append(p.events, "busy")
	if p.busyFn != nil {
		return p.busyFn()
	}
	return false
}

func (p *stubProvider) Epoch() uint64 {
	p.events = append(p.events, "epoch")
	if p.epochFn != nil {
		return p.epochFn()
	}
	return 0
}

type recordingTB struct {
	testing.TB
	deadline    time.Time
	hasDeadline bool
	fatalCalled bool
	fatalErr    error
}

func (r *recordingTB) Helper() {}

func (r *recordingTB) Deadline() (time.Time, bool) {
	return r.deadline, r.hasDeadline
}

func (r *recordingTB) Fatal(args ...any) {
	r.fatalCalled = true
	if len(args) == 1 {
		if err, ok := args[0].(error); ok {
			r.fatalErr = err
		}
	}
	runtime.Goexit()
}

func runAwaitBrief(tb *recordingTB, p repoinfo.Provider, projectDir string) (*repoinfo.Brief, error, bool) {
	var brief *repoinfo.Brief
	done := make(chan struct{})
	go func() {
		defer close(done)
		brief = AwaitBrief(tb, p, projectDir)
	}()
	<-done
	return brief, tb.fatalErr, tb.fatalCalled
}

func TestAwaitBriefPropagatesTestDeadlineAndWaitsUntilSettled(t *testing.T) {
	t.Parallel()

	wantDeadline := time.Now().Add(30 * time.Second).Truncate(time.Second)
	var seenBriefDeadline, seenWaitDeadline time.Time
	settled := false

	provider := &stubProvider{
		busyFn:  func() bool { return !settled },
		epochFn: func() uint64 { return 1 },
		briefFn: func(ctx context.Context, _ string) (*repoinfo.Brief, error) {
			d, ok := ctx.Deadline()
			if !ok {
				return nil, errors.New("missing deadline on Brief context")
			}
			seenBriefDeadline = d
			return &repoinfo.Brief{Materialized: settled}, nil
		},
		waitFn: func(ctx context.Context) error {
			d, ok := ctx.Deadline()
			if !ok {
				return errors.New("missing deadline on Wait context")
			}
			seenWaitDeadline = d
			settled = true
			return nil
		},
	}

	tb := &recordingTB{TB: t, deadline: wantDeadline, hasDeadline: true}
	brief, fatalErr, fatalCalled := runAwaitBrief(tb, provider, "/repo/alpha")
	if fatalCalled {
		t.Fatalf("AwaitBrief failed unexpectedly: %v", fatalErr)
	}
	if brief == nil || !brief.Materialized {
		t.Fatalf("AwaitBrief returned unsettled brief: %+v", brief)
	}
	if len(provider.warmed) != 1 || provider.warmed[0] != "/repo/alpha" {
		t.Fatalf("AwaitBrief warmed %v, want [/repo/alpha]", provider.warmed)
	}
	if !seenBriefDeadline.Equal(wantDeadline) {
		t.Fatalf("Brief context deadline = %v, want %v", seenBriefDeadline, wantDeadline)
	}
	if !seenWaitDeadline.Equal(wantDeadline) {
		t.Fatalf("Wait context deadline = %v, want %v", seenWaitDeadline, wantDeadline)
	}
	if provider.waitCalls != 1 {
		t.Fatalf("AwaitBrief called Wait %d times, want 1", provider.waitCalls)
	}
}

func TestAwaitBriefFailsWhenBriefReturnsError(t *testing.T) {
	t.Parallel()

	wantErr := errors.New("catalog unavailable")
	provider := &stubProvider{
		briefFn: func(context.Context, string) (*repoinfo.Brief, error) {
			return nil, wantErr
		},
	}

	tb := &recordingTB{TB: t}
	brief, fatalErr, fatalCalled := runAwaitBrief(tb, provider, "/repo/err")
	if !fatalCalled || brief != nil || !errors.Is(fatalErr, wantErr) {
		t.Fatalf("AwaitBrief fatal=%v brief=%v err=%v, want fatal wrapping %v", fatalCalled, brief, fatalErr, wantErr)
	}
	wantEvents := []string{"warm", "busy", "epoch", "brief"}
	if !slices.Equal(provider.events, wantEvents) {
		t.Fatalf("AwaitBrief callback sequence = %v, want %v", provider.events, wantEvents)
	}
	if provider.waitCalls != 0 {
		t.Fatalf("AwaitBrief called Wait %d times after Brief error, want 0", provider.waitCalls)
	}
}

func TestAwaitBriefFailsWhenIdleWithoutProgress(t *testing.T) {
	t.Parallel()

	provider := &stubProvider{
		busyFn:  func() bool { return false },
		epochFn: func() uint64 { return 7 },
		briefFn: func(context.Context, string) (*repoinfo.Brief, error) {
			return &repoinfo.Brief{Materialized: false}, nil
		},
	}

	tb := &recordingTB{TB: t}
	brief, fatalErr, fatalCalled := runAwaitBrief(tb, provider, "/repo/stalled")
	if !fatalCalled || brief != nil || !errors.Is(fatalErr, errBriefStalled) {
		t.Fatalf("AwaitBrief fatal=%v brief=%v err=%v, want fatal wrapping errBriefStalled", fatalCalled, brief, fatalErr)
	}
	wantEvents := []string{"warm", "busy", "epoch", "brief", "busy", "epoch"}
	if !slices.Equal(provider.events, wantEvents) {
		t.Fatalf("AwaitBrief callback sequence = %v, want %v", provider.events, wantEvents)
	}
	if provider.waitCalls != 0 {
		t.Fatalf("AwaitBrief called Wait %d times while idle with unchanged epoch, want 0", provider.waitCalls)
	}
}

func TestAwaitBriefFailsWhenWaitReturnsError(t *testing.T) {
	t.Parallel()

	provider := &stubProvider{
		busyFn:  func() bool { return true },
		epochFn: func() uint64 { return 2 },
		briefFn: func(context.Context, string) (*repoinfo.Brief, error) {
			return &repoinfo.Brief{Materialized: false, Refreshing: true}, nil
		},
		waitFn: func(context.Context) error {
			return context.DeadlineExceeded
		},
	}

	tb := &recordingTB{TB: t}
	brief, fatalErr, fatalCalled := runAwaitBrief(tb, provider, "/repo/timeout")
	if !fatalCalled || brief != nil || !errors.Is(fatalErr, context.DeadlineExceeded) {
		t.Fatalf("AwaitBrief fatal=%v brief=%v err=%v, want fatal wrapping context.DeadlineExceeded", fatalCalled, brief, fatalErr)
	}
	wantEvents := []string{"warm", "busy", "epoch", "brief", "wait"}
	if !slices.Equal(provider.events, wantEvents) {
		t.Fatalf("AwaitBrief callback sequence = %v, want %v", provider.events, wantEvents)
	}
	if provider.waitCalls != 1 {
		t.Fatalf("AwaitBrief called Wait %d times, want 1", provider.waitCalls)
	}
}
