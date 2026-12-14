package oar

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/oarcopy"
	"github.com/lycaon/lycaon/internal/oarcore"
)

// SessionRoleFactName is the declared OAR public name for the session role fact.
const SessionRoleFactName = oarcopy.HostFactNamespace + ".session_role"

// SessionRoleSourceSymbol is the compiled producer symbol bound to paintedwolf.session_role.
const SessionRoleSourceSymbol = "github.com/lycaon/lycaon/internal/oar.ObserveSessionRole"

// Session roles published as the paintedwolf.session_role fact. A session with a
// parent session is a worker leg; every other identified session is a coordinator.
const (
	SessionRoleCoordinator = "coordinator"
	SessionRoleWorker      = "worker"
)

var allSessionRoles = []string{
	SessionRoleCoordinator,
	SessionRoleWorker,
}

// SessionRoleFactKey is the typed scalar key for paintedwolf.session_role.
var SessionRoleFactKey = NewFactKey[string](SessionRoleFactName, oarcore.TypeString)

// AllSessionRoles returns a fresh copy of the closed session-role vocabulary.
func AllSessionRoles() []string {
	return append([]string(nil), allSessionRoles...)
}

// IsValidSessionRole reports whether role belongs to the declared session-role vocabulary.
func IsValidSessionRole(role string) bool {
	return slices.Contains(allSessionRoles, role)
}

// SessionRoleFor is the role of an identified session, decided by its parent
// link alone.
func SessionRoleFor(workerLeg bool) string {
	if workerLeg {
		return SessionRoleWorker
	}
	return SessionRoleCoordinator
}

// SessionRoleBindingRegistration returns the single typed OAR binding for
// paintedwolf.session_role when env declares it.
func SessionRoleBindingRegistration(env *oarcore.Environment) (BindingRegistration, bool) {
	if env == nil {
		return BindingRegistration{}, false
	}
	if _, ok := env.Facts[SessionRoleFactName]; !ok {
		return BindingRegistration{}, false
	}
	return ScalarBinding(
		SessionRoleFactKey,
		FactSource{
			Symbol:      SessionRoleSourceSymbol,
			Kind:        SourceTypedEvent,
			Description: "session role derived from session identity and parent link",
		},
		FactApplicability{AllApplicableAnchors: true},
		CaptureOccurrence,
		AbsenceZeroDefault,
		AuthorityEngine,
	), true
}

// SessionRoleBindingRegistrations returns the session-role OAR binding
// registrations for assembly into HostBindings and downstream OAR assemblies.
func SessionRoleBindingRegistrations(env *oarcore.Environment) []BindingRegistration {
	reg, ok := SessionRoleBindingRegistration(env)
	if !ok {
		return nil
	}
	return []BindingRegistration{reg}
}

// SessionRoleObservation is a sealed carrier of an authoritative session-role
// observation bound to its declared producer symbol. External packages cannot
// forge its fields and must publish through GuardContext.ObserveSessionRole,
// GuardContext.ObserveCoordinatorSessionRole, or GuardContext.ObserveWorkerSessionRole.
type SessionRoleObservation struct {
	sourceSymbol  string
	role          string
	authenticated bool
}

// ObserveSessionRole derives and records the occurrence's worker-leg state and
// session role from its session identifier and parent link alone.
func (gc *GuardContext) ObserveSessionRole(sessionID, parentSessionID string) {
	if gc == nil {
		return
	}
	gc.Session.WorkerLeg = strings.TrimSpace(parentSessionID) != ""
	if gc.Session.WorkerLeg || strings.TrimSpace(sessionID) != "" {
		gc.publishSessionRole(SessionRoleFor(gc.Session.WorkerLeg))
		return
	}
	gc.SessionRoleObservation = nil
}

// ObserveCoordinatorSessionRole records an authoritative coordinator session role.
func (gc *GuardContext) ObserveCoordinatorSessionRole() {
	if gc == nil {
		return
	}
	gc.publishSessionRole(SessionRoleCoordinator)
}

// ObserveWorkerSessionRole records an authoritative worker session role and
// marks the occurrence as a worker leg.
func (gc *GuardContext) ObserveWorkerSessionRole() {
	if gc == nil {
		return
	}
	gc.Session.WorkerLeg = true
	gc.publishSessionRole(SessionRoleWorker)
}

// SessionRole returns the authenticated session role recorded on gc, or empty
// when no role was observed.
func (gc *GuardContext) SessionRole() string {
	if gc == nil || gc.SessionRoleObservation == nil || !gc.SessionRoleObservation.authenticated {
		return ""
	}
	return gc.SessionRoleObservation.role
}

func (gc *GuardContext) publishSessionRole(role string) {
	if !IsValidSessionRole(role) {
		panic(fmt.Sprintf("oar: undeclared session role %q", role))
	}
	gc.SessionRoleObservation = &SessionRoleObservation{
		sourceSymbol:  SessionRoleSourceSymbol,
		role:          role,
		authenticated: true,
	}
}

func newFixtureSessionRoleObservation(role string) *SessionRoleObservation {
	role = strings.TrimSpace(role)
	if role == "" {
		return nil
	}
	return &SessionRoleObservation{
		sourceSymbol:  SessionRoleSourceSymbol,
		role:          role,
		authenticated: true,
	}
}

// publishTypedSessionRoleFactOnPublisher enforces the closed publication boundary
// for paintedwolf.session_role on an active occurrence FactPublisher.
func publishTypedSessionRoleFactOnPublisher(gc *GuardContext, pub *FactPublisher) error {
	if gc == nil || pub == nil || pub.set == nil {
		return nil
	}
	if len(pub.set.facts[SessionRoleFactName]) == 0 {
		return nil
	}
	if gc.SessionRoleObservation == nil {
		srcPub, err := pub.ForSource(SessionRoleSourceSymbol)
		if err != nil {
			return fmt.Errorf("oar session role binding: %w", err)
		}
		if err := PublishFact(srcPub, SessionRoleFactKey, ""); err != nil {
			return fmt.Errorf("oar session role binding: %w", err)
		}
		return nil
	}
	if !gc.SessionRoleObservation.authenticated {
		return fmt.Errorf("oar session role binding: unauthenticated session role observation")
	}
	if !IsValidSessionRole(gc.SessionRoleObservation.role) {
		return fmt.Errorf("oar session role binding: undeclared session role %q", gc.SessionRoleObservation.role)
	}
	srcPub, err := pub.ForSource(gc.SessionRoleObservation.sourceSymbol)
	if err != nil {
		return fmt.Errorf("oar session role binding: %w", err)
	}
	if err := PublishFact(srcPub, SessionRoleFactKey, gc.SessionRoleObservation.role); err != nil {
		return fmt.Errorf("oar session role binding: %w", err)
	}
	return nil
}
