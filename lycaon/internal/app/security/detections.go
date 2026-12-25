package security

import (
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/gate"
	"github.com/lycaon/lycaon/internal/hitl"
	"github.com/lycaon/lycaon/internal/securityoverlay"
	"github.com/lycaon/lycaon/internal/session/policyfacts"
	"github.com/lycaon/lycaon/internal/settings"
	"github.com/lycaon/lycaon/internal/toolhost"
)

// detectionSources read one matcher.
type detectionSources struct {
	gate   *detectionpack.GateSource
	egress *detectionpack.EgressSource
}

// detectionGeneration is one published catalog with its matchers: one for each
// set of packs that is on for the device or a project.
type detectionGeneration struct {
	catalog              *detectionpack.Catalog
	semantics            *detectionpack.ActionSemanticsCatalog
	projects             projectDirs
	credentialStorePaths []string
	matchers             sync.Map
}

// projectDirs returns a project's primary folder when its detection settings
// apply, "" otherwise.
type projectDirs func(projectID string) (string, error)

// forProject returns the matchers of one project. While its own choice of packs
// is unknown, every pack of the device runs and its matches say why.
func (g *detectionGeneration) forProject(projectID string) detectionSources {
	catalog := g.catalog
	if g.projects != nil && projectID != "" {
		if dir, err := g.projects(projectID); err != nil {
			catalog = catalog.WithUnknownChoice("could not find the project's folder: " + err.Error())
		} else {
			catalog = catalog.ForProject(dir)
		}
	}
	enabled := strings.Join(catalog.EnabledIDs(), " ")
	if sources, ok := g.matchers.Load(enabled); ok {
		return sources.(detectionSources).withFault(catalog.Fault)
	}
	matcher := detectionpack.NewMatcher(catalog)
	sources, _ := g.matchers.LoadOrStore(enabled, detectionSources{
		gate:   detectionpack.NewGateSource(matcher, g.semantics),
		egress: detectionpack.NewEgressSource(matcher),
	})
	return sources.(detectionSources).withFault(catalog.Fault)
}

func (s detectionSources) withFault(fault *detectionpack.ProjectFault) detectionSources {
	if fault == nil {
		return s
	}
	return detectionSources{gate: s.gate.WithFault(fault), egress: s.egress.WithFault(fault)}
}

// MatchAction matches the packs that are on where the action runs.
func (g *detectionGeneration) MatchAction(action hitl.ProposedAction, posture gate.Posture) (hitl.DetectionMatch, bool) {
	return g.forProject(action.Scope.ProjectID).gate.MatchAction(action, posture)
}

// MintedCredentialRule reports the rule that identified credential issuance.
func (g *detectionGeneration) MintedCredentialRule(action hitl.ProposedAction) (hitl.DetectionMatch, bool) {
	return g.forProject(action.Scope.ProjectID).gate.MintedCredentialRule(action)
}

// All detection consumers read one published catalog generation.
type Detections struct {
	current   atomic.Pointer[detectionGeneration]
	semantics *detectionpack.ActionSemanticsCatalog
	projects  projectDirs
}

// Publish replaces the catalog every consumer reads; nil withdraws it.
func (r *Detections) Publish(catalog *detectionpack.Catalog) {
	if catalog == nil {
		r.current.Store(nil)
		return
	}
	r.current.Store(&detectionGeneration{
		catalog:              catalog,
		semantics:            r.semantics,
		projects:             r.projects,
		credentialStorePaths: detectionpack.NewMatcher(catalog).CredentialStorePaths(),
	})
}

func (r *Detections) GateSource() settings.DetectionSource {
	if current := r.current.Load(); current != nil {
		return current
	}
	return nil
}

func (r *Detections) MintedCredentialSource() policyfacts.MintedCredentialSource {
	if current := r.current.Load(); current != nil {
		return current
	}
	return nil
}

// EgressSource returns the source for one project's connections.
func (r *Detections) EgressSource(projectID string) *detectionpack.EgressSource {
	if current := r.current.Load(); current != nil {
		return current.forProject(projectID).egress
	}
	return nil
}

// Load publishes the device's catalog. Load failures leave approval facts
// incomplete. projects says where a project's own pack settings are read.
func (b *Detections) Load(configDir string, protections *securityoverlay.DeviceFiles, contributed []detectionpack.Pack, projects func(projectID string) (string, error), authority *toolhost.AuthorityServices) {
	semantics, semanticsErr := detectionpack.LoadActionSemantics(protections)
	if semanticsErr != nil {
		slog.Warn("detection action semantics unavailable", "error", semanticsErr)
	}
	if semantics != nil {
		for _, warning := range semantics.Warnings {
			slog.Warn("detection action semantics warning", "warning", warning)
		}
	}
	b.semantics, b.projects = semantics, projects
	authority.SetDetectionSource(b.GateSource)
	authority.SetEgressDetectionSource(egressDetectionAdapter{source: b.EgressSource})
	cat, err := detectionpack.LoadCatalog(detectionpack.Input{
		ConfigDir:   configDir,
		Contributed: contributed,
	})
	if err != nil {
		slog.Warn("detection packs unavailable", "error", err)
		return
	}
	b.Publish(cat)
}

// egressDetectionAdapter avoids a package cycle.
type egressDetectionAdapter struct {
	source func(projectID string) *detectionpack.EgressSource
}

func (a egressDetectionAdapter) Match(observation confine.EgressDetectionObservation) (confine.EgressDetectionCitation, bool) {
	source := a.source(observation.ProjectID)
	if source == nil {
		return confine.EgressDetectionCitation{}, false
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
		ProjectFault: m.ProjectFault, CorrelationID: m.CorrelationID,
	}, true
}

func (a egressDetectionAdapter) Escalates(match confine.EgressDetectionCitation, posture gate.Posture) bool {
	return detectionpack.Escalates(detectionpack.Level(match.Level), posture)
}
