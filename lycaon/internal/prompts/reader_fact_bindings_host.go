package prompts

import (
	"fmt"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/toolschema"
)

const (
	readerSourceSessionDerive = "github.com/lycaon/lycaon/internal/session/readerfacts.Derive"
	readerSourceBuildFacts    = "github.com/lycaon/lycaon/internal/prompts.buildReaderFacts"
	readerSourceProfileHas    = "github.com/lycaon/lycaon/internal/prompts.publishWiredProfileHasFamily"
)

var readerBindingSetCache pathCache[*ReaderBindingSet]

// HostReaderBindings returns the validated ReaderBindingSet for eff's effective catalog.
// It resolves once per effective catalog revision; a catalog reload produces a new
// validated view for subsequent requests while in-flight evaluations retain their
// captured view.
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
		return assembleHostReaderBindings(vocab, wiredHostReaderRegistrations())
	})
}

func assembleHostReaderBindings(vocab ReaderFactVocabulary, regs []ReaderBindingRegistration) (*ReaderBindingSet, error) {
	requiredScalars, requiredFamilies := requiredMigratedReaderTargets(vocab)
	return AssembleReaderBindings(vocab, regs, ReaderAssemblyOptions{
		RequireComplete:  false,
		RequiredScalars:  requiredScalars,
		RequiredFamilies: requiredFamilies,
	})
}

// requiredMigratedReaderTargets derives the required migrated Reader scalars and families
// independently from vocab (never from the registration slice itself).
func requiredMigratedReaderTargets(vocab ReaderFactVocabulary) (scalars, families []string) {
	migratedScalars := []string{
		"command_external_hidden",
		"command_external_shown",
		"has_any_git_root",
		"has_git",
		"has_workspace_roots",
		"is_coordinator",
		"multi_root",
		"on_worker_branch",
		"reviews_confined_writes",
		"root_count",
		"session_mode",
		"session_scratch_dir",
		"surface_id",
		"tool_profile",
		"web_search_enabled",
	}
	for _, name := range migratedScalars {
		if _, ok := vocab.Scalars[name]; ok {
			scalars = append(scalars, name)
		}
	}
	sort.Strings(scalars)

	for _, fam := range vocab.Families {
		if fam.Pattern == "profile_has_{tool}" {
			families = append(families, fam.Pattern)
		}
	}
	sort.Strings(families)
	return scalars, families
}

func wiredHostReaderRegistrations() []ReaderBindingRegistration {
	sessionSrc := func(desc string) ReaderFactSource {
		return ReaderFactSource{Symbol: readerSourceSessionDerive, Kind: ReaderSourceSession, Description: desc}
	}
	buildSrc := func(desc string) ReaderFactSource {
		return ReaderFactSource{Symbol: readerSourceBuildFacts, Kind: ReaderSourceDerived, Description: desc}
	}
	allRoles := ReaderApplicability{AllRoles: true}

	return []ReaderBindingRegistration{
		NewReaderScalarBinding(ReaderFactWebSearchEnabled, sessionSrc("HostFacts.WebSearch"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactHasGit, sessionSrc("HostFacts.HasGit"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactHasAnyGitRoot, sessionSrc("HostFacts.HasAnyGitRoot || HostFacts.HasGit"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactOnWorkerBranch, sessionSrc("HostFacts.OnWorkerBranch"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactReviewsConfinedWrites, sessionSrc("HostFacts.ReviewsConfinedWrites"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactSessionMode, sessionSrc("HostFacts.SessionMode"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactSessionScratchDir, sessionSrc("HostFacts.SessionScratchDir"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactRootCount, sessionSrc("HostFacts.RootCount"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactCommandExternalHidden, sessionSrc("HostFacts.CommandExternalHidden"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthoritySession),
		NewReaderScalarBinding(ReaderFactHasWorkspaceRoots, buildSrc("HostFacts.RootCount > 0"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactMultiRoot, buildSrc("HostFacts.RootCount > 1"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactCommandExternalShown, buildSrc("!HostFacts.CommandExternalHidden"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactIsCoordinator, buildSrc("TurnProjection coordinator scope"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityDerived),
		NewReaderScalarBinding(ReaderFactToolProfile, buildSrc("TurnProjection.ProfileID"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderScalarBinding(ReaderFactSurfaceID, buildSrc("TurnProjection.SurfaceID"), allRoles, ReaderCaptureRequestSnapshot, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
		NewReaderFamilyBinding(ReaderFamilyProfileHas, ReaderFactSource{
			Symbol:      readerSourceProfileHas,
			Kind:        ReaderSourceCatalog,
			Description: "Offered tools in effective catalog",
		}, allRoles, ReaderCaptureCatalogProjection, ReaderAbsenceZeroDefault, ReaderAuthorityCatalog),
	}
}

// publishWiredReaderFacts is the sole publication path for the migrated Reader session
// scalars and the profile_has family, using the pre-resolved ReaderBindingSet for the
// request's captured catalog view.
func publishWiredReaderFacts(
	bindings *ReaderBindingSet,
	isCoordinator bool,
	host HostFacts,
	turn TurnProjection,
	offeredSet map[string]bool,
	out map[string]any,
) error {
	if bindings == nil {
		return fmt.Errorf("reader bindings: nil binding set")
	}
	role := ReaderRoleWorker
	if isCoordinator {
		role = ReaderRoleCoordinator
	}
	pub, err := bindings.NewPublisher(role)
	if err != nil {
		return err
	}
	sessionPub, err := pub.ForSource(readerSourceSessionDerive)
	if err != nil {
		return err
	}
	buildPub, err := pub.ForSource(readerSourceBuildFacts)
	if err != nil {
		return err
	}
	profileHasPub, err := pub.ForSource(readerSourceProfileHas)
	if err != nil {
		return err
	}
	hasAnyGit := host.HasGit || host.HasAnyGitRoot
	if err := publishWiredSessionScalars(sessionPub, buildPub, isCoordinator, host, turn, hasAnyGit); err != nil {
		return err
	}
	if err := publishWiredProfileHasFamily(profileHasPub, bindings.Vocabulary(), host.WebSearch, offeredSet); err != nil {
		return err
	}
	pub.ApplyTo(out)
	return nil
}

func publishWiredSessionScalars(
	sessionPub *ReaderSourcePublisher,
	buildPub *ReaderSourcePublisher,
	isCoordinator bool,
	host HostFacts,
	turn TurnProjection,
	hasAnyGit bool,
) error {
	writes := []error{
		PublishReaderScalar(sessionPub, ReaderFactWebSearchEnabled, host.WebSearch),
		PublishReaderScalar(sessionPub, ReaderFactHasGit, host.HasGit),
		PublishReaderScalar(sessionPub, ReaderFactHasAnyGitRoot, hasAnyGit),
		PublishReaderScalar(sessionPub, ReaderFactOnWorkerBranch, host.OnWorkerBranch),
		PublishReaderScalar(sessionPub, ReaderFactReviewsConfinedWrites, host.ReviewsConfinedWrites),
		PublishReaderScalar(sessionPub, ReaderFactSessionMode, host.SessionMode),
		PublishReaderScalar(sessionPub, ReaderFactSessionScratchDir, strings.TrimSpace(host.SessionScratchDir)),
		PublishReaderScalar(sessionPub, ReaderFactRootCount, host.RootCount),
		PublishReaderScalar(sessionPub, ReaderFactCommandExternalHidden, host.CommandExternalHidden),
		PublishReaderScalar(buildPub, ReaderFactHasWorkspaceRoots, host.RootCount > 0),
		PublishReaderScalar(buildPub, ReaderFactMultiRoot, host.RootCount > 1),
		PublishReaderScalar(buildPub, ReaderFactCommandExternalShown, !host.CommandExternalHidden),
		PublishReaderScalar(buildPub, ReaderFactIsCoordinator, isCoordinator),
		PublishReaderScalar(buildPub, ReaderFactToolProfile, turn.ProfileID),
		PublishReaderScalar(buildPub, ReaderFactSurfaceID, turn.SurfaceID),
	}
	for _, err := range writes {
		if err != nil {
			return err
		}
	}
	return nil
}

func publishWiredProfileHasFamily(
	profileHasPub *ReaderSourcePublisher,
	vocab ReaderFactVocabulary,
	webSearch bool,
	offeredSet map[string]bool,
) error {
	seen := make(map[string]bool, len(vocab.Tools))
	for name := range vocab.Tools {
		if _, isScalar := declaredReaderFactScalars["profile_has_"+name]; isScalar {
			continue
		}
		seen[name] = true
		offered := offeredSet[name]
		if !webSearch && (name == "fetch_url" || name == "web_search") {
			offered = false
		}
		if err := PublishReaderFamilyMember(profileHasPub, ReaderFamilyProfileHas, name, offered); err != nil {
			return err
		}
	}
	for name, ok := range offeredSet {
		if !ok || seen[name] || !toolschema.ValidToolName(name) {
			continue
		}
		if _, isScalar := declaredReaderFactScalars["profile_has_"+name]; isScalar {
			continue
		}
		if !vocab.Tools[name] {
			continue
		}
		offered := true
		if !webSearch && (name == "fetch_url" || name == "web_search") {
			offered = false
		}
		if err := PublishReaderFamilyMember(profileHasPub, ReaderFamilyProfileHas, name, offered); err != nil {
			return err
		}
	}
	return nil
}
