package security

import (
	"log/slog"
	"net/netip"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolhost"
)

type detectionGeneration struct {
	matcher *detectionpack.Matcher
	gate    *detectionpack.GateSource
	egress  *detectionpack.EgressSource
}

// All detection consumers read one published catalog generation.
type Detections struct {
	current   atomic.Pointer[detectionGeneration]
	unread    atomic.Pointer[MatcherLoad]
	reloading sync.Mutex
	semantics *detectionpack.ActionSemanticsCatalog
}

// MatcherLoad compiles the packs in force now.
type MatcherLoad = func() (*detectionpack.Matcher, error)

// Reload publishes what load compiles. A failed load leaves the published packs
// in force, and the next check loads again before it reads them.
func (r *Detections) Reload(load MatcherLoad) error {
	r.reloading.Lock()
	defer r.reloading.Unlock()
	return r.reloadLocked(load)
}

func (r *Detections) reloadLocked(load MatcherLoad) error {
	matcher, err := load()
	if err != nil {
		r.unread.Store(&load)
		return err
	}
	r.unread.Store(nil)
	r.Publish(matcher)
	return nil
}

// generation returns the packs in force, nil while none could be read.
func (r *Detections) generation() *detectionGeneration {
	if r.unread.Load() != nil {
		r.reloading.Lock()
		if load := r.unread.Load(); load != nil {
			if err := r.reloadLocked(*load); err != nil {
				slog.Warn("detection packs could not be read", "error", err)
			}
		}
		r.reloading.Unlock()
	}
	return r.current.Load()
}

func (r *Detections) Publish(matcher *detectionpack.Matcher) {
	if matcher == nil {
		r.current.Store(nil)
		return
	}
	r.current.Store(&detectionGeneration{
		matcher: matcher,
		gate:    detectionpack.NewGateSource(matcher, r.semantics),
		egress:  detectionpack.NewEgressSource(matcher),
	})
}

func (r *Detections) GateSource() settings.DetectionSource {
	if current := r.generation(); current != nil {
		return current.gate
	}
	return nil
}

func (r *Detections) MintedCredentialSource() policyfacts.MintedCredentialSource {
	if current := r.generation(); current != nil {
		return current.gate
	}
	return nil
}

func (r *Detections) EgressSource() *detectionpack.EgressSource {
	if current := r.generation(); current != nil {
		return current.egress
	}
	return nil
}

// Load publishes the first packs. While they cannot be read, approval facts are
// incomplete and the gates ask.
func (b *Detections) Load(configDir string, contributed []detectionpack.Pack, authority *toolhost.AuthorityServices) {
	semantics, semanticsErr := detectionpack.LoadActionSemantics(configDir)
	if semanticsErr != nil {
		slog.Warn("detection action semantics unavailable", "error", semanticsErr)
	}
	if semantics != nil {
		for _, warning := range semantics.Warnings {
			slog.Warn("detection action semantics warning", "warning", warning)
		}
	}
	b.semantics = semantics
	authority.SetDetectionSource(b.GateSource)
	authority.SetEgressDetectionSource(egressDetectionAdapter{source: b.EgressSource})
	err := b.Reload(func() (*detectionpack.Matcher, error) {
		cat, err := detectionpack.LoadCatalog(detectionpack.Input{ConfigDir: configDir, Contributed: contributed})
		if err != nil {
			return nil, err
		}
		return detectionpack.NewMatcher(cat), nil
	})
	if err != nil {
		slog.Warn("detection packs unavailable", "error", err)
	}
}

// egressDetectionAdapter avoids a package cycle.
type egressDetectionAdapter struct {
	source func() *detectionpack.EgressSource
}

func (a egressDetectionAdapter) Match(observation confine.EgressDetectionObservation) (confine.EgressDetectionCitation, bool) {
	source := a.source()
	if source == nil {
		return confine.EgressDetectionCitation{Unread: true}, true
	}
	destinationIP := ""
	if addr, err := netip.ParseAddr(observation.Endpoint.Host); err == nil {
		destinationIP = addr.String()
	}
	m, ok := source.Match(detectionpack.EgressObservation{
		DestinationHostname: observation.Endpoint.Host,
		DestinationPort:     observation.Endpoint.Port,
		DestinationIP:       destinationIP,
		Transport:           string(observation.Endpoint.Transport),
		SessionID:           observation.SessionID,
		ActionID:            observation.ActionID,
		Origin:              observation.Origin,
		DecisionStage:       observation.DecisionStage,
		RequestMethod:       observation.Endpoint.RequestMethod,
		RequestPath:         observation.Endpoint.RequestPath,
	}, observation.Image, observation.CommandLine)
	if !ok {
		return confine.EgressDetectionCitation{}, false
	}
	return confine.EgressDetectionCitation{
		PackID: m.PackID, RuleID: m.RuleID, RuleTitle: m.RuleTitle, Level: m.Level,
		External: m.External, Local: m.Local, Unrecoverable: m.Unrecoverable, Tagged: m.Tagged,
		CorrelationID: m.CorrelationID,
	}, true
}

func (a egressDetectionAdapter) Escalates(match confine.EgressDetectionCitation, posture gate.Posture) bool {
	return match.Unread || detectionpack.Escalates(detectionpack.Level(match.Level), posture)
}
