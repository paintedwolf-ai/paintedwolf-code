package security

import (
	"errors"
	"log/slog"
	"net/netip"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/lycaon/lycaon/internal/confine"
	"github.com/lycaon/lycaon/internal/detectionpack"
	"github.com/lycaon/lycaon/internal/gate"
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
	catalog   *detectionpack.Catalog
	semantics *detectionpack.ActionSemanticsCatalog
	projects  projectDirs
	matchers  sync.Map
}

// projectDirs returns a project's primary folder when its detection settings
// apply, "" otherwise.
type projectDirs func(projectID string) (string, error)

// forProject returns the matchers of one project. An error says that the
// project's own choice is unknown; the sources then hold the device's packs.
func (g *detectionGeneration) forProject(projectID string) (detectionSources, error) {
	catalog := g.catalog
	var unread error
	if g.projects != nil && projectID != "" {
		var dir string
		if dir, unread = g.projects(projectID); unread == nil {
			catalog = catalog.ForProject(dir)
			unread = catalog.ProjectUnread()
		}
	}
	enabled := strings.Join(catalog.EnabledIDs(), " ")
	if sources, ok := g.matchers.Load(enabled); ok {
		return sources.(detectionSources), unread
	}
	matcher := detectionpack.NewMatcher(catalog)
	sources, _ := g.matchers.LoadOrStore(enabled, detectionSources{
		gate:   detectionpack.NewGateSource(matcher, g.semantics),
		egress: detectionpack.NewEgressSource(matcher),
	})
	return sources.(detectionSources), unread
}

var errDetectionsNotLoaded = errors.New("the detection packs on this device did not load")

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
	r.current.Store(&detectionGeneration{catalog: catalog, semantics: r.semantics, projects: r.projects})
}

// GateSource returns the rules that hold in one project. An error means
// detection did not fully report there, whether or not a source comes with it.
func (r *Detections) GateSource(projectID string) (settings.DetectionSource, error) {
	current := r.current.Load()
	if current == nil {
		return nil, errDetectionsNotLoaded
	}
	sources, err := current.forProject(projectID)
	return sources.gate, err
}

// MintedCredentialSource returns the minting rules that hold in one project.
func (r *Detections) MintedCredentialSource(projectID string) policyfacts.MintedCredentialSource {
	if current := r.current.Load(); current != nil {
		// Provenance is additive: the device's rules serve while the project's
		// choice is unknown.
		sources, _ := current.forProject(projectID)
		return sources.gate
	}
	return nil
}

// EgressSource returns the source for one project's connections. While the
// project's choice is unknown the device's rules hold; the gate has asked about
// the command that dials.
func (r *Detections) EgressSource(projectID string) *detectionpack.EgressSource {
	if current := r.current.Load(); current != nil {
		sources, _ := current.forProject(projectID)
		return sources.egress
	}
	return nil
}

// Load publishes the device's catalog. Load failures leave approval facts
// incomplete. projects says where a project's own pack settings are read.
func (b *Detections) Load(configDir string, contributed []detectionpack.Pack, projects func(projectID string) (string, error), authority *toolhost.AuthorityServices) {
	semantics, semanticsErr := detectionpack.LoadActionSemantics(configDir)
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
		CorrelationID: m.CorrelationID,
	}, true
}

func (a egressDetectionAdapter) Escalates(match confine.EgressDetectionCitation, posture gate.Posture) bool {
	return detectionpack.Escalates(detectionpack.Level(match.Level), posture)
}
