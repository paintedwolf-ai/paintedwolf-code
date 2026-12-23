package readiness

import (
	"context"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// scriptedNetwork answers probes from its own state and finishes them late, so
// that some outlive the generation that started them.
type scriptedNetwork struct {
	t       *testing.T
	random  *rand.Rand
	leases  map[Subscription]int
	answers map[Subscription]Result
	running map[Subscription]int
	total   int
	checks  int
	gate    chan struct{}
}

func (n *scriptedNetwork) open(s Subscription) Probe { return scriptedProbe{n, s} }

type scriptedProbe struct {
	network      *scriptedNetwork
	subscription Subscription
}

func (scriptedProbe) Admit(context.Context) bool { return true }
func (scriptedProbe) Close()                     {}

func (p scriptedProbe) Check(context.Context) Result {
	n := p.network
	n.gate <- struct{}{}
	if n.leases[p.subscription] == 0 {
		n.t.Errorf("probed %+v with no subscription", p.subscription)
	}
	n.total++
	n.checks++
	if n.total > MaxConcurrentProbes {
		n.t.Errorf("%d probes at once", n.total)
	}
	delay, answer := time.Duration(n.random.IntN(400))*time.Millisecond, n.answers[p.subscription]
	<-n.gate
	time.Sleep(delay)
	n.gate <- struct{}{}
	n.total--
	<-n.gate
	return answer
}

func target(t *testing.T, raw, method string) Target {
	t.Helper()
	parsed, err := ParseTarget(raw, method)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return parsed
}

// Over generated subscriptions, releases, grant changes and answers, only a
// subscribed target is probed, equal subscriptions share one generation, and
// no generation shows an answer from before it began.
func TestProbesBelongToTheirSubscriptions(t *testing.T) {
	session := Authority{SessionID: "s1", Loopback: EveryPort()}
	narrowed := Authority{SessionID: "s1", Loopback: Ports(80, 81)}
	var subscriptions []Subscription
	for _, authority := range []Authority{session, narrowed} {
		for _, freshness := range []time.Duration{MaxInterval, time.Second} {
			subscriptions = append(subscriptions,
				Subscription{Target: target(t, "http://localhost/", "GET"), Authority: authority, Freshness: freshness},
				Subscription{Target: target(t, "http://localhost/", "HEAD"), Authority: authority, Freshness: freshness},
				Subscription{Target: target(t, "localhost:81", ""), Authority: authority, Freshness: freshness})
		}
	}
	type held struct {
		subscription Subscription
		lease        *Lease
		began        time.Time
		lost         bool
	}
	for seed := range uint64(150) {
		synctest.Test(t, func(t *testing.T) {
			random := rand.New(rand.NewPCG(seed, 33))
			network := &scriptedNetwork{
				t: t, random: rand.New(rand.NewPCG(seed, 34)), gate: make(chan struct{}, 1),
				leases: map[Subscription]int{}, answers: map[Subscription]Result{},
			}
			prober := NewProber(t.Context(), network.open, func(Authority) {})
			var leases []*held
			generationBegan := map[string]time.Time{}
			locked := func(change func()) { network.gate <- struct{}{}; change(); <-network.gate }
			for range 60 {
				subscription := subscriptions[random.IntN(len(subscriptions))]
				switch random.IntN(6) {
				case 0, 1:
					locked(func() { network.leases[subscription]++ })
					lease, err := prober.Acquire(subscription)
					if err != nil {
						t.Fatalf("acquire: %v", err)
					}
					leases = append(leases, &held{subscription: subscription, lease: lease, began: time.Now()})
					if _, known := generationBegan[lease.series.generation]; !known {
						generationBegan[lease.series.generation] = time.Now()
						if _, observed := lease.Observation(); observed {
							t.Fatalf("seed %d: a new generation already has an answer", seed)
						}
					}
				case 2:
					if len(leases) == 0 {
						continue
					}
					i := random.IntN(len(leases))
					dropped := leases[i]
					leases = append(leases[:i], leases[i+1:]...)
					dropped.lease.Release()
					dropped.lease.Release()
					synctest.Wait()
					if !dropped.lost {
						locked(func() { network.leases[dropped.subscription]-- })
					}
				case 3:
					locked(func() {
						ready := random.IntN(2) == 0
						network.answers[subscription] = Result{Verdict: Verdict(random.IntN(2)), Ready: ready, Status: 200}
					})
				case 4:
					if random.IntN(4) > 0 {
						continue
					}
					prober.Revoke(subscription.Authority)
					synctest.Wait()
					for _, lease := range leases {
						if lease.subscription.Authority == subscription.Authority {
							lease.lost = true
						}
					}
					locked(func() {
						for s := range network.leases {
							if s.Authority == subscription.Authority {
								network.leases[s] = 0
							}
						}
					})
				case 5:
					time.Sleep(time.Duration(random.IntN(3000)) * time.Millisecond)
				}
				current := map[Subscription]string{}
				for _, lease := range leases {
					select {
					case <-lease.lease.Lost():
						if !lease.lost {
							t.Fatalf("seed %d: lost a lease whose grant stands", seed)
						}
					default:
						if lease.lost {
							t.Fatalf("seed %d: kept a lease whose grant changed", seed)
						}
					}
					observation, complete := lease.lease.Observation()
					if lease.lost {
						if complete {
							t.Fatalf("seed %d: a lost generation still answers", seed)
						}
						continue
					}
					generation := lease.lease.series.generation
					if shared := current[lease.subscription]; shared != "" && shared != generation {
						t.Fatalf("seed %d: equal subscriptions probe twice", seed)
					}
					current[lease.subscription] = generation
					if complete && (observation.Generation != generation || observation.ObservedAt.Before(generationBegan[generation])) {
						t.Fatalf("seed %d: generation %s shows %+v", seed, generation, observation)
					}
				}
				for _, authority := range []Authority{session, narrowed} {
					for _, observation := range prober.Observations(authority) {
						visible := false
						for subscription, generation := range current {
							visible = visible || subscription.Authority == authority && generation == observation.Generation
						}
						if !visible {
							t.Fatalf("seed %d: %+v outlived its generation", seed, observation)
						}
					}
				}
			}
			prober.Close()
			synctest.Wait()
			checks := network.checks
			time.Sleep(time.Minute)
			if network.checks != checks {
				t.Fatalf("seed %d: probed after closing", seed)
			}
		})
	}
}

// A subscribed target is observed again within its freshness bound however
// long its answer stays the same, and an unknown answer keeps the last one
// without calling it complete.
func TestProbeCadenceStaysWithinFreshness(t *testing.T) {
	for _, freshness := range []time.Duration{MinInterval, time.Second, MaxInterval} {
		synctest.Test(t, func(t *testing.T) {
			var (
				mu sync.Mutex
				at []time.Time
			)
			answer := Result{Verdict: Observed, Ready: true, Status: 200}
			prober := NewProber(t.Context(), func(Subscription) Probe {
				return checkFunc(func() Result {
					mu.Lock()
					defer mu.Unlock()
					at = append(at, time.Now())
					return answer
				})
			}, func(Authority) {})
			defer prober.Close()
			lease, err := prober.Acquire(Subscription{
				Target: target(t, "http://localhost/", ""), Authority: Authority{SessionID: "s1", Loopback: Ports(80)}, Freshness: freshness,
			})
			if err != nil {
				t.Fatalf("acquire: %v", err)
			}
			time.Sleep(20 * time.Second)
			synctest.Wait()
			mu.Lock()
			probed := slices.Clone(at)
			mu.Unlock()
			for i := 1; i < len(probed); i++ {
				if gap := probed[i].Sub(probed[i-1]); gap < MinInterval || gap > freshness {
					t.Fatalf("freshness %s: probes %s apart", freshness, gap)
				}
			}
			if len(probed) < int(20*time.Second/freshness) {
				t.Fatalf("freshness %s: %d probes in 20 s", freshness, len(probed))
			}
			before, complete := lease.Observation()
			if !complete || !before.Ready {
				t.Fatalf("observation = %+v, %v", before, complete)
			}
			mu.Lock()
			answer = Result{Verdict: Unknown}
			mu.Unlock()
			time.Sleep(5 * time.Second)
			synctest.Wait()
			after, complete := lease.Observation()
			if complete || after.ObservedAt.After(before.ObservedAt.Add(freshness)) || !after.Ready {
				t.Fatalf("after unknown answers: %+v, %v", after, complete)
			}
		})
	}
}

type checkFunc func() Result

func (checkFunc) Admit(context.Context) bool     { return true }
func (checkFunc) Close()                         {}
func (f checkFunc) Check(context.Context) Result { return f() }

// Every spelling of one endpoint is one target, and no spelling shows its
// credentials.
func TestTargetsNormalizeToOneEndpoint(t *testing.T) {
	groups := [][]string{
		{"http://localhost", "HTTP://LocalHost:80/", "http://localhost:80/#part"},
		{"https://example.com/a?b=1", "https://EXAMPLE.com:443/a?b=1#x"},
		{"http://[::1]:8080/", "http://[0:0:0:0:0:0:0:1]:8080"},
		{"localhost:81", "LOCALHOST:81"},
		{"[::1]:81", "[0:0::1]:81"},
	}
	seen := map[Target]int{}
	for i, group := range groups {
		for _, raw := range group {
			parsed := target(t, raw, "")
			if other, known := seen[parsed]; known && other != i {
				t.Fatalf("%q is the same target as group %d", raw, other)
			}
			seen[parsed] = i
		}
	}
	if len(seen) != len(groups) {
		t.Fatalf("%d targets from %d endpoints", len(seen), len(groups))
	}
	secret := target(t, "http://localhost/?api_key=not-shown", "")
	if shown := secret.Screened(); shown == secret.address {
		t.Fatalf("screened target keeps its credential: %s", shown)
	}
	for _, refused := range [][2]string{
		{"localhost", ""}, {"localhost:0", ""}, {"localhost:70000", ""}, {":80", ""}, {"localhost:80", "GET"},
		{"http://localhost", "POST"}, {"ftp://localhost", ""}, {"http://user:pass@localhost", ""}, {"http://localhost:0", ""},
	} {
		if parsed, err := ParseTarget(refused[0], refused[1]); err == nil {
			t.Fatalf("%v parsed as %+v", refused, parsed)
		}
	}
}

func TestUngrantedPortIsRefusedBeforeAnyProbe(t *testing.T) {
	prober := NewProber(t.Context(), func(s Subscription) Probe {
		t.Errorf("opened a probe for %+v", s)
		return checkFunc(func() Result { return Result{} })
	}, func(Authority) {})
	defer prober.Close()
	for _, raw := range []string{"http://localhost:82/", "http://127.0.0.1:82/", "http://[::1]:82/", "localhost:82", "example.com:82"} {
		for _, grant := range []Grant{{}, Ports(), Ports(80, 820, 8)} {
			_, err := prober.Acquire(Subscription{Target: target(t, raw, ""), Authority: Authority{SessionID: "s1", Loopback: grant}})
			if fmt.Sprint(err) != ErrNotPermitted.Error() {
				t.Fatalf("%s under %+v: %v", raw, grant, err)
			}
		}
	}
}
