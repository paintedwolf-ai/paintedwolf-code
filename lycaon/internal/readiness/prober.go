package readiness

import (
	"cmp"
	"context"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	MinInterval         = 250 * time.Millisecond
	MaxInterval         = 2 * time.Second
	MaxConcurrentProbes = 4
)

var (
	// ErrNotPermitted refuses a target the subscription's authority does not cover.
	ErrNotPermitted = errors.New("target is not permitted")
	ErrClosed       = errors.New("readiness prober closed")
)

// Verdict is what one probe established.
type Verdict int

const (
	// Unknown is a probe that could not tell, as when a name does not resolve,
	// a descriptor limit is reached or time runs out.
	Unknown Verdict = iota
	// Observed is a definite answer, whether ready or not.
	Observed
	// Denied is a probe its authority no longer covers.
	Denied
)

// Result is one probe's answer. Status is zero without an HTTP response.
type Result struct {
	Verdict Verdict
	Ready   bool
	Status  int
}

// Probe makes one series' observations.
type Probe interface {
	// Admit waits for any network decision the probe needs. It takes no probe slot.
	Admit(ctx context.Context) bool
	Check(ctx context.Context) Result
	Close()
}

// Observation is the last answer of one probe generation.
type Observation struct {
	Target     string
	Protocol   Protocol
	Method     string
	Generation string
	Ready      bool
	Status     int
	ObservedAt time.Time
}

// Prober runs one probe series for each distinct subscription, from its first
// lease to its last.
type Prober struct {
	open    func(Subscription) Probe
	changed func(Authority)
	slots   chan struct{}
	ctx     context.Context
	stop    context.CancelFunc
	running sync.WaitGroup

	mu     sync.Mutex
	series map[Subscription]*series
	closed bool
}

type series struct {
	subscription Subscription
	generation   string
	leases       int
	cancel       context.CancelFunc
	// lost is closed when the authority stops covering the target.
	lost     chan struct{}
	observed *Observation
	// complete is false while the last probe could not tell.
	complete bool
}

// NewProber runs probes made by open. changed is called after each completed
// probe and each lost authority, and must not block.
func NewProber(ctx context.Context, open func(Subscription) Probe, changed func(Authority)) *Prober {
	ctx, stop := context.WithCancel(ctx)
	return &Prober{
		open: open, changed: changed, ctx: ctx, stop: stop,
		slots: make(chan struct{}, MaxConcurrentProbes), series: map[Subscription]*series{},
	}
}

// Lease keeps a subscription's probes running until Release.
type Lease struct {
	prober  *Prober
	series  *series
	release sync.Once
}

// Acquire starts probing for an admitted subscription, or joins the series an
// identical one started.
func (p *Prober) Acquire(subscription Subscription) (*Lease, error) {
	target := subscription.Target
	if (target.protocol == ProtocolTCP || target.loopback()) && !subscription.Authority.Loopback.Covers(target.port) {
		return nil, ErrNotPermitted
	}
	if subscription.Freshness <= 0 || subscription.Freshness > MaxInterval {
		subscription.Freshness = MaxInterval
	}
	subscription.Freshness = max(subscription.Freshness, MinInterval)
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return nil, ErrClosed
	}
	s := p.series[subscription]
	if s == nil {
		ctx, cancel := context.WithCancel(p.ctx)
		s = &series{subscription: subscription, generation: uuid.NewString(), cancel: cancel, lost: make(chan struct{})}
		p.series[subscription] = s
		p.running.Go(func() { p.run(ctx, s) })
	}
	s.leases++
	return &Lease{prober: p, series: s}, nil
}

// Release ends the probe generation with its last lease.
func (l *Lease) Release() {
	l.release.Do(func() {
		l.prober.mu.Lock()
		defer l.prober.mu.Unlock()
		l.series.leases--
		if l.series.leases == 0 {
			l.prober.endLocked(l.series)
		}
	})
}

// Lost is closed when the subscription's authority stops covering its target.
func (l *Lease) Lost() <-chan struct{} { return l.series.lost }

// Observation returns the generation's last answer, and false until its first
// probe finishes and whenever the latest probe could not tell.
func (l *Lease) Observation() (Observation, bool) {
	l.prober.mu.Lock()
	defer l.prober.mu.Unlock()
	if l.series.observed == nil {
		return Observation{}, false
	}
	return *l.series.observed, l.series.complete && l.prober.currentLocked(l.series)
}

// Observations returns the current generations' last answers under exactly this
// authority.
func (p *Prober) Observations(authority Authority) []Observation {
	p.mu.Lock()
	defer p.mu.Unlock()
	var all []Observation
	for subscription, s := range p.series {
		if subscription.Authority == authority && s.observed != nil {
			all = append(all, *s.observed)
		}
	}
	slices.SortFunc(all, func(a, b Observation) int {
		return cmp.Or(cmp.Compare(a.Target, b.Target), cmp.Compare(a.Method, b.Method), cmp.Compare(a.Generation, b.Generation))
	})
	return all
}

// Revoke ends every generation under an authority whose grant changed.
func (p *Prober) Revoke(authority Authority) {
	p.mu.Lock()
	ended := false
	for subscription, s := range p.series {
		if subscription.Authority == authority {
			p.loseLocked(s)
			ended = true
		}
	}
	p.mu.Unlock()
	if ended {
		p.changed(authority)
	}
}

// Close stops every probe and waits for them.
func (p *Prober) Close() {
	p.mu.Lock()
	p.closed = true
	clear(p.series)
	p.mu.Unlock()
	p.stop()
	p.running.Wait()
}

func (p *Prober) currentLocked(s *series) bool { return p.series[s.subscription] == s }

func (p *Prober) endLocked(s *series) {
	s.cancel()
	if p.currentLocked(s) {
		delete(p.series, s.subscription)
	}
}

func (p *Prober) loseLocked(s *series) {
	p.endLocked(s)
	close(s.lost)
}

func (p *Prober) run(ctx context.Context, s *series) {
	probe := p.open(s.subscription)
	defer probe.Close()
	interval := MinInterval
	for {
		admitted := probe.Admit(ctx)
		if ctx.Err() != nil {
			return
		}
		result := Result{Verdict: Denied}
		if admitted {
			select {
			case p.slots <- struct{}{}:
			case <-ctx.Done():
				return
			}
			if ctx.Err() != nil {
				<-p.slots
				return
			}
			result = probe.Check(ctx)
			<-p.slots
		}
		moved, live := p.record(s, result)
		if !live {
			return
		}
		p.changed(s.subscription.Authority)
		if result.Verdict == Denied {
			return
		}
		if moved {
			interval = MinInterval
		}
		timer := time.NewTimer(interval)
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return
		}
		interval = min(2*interval, s.subscription.Freshness)
	}
}

// record keeps a result only while its generation is current. moved reports a
// readiness that changed.
func (p *Prober) record(s *series, result Result) (moved, live bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.currentLocked(s) {
		return false, false
	}
	switch result.Verdict {
	case Denied:
		p.loseLocked(s)
	case Unknown:
		s.complete = false
	case Observed:
		moved = s.observed == nil || s.observed.Ready != result.Ready
		target := s.subscription.Target
		s.complete = true
		s.observed = &Observation{
			Target: target.Screened(), Protocol: target.protocol, Method: target.method, Generation: s.generation,
			Ready: result.Ready, Status: result.Status, ObservedAt: time.Now().UTC(),
		}
	}
	return moved, true
}
