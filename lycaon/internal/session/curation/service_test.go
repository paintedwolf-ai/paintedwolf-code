package curation

import (
	"context"
	"errors"
	"sync"
	"testing"

	"github.com/lycaon/lycaon/internal/testutil"
	wire "github.com/lycaon/lycaon/pkg/api"
)

type openAdmission struct{}

func (openAdmission) WithSessionTreeAdmission(_ context.Context, _ string, fn func() error) error {
	return fn()
}

type noWarming struct{}

func (noWarming) DeclaredURLs(context.Context, string, string, string, string) {}

// stubbornNaming ignores its context.
type stubbornNaming struct{ entered, release chan struct{} }

func (n stubbornNaming) SessionFromPrompt(context.Context, *wire.Session, string) {
	n.entered <- struct{}{}
	<-n.release
}
func (stubbornNaming) ProjectFromPrompt(context.Context, *wire.Session, string) {}

func TestStopLeavesTheJoiningToWait(t *testing.T) {
	naming := stubbornNaming{entered: make(chan struct{}, 1), release: make(chan struct{})}
	service := New(nil, nil, openAdmission{}, naming, noWarming{})
	service.Kick(t.Context(), &wire.Session{ID: "root"}, "Name this chat")
	testutil.Receive(t, "the chat is being named", naming.entered)
	service.Stop()
	over, end := context.WithCancel(t.Context())
	end()
	if err := service.Wait(over); !errors.Is(err, context.Canceled) {
		t.Errorf("wait = %v, want its time's end while the naming runs", err)
	}
	close(naming.release)
	testutil.FailErr(t, "wait for the naming", service.Wait(t.Context()))
}

func TestPromptCurationConcurrentAdmissionAndDrain(t *testing.T) {
	m := &promptCurations{}
	var workers sync.WaitGroup
	for range 8 {
		workers.Go(func() {
			for range 250 {
				work := m.Register("root", func() {})
				go m.Finish("root", work)
				m.Wait(t.Context())
			}
		})
	}
	workers.Wait()
	m.Wait(t.Context())
	m.mu.Lock()
	defer m.mu.Unlock()
	if len(m.bySession) != 0 {
		t.Fatal("completed curation remains registered")
	}
}

func TestPromptCurationDrainIncludesEveryRegisteredSession(t *testing.T) {
	m := &promptCurations{}
	first := m.Register("first", func() {})
	second := m.Register("second", func() {})
	m.Finish("first", first)
	select {
	case <-m.idle:
		t.Fatal("drain completed while another session still had work")
	default:
	}
	m.Finish("second", second)
	m.Wait(t.Context())
	select {
	case <-first.done:
	default:
		t.Fatal("first session completion was lost")
	}
	select {
	case <-second.done:
	default:
		t.Fatal("second session completion was lost")
	}
}

func TestPromptCurationDrainHonorsShutdownCancellation(t *testing.T) {
	m := &promptCurations{}
	work := m.Register("root", func() {})
	defer m.Finish("root", work)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := m.Wait(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("wait = %v, want its time's end while curation runs", err)
	}
	select {
	case <-work.done:
		t.Fatal("canceling the drain completed unfinished curation")
	default:
	}
}
