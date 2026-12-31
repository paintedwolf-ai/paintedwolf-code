// Package agentdef loads catalog agent definitions.
package agentdef

import (
	"bytes"
	"fmt"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"weak"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/skills"
	"gopkg.in/yaml.v3"
)

// UnitPrefix is the catalog unit namespace agent definitions load from.
const UnitPrefix = "agents/"

// Topology roles select agent turn types.
const (
	TopologyRoleCoordinator = "coordinator"
	TopologyRoleWorker      = "worker"
	TopologyRoleGate        = "gate"
)

// TopologyRoles lists the closed topology-role vocabulary. A value outside it
// is a load fault.
func TopologyRoles() []string {
	return []string{TopologyRoleCoordinator, TopologyRoleWorker, TopologyRoleGate}
}

// Dispatch lanes constrain coordinator dispatch.
const (
	DispatchLaneRead   = "read"
	DispatchLaneWrite  = "write"
	DispatchLaneReview = "review"
	DispatchLanePlan   = "plan"
)

// DispatchLanes lists the closed lane vocabulary.
func DispatchLanes() []string {
	return []string{DispatchLaneRead, DispatchLaneWrite, DispatchLaneReview, DispatchLanePlan}
}

// Profile is a configurable agent role loaded from YAML. An agent names a
// tool_profile, and that profile is the only statement of the tools it holds.
type Profile struct {
	ID                   string
	Name                 string
	Description          string
	ToolProfile          string
	Skills               skills.Selector
	Capabilities         []string
	TopologyRoles        []string
	DispatchLanes        []string
	SystemPromptTemplate string
	Spawn                SpawnConfig
}

// SpawnConfig controls worker spawn misconfiguration codes.
type SpawnConfig struct {
	MisconfigureCode string
}

type agentFile struct {
	ID                   string          `yaml:"id"`
	Name                 string          `yaml:"name"`
	Description          string          `yaml:"description"`
	ToolProfile          string          `yaml:"tool_profile"`
	Skills               skills.Selector `yaml:"skills"`
	Capabilities         []string        `yaml:"capabilities"`
	TopologyRoles        []string        `yaml:"topology_roles"`
	DispatchLanes        []string        `yaml:"dispatch_lanes"`
	SystemPromptTemplate string          `yaml:"system_prompt_template"`
	Spawn                spawnFile       `yaml:"spawn"`

	retiredKeys `yaml:",inline"`
}

// retiredKeys are keys that agent files may still carry and that decide nothing.
type retiredKeys struct {
	// ExecMode is replaced by tool_profile, which alone states the agent's tools.
	ExecMode yaml.Node `yaml:"exec_mode"`
}

type spawnFile struct {
	MisconfigureCode string `yaml:"misconfigure_code"`
}

// Parse parses one agent YAML file. Decoding is strict: an unknown key fails
// the load.
func Parse(data []byte) (Profile, error) {
	var raw agentFile
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&raw); err != nil {
		return Profile{}, err
	}
	if raw.ID == "" {
		return Profile{}, fmt.Errorf("agent profile missing id")
	}
	if err := validateClosed(raw.ID, "dispatch_lanes", raw.DispatchLanes, DispatchLanes()); err != nil {
		return Profile{}, err
	}
	if err := validateClosed(raw.ID, "capabilities", raw.Capabilities, Capabilities()); err != nil {
		return Profile{}, err
	}
	if err := validateClosed(raw.ID, "topology_roles", raw.TopologyRoles, TopologyRoles()); err != nil {
		return Profile{}, err
	}
	return Profile{
		ID:                   raw.ID,
		Name:                 raw.Name,
		Description:          raw.Description,
		ToolProfile:          raw.ToolProfile,
		Skills:               raw.Skills,
		Capabilities:         raw.Capabilities,
		TopologyRoles:        raw.TopologyRoles,
		DispatchLanes:        raw.DispatchLanes,
		SystemPromptTemplate: raw.SystemPromptTemplate,
		Spawn:                SpawnConfig{MisconfigureCode: raw.Spawn.MisconfigureCode},
	}, nil
}

// LoadDir loads YAML profiles from an unpackaged directory.
func LoadDir(dir extpacks.Source) ([]Profile, error) {
	entries, err := dir.List()
	if err != nil {
		return nil, err
	}
	var profiles []Profile
	seen := make(map[string]struct{})
	for _, e := range entries {
		if e.IsDir() || filepath.Ext(e.Name()) != ".yaml" {
			continue
		}
		data, err := dir.Join(e.Name()).Read()
		if err != nil {
			return nil, err
		}
		p, err := Parse(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", e.Name(), err)
		}
		if _, dup := seen[p.ID]; dup {
			return nil, fmt.Errorf("%s: duplicate agent id %q", e.Name(), p.ID)
		}
		seen[p.ID] = struct{}{}
		profiles = append(profiles, p)
	}
	return profiles, nil
}

type cachedCatalogProfiles struct {
	profiles []Profile
	byID     map[string]Profile
}

// effectiveCache holds catalogs weakly: an entry goes when its catalog is collected.
var (
	effectiveCacheMu sync.RWMutex
	effectiveCache   = map[weak.Pointer[extpacks.EffectiveCatalog]]cachedCatalogProfiles{}
)

func loadEffectiveCached(catalog *extpacks.EffectiveCatalog) (cachedCatalogProfiles, error) {
	if catalog == nil {
		return cachedCatalogProfiles{}, fmt.Errorf("agent profiles: effective catalog required")
	}
	key := weak.Make(catalog)
	effectiveCacheMu.RLock()
	if cached, ok := effectiveCache[key]; ok {
		effectiveCacheMu.RUnlock()
		return cached, nil
	}
	effectiveCacheMu.RUnlock()

	var profiles []Profile
	byID := make(map[string]Profile)
	for _, id := range catalog.LoadedUnitIDs() {
		if !strings.HasPrefix(id, UnitPrefix) {
			continue
		}
		at, _ := catalog.UnitPath(id)
		// Only YAML units define profiles.
		if !strings.HasSuffix(at.String(), ".yaml") {
			continue
		}
		content, _, ok := catalog.UnitContent(id)
		if !ok {
			continue
		}
		p, err := Parse(content)
		if err != nil {
			return cachedCatalogProfiles{}, fmt.Errorf("%s: %w", id, err)
		}
		// A duplicate body ID means its unit ID differs.
		if _, dup := byID[p.ID]; dup {
			return cachedCatalogProfiles{}, fmt.Errorf("duplicate agent id %q across packs", p.ID)
		}
		byID[p.ID] = p
		profiles = append(profiles, p)
	}
	entry := cachedCatalogProfiles{profiles: profiles, byID: byID}
	effectiveCacheMu.Lock()
	_, existed := effectiveCache[key]
	effectiveCache[key] = entry
	effectiveCacheMu.Unlock()
	if !existed {
		runtime.AddCleanup(catalog, func(k weak.Pointer[extpacks.EffectiveCatalog]) {
			effectiveCacheMu.Lock()
			delete(effectiveCache, k)
			effectiveCacheMu.Unlock()
		}, key)
	}
	return entry, nil
}

// LoadEffective loads profiles from the process catalog.
func LoadEffective() ([]Profile, error) {
	catalog, err := extpacks.CatalogForConsumers()
	if err != nil {
		return nil, err
	}
	return LoadEffectiveWithCatalog(catalog)
}

// LoadEffectiveWithCatalog loads captured winning agent units.
func LoadEffectiveWithCatalog(catalog *extpacks.EffectiveCatalog) ([]Profile, error) {
	entry, err := loadEffectiveCached(catalog)
	if err != nil {
		return nil, err
	}
	out := make([]Profile, len(entry.profiles))
	for i, p := range entry.profiles {
		out[i] = cloneProfile(p)
	}
	return out, nil
}

func cloneProfile(p Profile) Profile {
	p.Skills.Names = slices.Clone(p.Skills.Names)
	p.Capabilities = slices.Clone(p.Capabilities)
	p.TopologyRoles = slices.Clone(p.TopologyRoles)
	p.DispatchLanes = slices.Clone(p.DispatchLanes)
	return p
}

// Capabilities an agent may declare; dispatch classification reads them from
// the registry.
const (
	CapabilityResearch   = "research"
	CapabilityExplore    = "explore"
	CapabilitySurvey     = "survey"
	CapabilityReview     = "review"
	CapabilityPlanReview = "plan_review"
	CapabilitySecurity   = "security"
	CapabilityMetadata   = "metadata"
	CapabilityExternal   = "external"
	CapabilityPlan       = "plan"
	CapabilityWrite      = "write"
)

// Capabilities lists the closed capability vocabulary. A value outside it is a
// load fault.
func Capabilities() []string {
	return []string{
		CapabilityResearch, CapabilityExplore, CapabilitySurvey,
		CapabilityReview, CapabilityPlanReview, CapabilitySecurity,
		CapabilityMetadata, CapabilityExternal, CapabilityPlan, CapabilityWrite,
	}
}

// validateClosed rejects a declared value outside its vocabulary, naming the
// field and the allowed values.
func validateClosed(agentID, field string, declared, allowed []string) error {
	for _, value := range declared {
		if strings.TrimSpace(value) == "" {
			return fmt.Errorf("agent %q: %s has an empty entry", agentID, field)
		}
		if !slices.Contains(allowed, value) {
			return fmt.Errorf("agent %q: %s %q is not one of %s",
				agentID, field, value, strings.Join(allowed, ", "))
		}
	}
	return nil
}

// DiscoveryCapabilities mark an agent that gathers facts.
func DiscoveryCapabilities() []string {
	return []string{CapabilityResearch, CapabilityExplore, CapabilitySurvey}
}

// CritiqueCapabilities mark an agent that judges someone else's work.
func CritiqueCapabilities() []string {
	return []string{CapabilityReview, CapabilityPlanReview}
}

// ProfileFor resolves one agent's profile from the process catalog.
func ProfileFor(agentID string) (Profile, bool) {
	p, ok := lookup(agentID)
	if !ok {
		return Profile{}, false
	}
	return cloneProfile(p), true
}

// ToolProfileFor resolves one agent's tool profile from the process catalog.
func ToolProfileFor(agentID string) (string, bool) {
	p, ok := lookup(agentID)
	if !ok {
		return "", false
	}
	return p.ToolProfile, true
}

// IsWorker reports whether agentID declares the worker topology role; only
// workers are task() targets. An agent the catalog does not know is not a worker.
func IsWorker(agentID string) bool {
	return DeclaresTopologyRole(agentID, TopologyRoleWorker)
}

// IsCoordinator reports whether agentID declares the coordinator topology
// role. An agent the catalog does not know, or one declaring no role, is not.
func IsCoordinator(agentID string) bool {
	return DeclaresTopologyRole(agentID, TopologyRoleCoordinator)
}

// CoordinatorAgent returns the one catalog agent declaring the coordinator
// topology role: the agent a root session runs. None, or more than one, is a
// catalog fault.
func CoordinatorAgent() (string, error) {
	profiles, err := LoadEffective()
	if err != nil {
		return "", err
	}
	var found []string
	for _, p := range profiles {
		if slices.Contains(p.TopologyRoles, TopologyRoleCoordinator) {
			found = append(found, p.ID)
		}
	}
	if len(found) != 1 {
		return "", fmt.Errorf("agent catalog declares the %s topology role on %d agents %v; want exactly one",
			TopologyRoleCoordinator, len(found), found)
	}
	return found[0], nil
}

// ToolProfileServesRole reports whether a catalog agent declaring role runs
// on toolProfile. A profile no such agent names does not serve the role.
func ToolProfileServesRole(toolProfile, role string) bool {
	toolProfile = strings.TrimSpace(toolProfile)
	if toolProfile == "" {
		return false
	}
	profiles, err := LoadEffective()
	if err != nil {
		return false
	}
	for _, p := range profiles {
		if strings.TrimSpace(p.ToolProfile) == toolProfile && slices.Contains(p.TopologyRoles, role) {
			return true
		}
	}
	return false
}

// DeclaresTopologyRole reports whether agentID declares role.
func DeclaresTopologyRole(agentID, role string) bool {
	p, ok := lookup(agentID)
	if !ok {
		return false
	}
	return slices.Contains(p.TopologyRoles, role)
}

// LanesFor returns the dispatch lanes agentID declares, empty when it declares
// none or the catalog does not know it.
func LanesFor(agentID string) []string {
	p, ok := lookup(agentID)
	if !ok {
		return nil
	}
	return append([]string(nil), p.DispatchLanes...)
}

// ServesLane reports whether agentID may be dispatched on a lane-gated surface.
// An agent the catalog does not know, and one declaring no lane, serves every
// lane.
func ServesLane(agentID, lane string) bool {
	p, ok := lookup(agentID)
	if !ok || len(p.DispatchLanes) == 0 {
		return true
	}
	return slices.Contains(p.DispatchLanes, strings.TrimSpace(lane))
}

// DeclaresAny reports whether agentID declares one of the given capabilities.
func DeclaresAny(agentID string, capabilities ...string) bool {
	p, ok := lookup(agentID)
	if !ok {
		return false
	}
	for _, declared := range p.Capabilities {
		for _, want := range capabilities {
			if declared == want {
				return true
			}
		}
	}
	return false
}

// FilterExternalSourceAgents drops agents that work from external sources, for
// callers narrowing a roster while web search is off.
func FilterExternalSourceAgents(agents []string) []string {
	out := make([]string, 0, len(agents))
	for _, id := range agents {
		if !DeclaresAny(id, CapabilityExternal) {
			out = append(out, id)
		}
	}
	return out
}

func lookup(agentID string) (Profile, bool) {
	agentID = strings.TrimSpace(agentID)
	catalog, err := extpacks.CatalogForConsumers()
	if err != nil {
		return Profile{}, false
	}
	entry, err := loadEffectiveCached(catalog)
	if err != nil {
		return Profile{}, false
	}
	p, ok := entry.byID[agentID]
	return p, ok
}
