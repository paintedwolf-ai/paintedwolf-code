package prompts

import (
	"fmt"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/config"
	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/extpacks"
)

type PersonaContract struct {
	Version                  int                        `yaml:"version"`
	RequiredHeadingsRendered []string                   `yaml:"required_headings_rendered"`
	Archetypes               map[string]ArchetypeDef    `yaml:"archetypes"`
	Agents                   map[string]AgentPersonaDef `yaml:"agents"`
}

// ArchetypeDef defines shared partials for a persona archetype.
type ArchetypeDef struct {
	Shell            string   `yaml:"shell"`
	RequiredPartials []string `yaml:"required_partials"`
	// SurveyEvidenceRequired marks read scouts: a leg reported complete must
	// carry a successful read-only survey observation.
	SurveyEvidenceRequired bool `yaml:"survey_evidence_required"`
}

// AgentPersonaDef defines prompt-only persona fields.
type AgentPersonaDef struct {
	Archetype              string                 `yaml:"archetype"`
	Advisory               bool                   `yaml:"advisory,omitempty"`
	PlaybookIDs            []string               `yaml:"playbook_ids"`
	MustSubstringsRendered []PersonaMustSubstring `yaml:"must_substrings_rendered"`
	Delta                  PersonaDelta           `yaml:"delta"`
}

// PersonaMustSubstring is text a rendered persona must contain. A plain
// string entry is Text; a mapping may declare the text that replaces it in a
// render with web search off.
type PersonaMustSubstring struct {
	Text             string `yaml:"text"`
	WithoutWebSearch string `yaml:"without_web_search,omitempty"`
}

// UnmarshalYAML accepts a plain string or a {text, without_web_search} mapping.
func (m *PersonaMustSubstring) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind == yaml.ScalarNode {
		return node.Decode(&m.Text)
	}
	type plain PersonaMustSubstring
	var raw plain
	if err := node.Decode(&raw); err != nil {
		return err
	}
	if strings.TrimSpace(raw.Text) == "" {
		return fmt.Errorf("must_substrings_rendered entry needs text")
	}
	*m = PersonaMustSubstring(raw)
	return nil
}

// Required returns the text a render with webSearch on or off must contain.
func (m PersonaMustSubstring) Required(webSearch bool) string {
	if !webSearch && strings.TrimSpace(m.WithoutWebSearch) != "" {
		return strings.TrimSpace(m.WithoutWebSearch)
	}
	return strings.TrimSpace(m.Text)
}

// PersonaProcessVariant selects step copy when all declared capability guards hold.
type PersonaProcessVariant struct {
	Tools []string `yaml:"tools,omitempty"`
	// Relations are tables the reader must be able to query.
	Relations []string `yaml:"relations,omitempty"`
	WebSearch *bool    `yaml:"web_search,omitempty"`
	Text      string   `yaml:"text"`
}

// PersonaProcessStep is a plain process bullet or a declarative capability-guarded variant list.
type PersonaProcessStep struct {
	Text     string                  `yaml:"text,omitempty"`
	Variants []PersonaProcessVariant `yaml:"variants,omitempty"`
}

// UnmarshalYAML decodes either a plain string bullet or a mapping with variants.
func (s *PersonaProcessStep) UnmarshalYAML(value *yaml.Node) error {
	if value.Kind == yaml.ScalarNode {
		s.Text = value.Value
		s.Variants = nil
		return nil
	}
	type rawStep PersonaProcessStep
	var decoded rawStep
	if err := value.Decode(&decoded); err != nil {
		return err
	}
	*s = PersonaProcessStep(decoded)
	return nil
}

// PersonaDelta supplies an agent's persona template variables.
type PersonaDelta struct {
	RoleTitle string               `yaml:"role_title"`
	Focus     string               `yaml:"focus"`
	Process   []PersonaProcessStep `yaml:"process"`
}

// LoadPersonaContract merges the persona contract across contributing packs.
func LoadPersonaContract() (*PersonaContract, error) {
	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		return nil, fmt.Errorf("persona contract: %w", err)
	}
	return LoadPersonaContractWithCatalog(eff)
}

// LoadPersonaContractWithCatalog merges persona rows from contributing packs.
func LoadPersonaContractWithCatalog(eff *extpacks.EffectiveCatalog) (*PersonaContract, error) {
	packs, err := extpacks.DiscoverEffective(eff)
	if err != nil {
		return nil, fmt.Errorf("persona contract: %w", err)
	}
	merged := PersonaContract{
		Archetypes: map[string]ArchetypeDef{},
		Agents:     map[string]AgentPersonaDef{},
	}
	headingsFrom := ""
	archetypeFrom := map[string]string{}
	agentFrom := map[string]string{}
	for _, p := range packs {
		at := p.Root.Join("agents", "prompts", config.PersonaContractFile)
		if _, statErr := at.Stat(); statErr != nil {
			continue
		}
		raw, err := at.Read()
		if err != nil {
			return nil, fmt.Errorf("persona contract %s: %w", p.ID, err)
		}
		var cfg PersonaContract
		if err := config.DecodeYAML(raw, &cfg); err != nil {
			return nil, fmt.Errorf("persona contract %s: %w", p.ID, err)
		}
		if cfg.Version < 1 {
			return nil, fmt.Errorf("persona contract %s: missing or invalid version", p.ID)
		}
		if merged.Version == 0 {
			merged.Version = cfg.Version
		} else if cfg.Version != merged.Version {
			return nil, fmt.Errorf("persona contract %s: version %d does not match version %d already loaded",
				p.ID, cfg.Version, merged.Version)
		}
		if len(cfg.RequiredHeadingsRendered) > 0 {
			if headingsFrom != "" {
				return nil, fmt.Errorf("persona contract %s: required_headings_rendered already declared by %s",
					p.ID, headingsFrom)
			}
			headingsFrom = p.ID
			merged.RequiredHeadingsRendered = cfg.RequiredHeadingsRendered
		}
		for id, def := range cfg.Archetypes {
			if prev, dup := archetypeFrom[id]; dup {
				return nil, fmt.Errorf("persona contract: archetype %q declared by %s and %s", id, prev, p.ID)
			}
			archetypeFrom[id] = p.ID
			merged.Archetypes[id] = def
		}
		for id, def := range cfg.Agents {
			if prev, dup := agentFrom[id]; dup {
				return nil, fmt.Errorf("persona contract: agent %q declared by %s and %s", id, prev, p.ID)
			}
			agentFrom[id] = p.ID
			merged.Agents[id] = def
		}
	}
	if merged.Version < 1 {
		return nil, fmt.Errorf("persona contract: no contributing pack declares one")
	}
	if len(merged.Agents) == 0 {
		return nil, fmt.Errorf("persona contract: no agents defined")
	}
	if err := validateArchetypeRefs(merged, agentFrom); err != nil {
		return nil, err
	}
	return &merged, nil
}

// validateArchetypeRefs requires every agent archetype to exist.
func validateArchetypeRefs(merged PersonaContract, agentFrom map[string]string) error {
	var problems []string
	for id, def := range merged.Agents {
		arch := strings.TrimSpace(def.Archetype)
		if arch == "" {
			problems = append(problems, fmt.Sprintf("agent %q (from %s) declares no archetype", id, agentFrom[id]))
			continue
		}
		if _, ok := merged.Archetypes[arch]; !ok {
			problems = append(problems, fmt.Sprintf(
				"agent %q (from %s) names archetype %q, which no contributing pack declares",
				id, agentFrom[id], arch))
		}
	}
	if len(problems) == 0 {
		return nil
	}
	sort.Strings(problems)
	return fmt.Errorf("persona contract: %s", strings.Join(problems, "; "))
}

// WorkerAgentIDs returns sorted agent ids from the contract (excludes coordinator).
func (c *PersonaContract) WorkerAgentIDs() []string {
	if c == nil {
		return nil
	}
	ids := make([]string, 0, len(c.Agents))
	for id := range c.Agents {
		ids = append(ids, id)
	}
	for i := 0; i < len(ids); i++ {
		for j := i + 1; j < len(ids); j++ {
			if ids[j] < ids[i] {
				ids[i], ids[j] = ids[j], ids[i]
			}
		}
	}
	return ids
}

// IsWorkerAgent reports whether agentID is defined in the persona contract.
func (c *PersonaContract) IsWorkerAgent(agentID string) bool {
	if c == nil {
		return false
	}
	_, ok := c.Agents[strings.TrimSpace(agentID)]
	return ok
}

// AgentPersonaArchetype resolves a worker archetype.
func AgentPersonaArchetype(agentType string) (archetype string, ok bool) {
	agentType = strings.TrimSpace(agentType)
	if agentType == "" {
		return "", false
	}
	// Cached: the load walks every pack, and this runs per dispatch.
	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		return "", false
	}
	cfg, err := loadPersonaContractCached(eff)
	if err != nil {
		return "", false
	}
	def, found := cfg.Agents[agentType]
	if !found {
		return "", false
	}
	arch := strings.TrimSpace(def.Archetype)
	if arch == "" {
		return "", false
	}
	return arch, true
}

// AgentIsReadScout reports workers whose persona archetype declares
// survey_evidence_required.
func AgentIsReadScout(agentType string) bool {
	arch, ok := AgentPersonaArchetype(agentType)
	if !ok {
		return false
	}
	eff, err := extpacks.CatalogForConsumers()
	if err != nil {
		return false
	}
	cfg, err := loadPersonaContractCached(eff)
	if err != nil {
		return false
	}
	return cfg.Archetypes[arch].SurveyEvidenceRequired
}

// AgentIsWebResearcher reports workers that declare the external-sources
// capability, whose reports cite URLs.
func AgentIsWebResearcher(agentType string) bool {
	return agentdef.DeclaresAny(strings.TrimSpace(agentType), agentdef.CapabilityExternal)
}

// ValidatePersonaContractCoverage requires one row per runnable agent.
func ValidatePersonaContractCoverage(cfg *PersonaContract, agentIDs []string) error {
	if cfg == nil {
		return fmt.Errorf("persona contract: required")
	}
	var missing []string
	for _, id := range agentIDs {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if _, ok := cfg.Agents[id]; !ok {
			missing = append(missing, id)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	sort.Strings(missing)
	return fmt.Errorf("persona contract: no row for agent(s) %s", strings.Join(missing, ", "))
}

// PersonaDataMapForReader builds render variables from an agent contract row,
// resolving declarative process variants against reader when reader.Valid().
func PersonaDataMapForReader(def AgentPersonaDef, reader Reader) map[string]any {
	return map[string]any{
		"role_title": strings.TrimSpace(def.Delta.RoleTitle),
		"focus":      strings.TrimSpace(def.Delta.Focus),
		"process":    formatProcessList(resolvedProcessSteps(def, reader)),
	}
}

// resolvedProcessSteps is the process list a persona render shows for reader.
func resolvedProcessSteps(def AgentPersonaDef, reader Reader) []string {
	resolved := make([]string, 0, len(def.Delta.Process))
	for _, step := range def.Delta.Process {
		if text := resolveProcessStep(step, reader); text != "" {
			resolved = append(resolved, text)
		}
	}
	return resolved
}

func resolveProcessStep(step PersonaProcessStep, reader Reader) string {
	if len(step.Variants) == 0 {
		return strings.TrimSpace(step.Text)
	}
	if !reader.Valid() {
		return strings.TrimSpace(step.Variants[0].Text)
	}
	held := reader.Held()
	reqTools := reader.Requestable()
	webEnabled := reader.WebSearch()
	for _, v := range step.Variants {
		if v.WebSearch != nil && *v.WebSearch != webEnabled {
			continue
		}
		allReachable := !slices.ContainsFunc(v.Relations, func(name string) bool { return !reader.CanQueryTable(name) })
		for _, tool := range v.Tools {
			tool = strings.TrimSpace(tool)
			if tool == "" {
				continue
			}
			if !(held[tool] || (held["request_tools"] && slices.Contains(reqTools, tool))) {
				allReachable = false
				break
			}
		}
		if allReachable {
			return strings.TrimSpace(v.Text)
		}
	}
	return ""
}

func formatProcessList(steps []string) string {
	if len(steps) == 0 {
		return ""
	}
	var b strings.Builder
	for i, step := range steps {
		fmt.Fprintf(&b, "%d. %s\n", i+1, strings.TrimSpace(step))
	}
	return strings.TrimRight(b.String(), "\n")
}
