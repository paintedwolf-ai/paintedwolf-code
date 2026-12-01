package openaicompat

import (
	"context"
	"crypto/sha256"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/llm/discovery"
	"github.com/lycaon/lycaon/internal/llm/modelinfo"
	"github.com/lycaon/lycaon/internal/llm/providerprofile"
	"github.com/lycaon/lycaon/internal/llm/providerwire"
)

const localContextProbeTimeout = 3 * time.Second

type servingContextFact struct {
	ContextLength int
	Source        string
	Probed        bool
	Overflow      bool
}

type servingContextState struct {
	mu         sync.Mutex
	identity   string
	byModel    map[string]servingContextFact
	flights    map[string]*contextFlight
	retryAfter map[string]time.Time
}

func newServingContextState() *servingContextState {
	return &servingContextState{
		byModel: make(map[string]servingContextFact),
	}
}

func stampDeclaredContextSource(models []modelinfo.Entry) []modelinfo.Entry {
	if len(models) == 0 {
		return nil
	}
	out := modelinfo.CloneEntries(models)
	for i := range out {
		if out[i].ContextLength > 0 && out[i].ContextLengthSource == "" {
			out[i].ContextLengthSource = "config"
		}
	}
	return out
}

func (p *Provider) endpointIdentity() string {
	if p == nil {
		return ""
	}
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.TrimRight(strings.TrimSpace(p.baseURL), "/")+"\x00"+p.apiKey)))
}

func (p *Provider) ensureContextStateLocked() *servingContextState {
	if p.contextState == nil {
		p.contextState = newServingContextState()
	}
	id := p.endpointIdentity()
	if p.contextState.identity != id {
		p.contextState.identity = id
		for _, f := range p.contextState.flights {
			f.cancel()
		}
		p.contextState.flights = make(map[string]*contextFlight)
		p.contextState.retryAfter = make(map[string]time.Time)
		p.contextState.byModel = make(map[string]servingContextFact)
	}
	return p.contextState
}

// WithEndpoint updates the provider's base URL and API key, refreshing any
// cached serving context window when the endpoint identity changes.
func (p *Provider) WithEndpoint(baseURL, apiKey string) *Provider {
	if p.contextState != nil {
		p.contextState.mu.Lock()
		defer p.contextState.mu.Unlock()
	}
	p.baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	p.apiKey = apiKey
	if p.contextState != nil {
		p.ensureContextStateLocked()
	}
	return p
}

// ModelEntry returns the catalog model entry enriched with any discovered or
// overflow-reported serving context window. A declared context_length wins over
// discovery, while a smaller overflow-reported window caps the live entry.
func (p *Provider) ModelEntry(model string) (modelinfo.Entry, bool) {
	model = strings.TrimSpace(model)
	entry, ok := p.Catalog.ModelEntry(model)
	if ok && entry.ContextLength > 0 && entry.ContextLengthSource == "" {
		entry.ContextLengthSource = "config"
	}
	fact, hasFact := p.lookupContextFact(model)
	if ok && entry.ContextLength > 0 {
		if hasFact && fact.Overflow && fact.ContextLength > 0 && fact.ContextLength < entry.ContextLength {
			entry.ContextLength = fact.ContextLength
			entry.ContextLengthSource = fact.Source
		}
		return entry, true
	}
	if hasFact && fact.ContextLength > 0 {
		if !ok {
			entry = modelinfo.Entry{ID: model}
		}
		entry.ContextLength = fact.ContextLength
		entry.ContextLengthSource = fact.Source
		return entry, true
	}
	return entry, ok
}

func (p *Provider) lookupContextFact(model string) (servingContextFact, bool) {
	if p == nil || p.contextState == nil {
		return servingContextFact{}, false
	}
	model = strings.TrimSpace(model)
	p.contextState.mu.Lock()
	defer p.contextState.mu.Unlock()
	st := p.ensureContextStateLocked()
	if model != "" {
		if fact, ok := st.byModel[model]; ok {
			return fact, true
		}
	}
	if fact, ok := st.byModel["*"]; ok {
		return fact, true
	}
	return servingContextFact{}, false
}

// RecordContextWindow records an observed serving context window (such as from
// a structured context-overflow 400 error) for model on the current endpoint.
func (p *Provider) RecordContextWindow(model string, window int, source string, overflow bool) {
	if p == nil || window <= 0 {
		return
	}
	if p.contextState == nil {
		p.contextState = newServingContextState()
	}
	model = strings.TrimSpace(model)
	if model == "" {
		return
	}
	if source == "" {
		source = "provider-overflow"
	}
	p.contextState.mu.Lock()
	defer p.contextState.mu.Unlock()
	st := p.ensureContextStateLocked()
	fact := servingContextFact{
		ContextLength: window,
		Source:        source,
		Probed:        true,
		Overflow:      overflow,
	}
	st.byModel[model] = fact
}

// ContextLimit returns the declared, recorded, or probed serving context window
// for model. A declared context_length on the model entry wins over discovery.
func (p *Provider) ContextLimit(ctx context.Context, model string) int {
	if p == nil {
		return 0
	}
	model = strings.TrimSpace(model)
	if entry, ok := p.ModelEntry(model); ok && entry.ContextLength > 0 {
		return entry.ContextLength
	}
	if fact, ok := p.lookupContextFact(model); ok && fact.Probed {
		return fact.ContextLength
	}
	return p.discoverContextLimit(ctx, model)
}

type contextFlight struct {
	done    chan struct{}
	cancel  context.CancelFunc
	waiters int
	window  int
}

func (p *Provider) discoverContextLimit(ctx context.Context, model string) int {
	if ctx.Err() != nil || p.contextState == nil {
		return 0
	}
	st := p.contextState
	st.mu.Lock()
	p.ensureContextStateLocked()
	if fact := st.byModel[model]; fact.Probed {
		st.mu.Unlock()
		return fact.ContextLength
	}
	if time.Now().Before(st.retryAfter[model]) {
		st.mu.Unlock()
		return 0
	}
	flight := st.flights[model]
	if flight == nil {
		// Freeze endpoint and credential for this revision before issuing the probe.
		snapshot := *p
		work, cancel := context.WithCancel(context.WithoutCancel(ctx))
		flight = &contextFlight{done: make(chan struct{}), cancel: cancel}
		st.flights[model] = flight
		go snapshot.finishContextDiscovery(work, st, model, flight)
	}
	flight.waiters++
	st.mu.Unlock()
	select {
	case <-ctx.Done():
		st.mu.Lock()
		flight.waiters--
		if flight.waiters == 0 && st.flights[model] == flight {
			delete(st.flights, model)
			flight.cancel()
		}
		st.mu.Unlock()
		return 0
	case <-flight.done:
		if ctx.Err() != nil {
			return 0
		}
		return flight.window
	}
}

func (p *Provider) finishContextDiscovery(ctx context.Context, st *servingContextState, model string, f *contextFlight) {
	defer f.cancel()
	window, source, entries := p.fetchServingContext(ctx, model)
	st.mu.Lock()
	defer st.mu.Unlock()
	defer close(f.done)
	if st.flights[model] != f {
		return
	}
	delete(st.flights, model)
	if ctx.Err() != nil {
		return
	}
	for _, d := range entries {
		if d.ID != "" && d.ContextLength > 0 && !st.byModel[d.ID].Overflow {
			st.byModel[d.ID] = servingContextFact{ContextLength: d.ContextLength, Source: d.ContextLengthSource, Probed: true}
		}
	}
	if observed := st.byModel[model]; observed.Overflow {
		f.window = observed.ContextLength
		return
	}
	if window <= 0 {
		st.retryAfter[model] = time.Now().Add(5 * time.Second)
		return
	}
	fact := servingContextFact{ContextLength: window, Source: source, Probed: true}
	st.byModel[model] = fact
	if source == discovery.LlamaCppSource && !st.byModel["*"].Overflow {
		st.byModel["*"] = fact
	}
	f.window = window
}

// ContextLength implements llm.ContextLengthLookup for direct provider queries.
func (p *Provider) ContextLength(_, model string) int {
	if p == nil {
		return 0
	}
	if entry, ok := p.ModelEntry(model); ok {
		return entry.ContextLength
	}
	return 0
}

// IsLocalProvider reports whether this provider is configured for local inference.
func (p *Provider) IsLocalProvider(_ string) bool {
	return p != nil && p.profile.Local
}

func (p *Provider) fetchServingContext(ctx context.Context, model string) (int, string, []modelinfo.Entry) {
	if p == nil || strings.TrimSpace(p.baseURL) == "" {
		return 0, "", nil
	}
	probeCtx, cancel := providerwire.ProbeContext(ctx, localContextProbeTimeout)
	defer cancel()

	var (
		discovered []modelinfo.Entry
		err        error
	)
	switch p.profile.Discovery {
	case providerprofile.DiscoveryLMStudio:
		discovered, err = discovery.LMStudioModels(probeCtx, p.baseURL, p.apiKey, p.streamClient)
	case providerprofile.DiscoveryOMLX:
		discovered, err = discovery.OMLXModels(probeCtx, p.baseURL, p.apiKey, p.streamClient)
	case providerprofile.DiscoveryLiteLLM:
		discovered, err = discovery.LiteLLMModels(probeCtx, p.baseURL, p.apiKey, p.streamClient)
	case providerprofile.DiscoveryConfigured, "":
		prof := p.profile.DiscoveryProfile
		prof.ProbeProps = true
		discovered, err = discovery.FromProfile(probeCtx, p.baseURL, p.apiKey, p.streamClient, prof)
	default:
		return 0, "", nil
	}
	if err == nil && len(discovered) > 0 {
		for _, d := range discovered {
			if d.ContextLength > 0 && (model == "" || d.ID == "*" || modelinfo.EquivalentID("", d.ID, model)) {
				return d.ContextLength, d.ContextLengthSource, discovered
			}
		}
	}
	if nCtx := discovery.ProbeLlamaCppProps(probeCtx, p.baseURL, p.apiKey, p.streamClient); nCtx > 0 {
		return nCtx, discovery.LlamaCppSource, discovered
	}
	return 0, "", nil
}
