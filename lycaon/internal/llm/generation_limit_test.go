package llm

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/llm/modelcall"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"testing"
	"time"
)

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
	if err != nil {
		t.Fatal(err)
	}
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
		if err != nil {
			t.Fatal(err)
		}
		defer release()
	}
	occupied(g)
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	budget := s.RequestBudget(ctx, g.ID(), modelcall.CompletionRequest{})
	if budget.Err != nil || budget.Input != 17 {
		t.Fatalf("metadata fit behind full gateway: %+v", budget)
	}
}
