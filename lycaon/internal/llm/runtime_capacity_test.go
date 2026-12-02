package llm

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"testing/synctest"
	"time"

	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providers/nativegen"
	"github.com/lycaon/lycaon/internal/testutil"
)

func TestRegistryAliasesPreemptSharedBackgroundCapacity(t *testing.T) {
	for _, debug := range []string{"", "1"} {
		t.Run("debug="+debug, func(t *testing.T) {
			t.Setenv("LYCAON_LLM_DEBUG", debug)
			checkRegistryAliasCapacity(t)
		})
	}
}

func checkRegistryAliasCapacity(t *testing.T) {
	t.Helper()
	runtime := nativegen.NewRuntime(nativegen.RuntimeConfig{})
	defer runtime.Close()
	registry := &Registry{}
	for _, id := range []string{"coordinator", "utility"} {
		testutil.FailErr(t, "register alias", registry.Register(nativegen.New(id, nativegen.Options{Runtime: runtime})))
	}
	foreground, err := registry.Get("coordinator")
	testutil.FailErr(t, "resolve coordinator", err)
	background, err := registry.Get("utility")
	testutil.FailErr(t, "resolve utility", err)
	if modelcall.CapacityKey(foreground) != modelcall.CapacityKey(background) {
		t.Fatal("registry decorators lost shared runtime identity")
	}
	plane := NewUtilityPlane()
	ctx, release, err := plane.lanes.acquire(t.Context(), modelcall.CapacityKey(background), true, UtilityClassBackground)
	testutil.FailErr(t, "start background work", err)
	defer release()
	foregroundRelease, err := plane.acquireForeground(t.Context(), foreground)
	testutil.FailErr(t, "admit foreground", err)
	defer foregroundRelease()
	if ctx.Err() == nil {
		t.Fatal("foreground alias did not cancel background work")
	}
	release()
	plane.lanes.mu.Lock()
	defer plane.lanes.mu.Unlock()
	if len(plane.lanes.lanes) != 1 {
		t.Fatal("aliases created separate lanes")
	}
}

func TestForegroundCancelsTitleAcrossAliases(t *testing.T) {
	for _, stream := range []bool{false, true} {
		t.Run(fmt.Sprintf("stream=%v", stream), func(t *testing.T) {
			// Keep guidance catalog resolution on a private config root: a
			// render inside the synctest bubble must never contend on the
			// shared cross-process extension lock, whose real-clock retry
			// deadline collapses on the bubble's fake clock.
			t.Setenv("LYCAON_CONFIG_DIR", t.TempDir())
			synctest.Test(t, func(t *testing.T) {
				group := modelcall.NewCapacityGroup()
				provider := &cancelableCapacityProvider{group: group, started: make(chan struct{}), id: "lite"}
				foreground := &cancelableCapacityProvider{group: group, id: "coordinator"}
				sum := newTestRegistrySummarizer(t, provider)
				sum.Plane = NewUtilityPlane()
				sum.Class = UtilityClassGift
				decorated, err := sum.Registry.Get("lite")
				testutil.FailErr(t, "get decorated lite provider", err)
				done := make(chan error, 1)
				go func() {
					var err error
					if stream {
						_, err = sum.SummarizeStreamOnce(t.Context(), "system", "user", 32, nil)
					} else {
						_, err = sum.completeUtility(t.Context(), decorated, "model", modelcall.CompletionRequest{})
					}
					done <- err
				}()
				select {
				case <-provider.started:
				case err := <-done:
					t.Fatalf("title summarizer returned before starting the provider: %v", err)
				}
				release, err := sum.Plane.acquireForeground(t.Context(), foreground)
				testutil.FailErr(t, "admit foreground during title", err)
				defer release()
				if err := <-done; !errors.Is(err, context.Canceled) {
					t.Fatalf("title cancellation = %v", err)
				}
				if sum.Plane.Snapshot().State != SlotReady {
					t.Fatal("preempted title marked the local runtime unavailable")
				}
			})
		})
	}
}

type cancelableCapacityProvider struct {
	modelcall.Provider
	group   *modelcall.CapacityGroup
	id      string
	started chan struct{}
}

func (p *cancelableCapacityProvider) ID() string                              { return p.id }
func (p *cancelableCapacityProvider) CapacityGroup() *modelcall.CapacityGroup { return p.group }
func (p *cancelableCapacityProvider) Profile() providerprofile.Profile {
	return providerprofile.Profile{UtilitySingleFlight: true}
}
func (p *cancelableCapacityProvider) Models() []modelcall.ModelInfo { return nil }
func (p *cancelableCapacityProvider) Complete(ctx context.Context, _ modelcall.CompletionRequest) (*modelcall.Completion, error) {
	close(p.started)
	<-ctx.Done()
	return nil, ctx.Err()
}

func (p *cancelableCapacityProvider) Stream(ctx context.Context, _ modelcall.CompletionRequest) (<-chan modelcall.StreamChunk, error) {
	close(p.started)
	chunks := make(chan modelcall.StreamChunk, 1)
	go func() {
		defer close(chunks)
		<-ctx.Done()
		chunks <- modelcall.StreamChunk{Err: ctx.Err()}
	}()
	return chunks, nil
}

type fitGateway struct {
	cancelableCapacityProvider
	profile providerprofile.Profile
}

func (p *fitGateway) Profile() providerprofile.Profile { return p.profile }
func (p *fitGateway) RequestBudget(context.Context, modelcall.CompletionRequest) modelcall.RequestBudget {
	return modelcall.RequestBudget{Input: 17}
}
func TestGenerationLaneCeilingAndFit(t *testing.T) {
	group := modelcall.NewCapacityGroup()
	gateway := &fitGateway{cancelableCapacityProvider: cancelableCapacityProvider{id: "gateway"}, profile: providerprofile.Litellm()}
	core := &fitGateway{cancelableCapacityProvider: cancelableCapacityProvider{id: "native", group: group}, profile: providerprofile.Profile{Discovery: providerprofile.DiscoveryNativeGeneration, UtilitySingleFlight: true}}
	alias := &fitGateway{cancelableCapacityProvider: cancelableCapacityProvider{id: "alias", group: group}, profile: providerprofile.Litellm()}
	n := 8
	r := &Registry{}
	r.snapshot.Store(newProviderRegistrySnapshot(providerRegistrySnapshotInput{Providers: map[string]modelcall.Provider{"gateway": gateway, "native": core, "alias": alias}, Entries: map[string]CatalogEntry{"alias": {MaxConcurrentRequests: &n}}}))
	plane := NewUtilityPlane()
	s := &Service{Registry: r, Utility: plane}
	a, _ := r.Get("alias")
	c, _ := r.Get("native")
	g, _ := r.Get("gateway")
	hold, err := plane.acquireForeground(t.Context(), a)
	testutil.FailErr(t, "plane.acquireForeground failed", err)
	defer hold()
	occupied := func(p modelcall.Provider) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		defer cancel()
		release, err := plane.acquireForeground(ctx, p)
		if release != nil {
			release()
		}
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("%s exceeded group limit: %v", p.ID(), err)
		}
	}
	occupied(c)
	for range 3 {
		release, err := plane.acquireForeground(t.Context(), g)
		testutil.FailErr(t, "plane.acquireForeground failed", err)
		t.Cleanup(release)
	}
	occupied(g)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	budget := s.RequestBudget(ctx, g.ID(), modelcall.CompletionRequest{})
	if budget.Err != nil || budget.Input != 17 {
		t.Fatalf("metadata fit behind full gateway: %+v", budget)
	}
}
