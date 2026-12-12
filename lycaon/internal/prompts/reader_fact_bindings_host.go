package prompts

import (
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/extpacks"
)

var readerBindingSetCache pathCache[*ReaderBindingSet]

// HostReaderBindings returns the validated ReaderBindingSet for eff's effective catalog.
// A catalog reload produces a new validated view for subsequent requests while in-flight
// evaluations retain their captured view.
func HostReaderBindings(eff *extpacks.EffectiveCatalog) (*ReaderBindingSet, error) {
	if eff == nil {
		var err error
		eff, err = extpacks.CatalogForConsumers()
		if err != nil {
			return nil, err
		}
	}
	return readerBindingSetCache.get(catalogRevisionKey(eff), func(string) (*ReaderBindingSet, error) {
		vocab, err := BuildReaderFactVocabulary(eff)
		if err != nil {
			return nil, err
		}
		regs, requiredScalars, requiredFamilies := wiredHostReaderRegistrations()
		return AssembleReaderBindings(vocab, regs, ReaderAssemblyOptions{
			RequireComplete:  false,
			RequiredScalars:  requiredScalars,
			RequiredFamilies: requiredFamilies,
		})
	})
}

func wiredHostReaderRegistrations() (regs []ReaderBindingRegistration, requiredScalars, requiredFamilies []string) {
	sessionSrc := func(symbol, desc string) ReaderFactSource {
		return ReaderFactSource{Symbol: symbol, Kind: ReaderSourceSession, Description: desc}
	}
	allRoles := ReaderApplicability{AllRoles: true}

	regs = []ReaderBindingRegistration{
		NewReaderScalarBinding(ReaderFactWebSearchEnabled, sessionSrc("github.com/lycaon/lycaon/internal/session/readerfacts.Derive", "HostFacts.WebSearch"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactHasGit, sessionSrc("github.com/lycaon/lycaon/internal/session/readerfacts.Derive", "HostFacts.HasGit"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactHasAnyGitRoot, sessionSrc("github.com/lycaon/lycaon/internal/session/readerfacts.Derive", "HostFacts.HasAnyGitRoot || HostFacts.HasGit"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactOnWorkerBranch, sessionSrc("github.com/lycaon/lycaon/internal/session/readerfacts.Derive", "HostFacts.OnWorkerBranch"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactReviewsConfinedWrites, sessionSrc("github.com/lycaon/lycaon/internal/session/readerfacts.Derive", "HostFacts.ReviewsConfinedWrites"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactSessionMode, sessionSrc("github.com/lycaon/lycaon/internal/session/readerfacts.Derive", "HostFacts.SessionMode"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactSessionScratchDir, sessionSrc("github.com/lycaon/lycaon/internal/session/readerfacts.Derive", "HostFacts.SessionScratchDir"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactRootCount, sessionSrc("github.com/lycaon/lycaon/internal/session/readerfacts.Derive", "HostFacts.RootCount"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactHasWorkspaceRoots, sessionSrc("github.com/lycaon/lycaon/internal/prompts.buildReaderFacts", "HostFacts.RootCount > 0"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactMultiRoot, sessionSrc("github.com/lycaon/lycaon/internal/prompts.buildReaderFacts", "HostFacts.RootCount > 1"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCommandExternalHidden, sessionSrc("github.com/lycaon/lycaon/internal/session/readerfacts.Derive", "HostFacts.CommandExternalHidden"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactCommandExternalShown, sessionSrc("github.com/lycaon/lycaon/internal/prompts.buildReaderFacts", "!HostFacts.CommandExternalHidden"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactIsCoordinator, sessionSrc("github.com/lycaon/lycaon/internal/prompts.buildReaderFacts", "TurnProjection coordinator scope"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactToolProfile, sessionSrc("github.com/lycaon/lycaon/internal/prompts.buildReaderFacts", "TurnProjection.ProfileID"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactSurfaceID, sessionSrc("github.com/lycaon/lycaon/internal/prompts.buildReaderFacts", "TurnProjection.SurfaceID"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderFamilyBinding(ReaderFamilyProfileHas, ReaderFactSource{
			Symbol:      "github.com/lycaon/lycaon/internal/prompts.populateReaderFamilyMaps",
			Kind:        ReaderSourceCatalog,
			Description: "Offered tools in effective catalog",
		}, allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
	}
	for _, r := range regs {
		if r.Kind == ReaderBindingScalar {
			requiredScalars = append(requiredScalars, r.Name)
		} else {
			requiredFamilies = append(requiredFamilies, r.Name)
		}
	}
	return regs, requiredScalars, requiredFamilies
}

// publishWiredReaderFacts publishes the wired live Reader observations through the
// validated ReaderBindingSet and ReaderPublisher for one request.
func publishWiredReaderFacts(
	eff *extpacks.EffectiveCatalog,
	isCoordinator bool,
	host HostFacts,
	turn TurnProjection,
	offeredSet map[string]bool,
	out map[string]any,
) error {
	bindings, err := HostReaderBindings(eff)
	if err != nil {
		return fmt.Errorf("reader bindings: %w", err)
	}
	role := ReaderRoleWorker
	if isCoordinator {
		role = ReaderRoleCoordinator
	}
	pub, err := bindings.NewPublisher(role)
	if err != nil {
		return err
	}
	hasAnyGit := host.HasGit || host.HasAnyGitRoot
	if err := publishWiredSessionScalars(pub, isCoordinator, host, turn, hasAnyGit); err != nil {
		return err
	}
	if err := publishWiredProfileHasFamily(pub, bindings.Vocabulary(), host.WebSearch, offeredSet); err != nil {
		return err
	}
	pub.ApplyTo(out)
	return nil
}

func publishWiredSessionScalars(
	pub *ReaderPublisher,
	isCoordinator bool,
	host HostFacts,
	turn TurnProjection,
	hasAnyGit bool,
) error {
	writes := []error{
		PublishReaderScalar(pub, ReaderFactWebSearchEnabled, host.WebSearch),
		PublishReaderScalar(pub, ReaderFactHasGit, host.HasGit),
		PublishReaderScalar(pub, ReaderFactHasAnyGitRoot, hasAnyGit),
		PublishReaderScalar(pub, ReaderFactOnWorkerBranch, host.OnWorkerBranch),
		PublishReaderScalar(pub, ReaderFactReviewsConfinedWrites, host.ReviewsConfinedWrites),
		PublishReaderScalar(pub, ReaderFactSessionMode, host.SessionMode),
		PublishReaderScalar(pub, ReaderFactSessionScratchDir, strings.TrimSpace(host.SessionScratchDir)),
		PublishReaderScalar(pub, ReaderFactRootCount, host.RootCount),
		PublishReaderScalar(pub, ReaderFactHasWorkspaceRoots, host.RootCount > 0),
		PublishReaderScalar(pub, ReaderFactMultiRoot, host.RootCount > 1),
		PublishReaderScalar(pub, ReaderFactCommandExternalHidden, host.CommandExternalHidden),
		PublishReaderScalar(pub, ReaderFactCommandExternalShown, !host.CommandExternalHidden),
		PublishReaderScalar(pub, ReaderFactIsCoordinator, isCoordinator),
		PublishReaderScalar(pub, ReaderFactToolProfile, turn.ProfileID),
		PublishReaderScalar(pub, ReaderFactSurfaceID, turn.SurfaceID),
	}
	for _, err := range writes {
		if err != nil {
			return err
		}
	}
	return nil
}

func publishWiredProfileHasFamily(
	pub *ReaderPublisher,
	vocab ReaderFactVocabulary,
	webSearch bool,
	offeredSet map[string]bool,
) error {
	for name := range vocab.Tools {
		if _, isScalar := declaredReaderFactScalars["profile_has_"+name]; isScalar {
			continue
		}
		offered := offeredSet[name]
		if !webSearch && (name == "fetch_url" || name == "web_search") {
			offered = false
		}
		if err := PublishReaderFamilyMember(pub, ReaderFamilyProfileHas, name, offered); err != nil {
			return err
		}
	}
	return nil
}
