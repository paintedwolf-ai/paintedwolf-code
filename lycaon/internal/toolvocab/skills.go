package toolvocab

import (
	"crypto/sha256"
	"fmt"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/agentdef"
	"github.com/lycaon/lycaon/internal/prompts"
	"github.com/lycaon/lycaon/internal/sandbox"
	"github.com/lycaon/lycaon/internal/scopedstore"
	"github.com/lycaon/lycaon/internal/skills"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/internal/toolreach"
	"github.com/lycaon/lycaon/internal/toolschema"
)

// AgentSurface pairs an agent with the profile its tools come from.
type AgentSurface struct {
	AgentID   string
	ProfileID string
	Skills    skills.Selector
}

// AgentSurfaces projects agents onto their profiles and derives which profile
// plays which role. An agent naming a profile this catalog does not carry is
// skipped: ValidateAgentToolProfiles performs that check, and answering it twice
// would report it against whichever caller ran first.
func AgentSurfaces(agents []agentdef.Profile, profiles []sandbox.ToolProfile) ([]AgentSurface, Surfaces, error) {
	if len(agents) == 0 {
		return nil, Surfaces{}, fmt.Errorf("no agent profiles")
	}
	known := make(map[string]bool, len(profiles))
	for _, p := range profiles {
		known[p.ID] = true
	}
	var out []AgentSurface
	var surfaces Surfaces
	workers := map[string]bool{}
	for _, agent := range agents {
		pid := strings.TrimSpace(agent.ToolProfile)
		if !known[pid] {
			continue
		}
		out = append(out, AgentSurface{AgentID: agent.ID, ProfileID: pid, Skills: agent.Skills})
		for _, role := range agent.TopologyRoles {
			switch strings.TrimSpace(role) {
			case agentdef.TopologyRoleCoordinator:
				if surfaces.Coordinator != "" && surfaces.Coordinator != pid {
					return nil, Surfaces{}, fmt.Errorf(
						"two coordinator profiles (%q and %q) — the coordinator audience would be ambiguous",
						surfaces.Coordinator, pid)
				}
				surfaces.Coordinator = pid
			case agentdef.TopologyRoleWorker:
				workers[pid] = true
			}
		}
	}
	if surfaces.Coordinator == "" {
		return nil, Surfaces{}, fmt.Errorf("no agent declares the %s topology role", agentdef.TopologyRoleCoordinator)
	}
	for pid := range workers {
		surfaces.Workers = append(surfaces.Workers, pid)
	}
	sort.Strings(surfaces.Workers)
	sort.Slice(out, func(i, j int) bool { return out[i].AgentID < out[j].AgentID })
	return out, surfaces, nil
}

// profileHasCapabilityAliases lists the capability aliases behind
// profile_has_<alias> template facts that describe a surface capability rather
// than a single tool name.
var profileHasCapabilityAliases = map[string]bool{
	"write_tools":            true,
	"terminal_capture":       true,
	"page_controls":          true,
	"managed_secrets":        true,
	"recall_query":           true,
	"recall_held_call":       true,
	"recall_job_output":      true,
	"recall_terminal_output": true,
	"recall_scan_list":       true,
	"recall_scan_summary":    true,
	"recall_scan_findings":   true,
	"recall_scan_compare":    true,
	"recall_source_history":  true,
	"recall_worker_history":  true,
	"recall_shared_findings": true,
	"recall_workflow_review": true,
}

var profileHasIdentifier = regexp.MustCompile(`profile_has_([a-z0-9_]+)`)

// UnreachableNames returns the tool, operation, command-program, and evidence
// handle names (as "kind#") that corpus names but reachable cannot supply.
func UnreachableNames(c *Catalog, corpus string, reachable map[string]bool) []string {
	analysis := analyzeSkillText(c, corpus)
	seen := map[string]bool{}
	var out []string
	add := func(name string) {
		if !seen[name] {
			seen[name] = true
			out = append(out, name)
		}
	}
	for _, name := range analysis.toolsIn {
		if reachable[name] || toolcontract.CommandLanguageReachable(name, reachable) {
			continue
		}
		add(name)
	}
	for _, name := range analysis.hyphenForms {
		if reachable[name] || toolcontract.CommandLanguageReachable(name, reachable) {
			continue
		}
		add(name)
	}
	for _, name := range toolcontract.MutatingMixedModeInvocationsIn(corpus) {
		if !reachable[toolcontract.ReachCommandMutation] || !toolcontract.CommandLanguageReachable(name, reachable) {
			add(name)
		}
	}
	if analysis.hasEmptyHandle {
		add("#")
	}
	if len(analysis.handleTokens) > 0 {
		minted := c.mintFacts(reachable)
		for _, name := range analysis.handleTokens {
			ok, kind := minted[name]
			if (kind && !ok) || (!kind && (c.registered[name] || c.operations[name])) {
				add(name + "#")
			}
		}
	}
	sort.Strings(out)
	return out
}

// plainToolName reports whether name can appear as a template fact suffix.
func plainToolName(name string) bool {
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_':
		default:
			return false
		}
	}
	return name != "" && name[0] >= 'a' && name[0] <= 'z'
}

func (c *Catalog) profileReader(profileID string) (prompts.Reader, error) {
	prof, ok := c.profiles[strings.TrimSpace(profileID)]
	if !ok {
		return prompts.Reader{}, fmt.Errorf("unknown tool profile %q", profileID)
	}
	var visible []string
	loaded := map[string]bool{}
	for name := range c.registered {
		if c.ProfileHolds(profileID, name) {
			visible = append(visible, name)
			loaded[name] = true
		}
	}
	for name := range prof.Tools {
		name = strings.TrimSpace(name)
		if name != "" && !loaded[name] && plainToolName(name) && prof.ToolAllowed(name) {
			visible = append(visible, name)
			loaded[name] = true
		}
	}
	sort.Strings(visible)
	if prof.CommandEffects == 0 && prof.ToolAllowed("command") {
		prof.CommandEffects = toolcontract.AllCommandEffects()
	}
	return prompts.NewReader(prompts.HostFacts{
		Profiles:  []sandbox.ToolProfile{prof},
		Schemas:   c.schemas,
		RootCount: 1,
		HasGit:    true,
		WebSearch: true,
	}, prompts.TurnProjection{ProfileID: prof.ID, Offered: visible, Declared: true})
}

type skillRenderMemo struct {
	out string
	err error
}

var (
	skillRenderCache           = scopedstore.New[skillRenderMemo](256)
	readerSkillVarsCache       = scopedstore.New[map[string]any](256)
	skillOfferedForReaderCache = scopedstore.New[bool](4096)
)

// guardSuggestion names the profile_has_ fact that gates name for readers: the
// tool itself, or the dual-state tool behind a command form. Empty when no
// single fact gates it.
func guardSuggestion(c *Catalog, name string) string {
	if c.KnownName(name) {
		return name
	}
	return toolcontract.CommandFormToolOf(name)
}

// skillVocabularyProblems checks the template vocabulary a skill authors
// against the catalog (INV-SK-07): every profile_has_<name> fact must name a
// registered tool or the write_tools alias, and every any_of_tools member must
// be a registered tool. The description names no tool, because the roster that
// carries it is shared by surfaces that do not offer the skill's tools.
func skillVocabularyProblems(c *Catalog, skill skills.Skill) []string {
	var problems []string
	for _, tool := range ToolsIn(c, skill.Description) {
		problems = append(problems, fmt.Sprintf(
			"skill %q names %s in its description, which every surface's skill roster shows — "+
				"describe the procedure there and name tools in the body",
			skill.Name, tool))
	}
	texts := []string{skill.Body}
	for _, rel := range skill.MarkdownResources() {
		body, err := skill.ReadResource(rel)
		if err != nil {
			problems = append(problems, fmt.Sprintf(
				"skill %q: resource %q is unreadable, so its reachability cannot be checked: %v",
				skill.Name, rel, err))
			continue
		}
		texts = append(texts, string(body))
	}
	for _, text := range texts {
		for _, span := range ExtractInlineBackticks(text) {
			for _, seg := range SplitCommandChain(span.Span) {
				word := FirstCommandWord(seg)
				if word == "" {
					continue
				}
				candidate := word
				if strings.Contains(word, "-") {
					candidate = strings.ReplaceAll(word, "-", "_")
				}
				if err := toolcontract.RetiredUse(fmt.Sprintf("skill %q body", skill.Name), candidate); err != nil {
					problems = append(problems, err.Error())
				}
			}
		}
		for _, m := range profileHasIdentifier.FindAllStringSubmatch(text, -1) {
			name := m[1]
			if profileHasCapabilityAliases[name] || c.KnownName(name) {
				continue
			}
			problems = append(problems, fmt.Sprintf(
				"skill %q guards on profile_has_%s, which names no tool this host registers — "+
					"guard on a registered tool so the branch can resolve for some reader",
				skill.Name, name))
		}
	}
	for _, tool := range skill.AnyOfTools() {
		if c.KnownName(tool) {
			continue
		}
		problems = append(problems, fmt.Sprintf(
			"skill %q lists %q in any_of_tools, which resolves to no registered tool — "+
				"the disjunction can never be satisfied",
			skill.Name, tool))
	}
	return problems
}

// skillReachProblems renders the skill's body and resources for one selecting
// agent and reports every name the rendered copy reaches for that the agent's
// profile cannot supply.
func skillReachProblems(
	c *Catalog, agent AgentSurface, skill skills.Skill,
	held map[string]bool, vars map[string]any,
	render func(body string, vars map[string]any) (string, error),
) []string {
	var problems []string
	texts := []struct{ rel, body string }{{"", skill.Body}}
	for _, rel := range skill.MarkdownResources() {
		body, err := skill.ReadResource(rel)
		if err != nil {
			problems = append(problems, fmt.Sprintf(
				"skill %q: resource %q is unreadable, so its reachability cannot be checked: %v",
				skill.Name, rel, err))
			continue
		}
		texts = append(texts, struct{ rel, body string }{rel, string(body)})
	}
	for _, text := range texts {
		rendered, err := render(text.body, vars)
		if err != nil {
			problems = append(problems, fmt.Sprintf(
				"skill %q: %s does not render for agent %q, so reading it fails at activation: %v",
				skill.Name, relLabel(text.rel), agent.AgentID, err))
			continue
		}
		for _, name := range UnreachableNames(c, rendered, held) {
			if guard := guardSuggestion(c, name); guard != "" {
				problems = append(problems, fmt.Sprintf(
					"skill %q: %s tells its reader to call %q, but agent %q runs on profile %q, which does not hold it — "+
						"grant the tool, drop the skill from that agent, or guard the mention with {%% if profile_has_%s %%}",
					skill.Name, relLabel(text.rel), name, agent.AgentID, agent.ProfileID, guard))
				continue
			}
			problems = append(problems, fmt.Sprintf(
				"skill %q: %s tells its reader to run %q, but agent %q runs on profile %q, which cannot reach that program — "+
					"drop the skill from that agent, guard the mention on a fact the reader satisfies, or name a program every reader can reach",
				skill.Name, relLabel(text.rel), name, agent.AgentID, agent.ProfileID))
		}
	}
	return problems
}

func relLabel(rel string) string {
	if rel == "" {
		return "body"
	}
	return "resource " + rel
}

// skillRenderVariant is one alternative environment state validation renders.
type skillRenderVariant struct {
	label string
	vars  map[string]any
}

func skillRenderVarVariants(vars map[string]any) []skillRenderVariant {
	fork := func(key string, value any) map[string]any {
		variant := make(map[string]any, len(vars)+1)
		for k, v := range vars {
			variant[k] = v
		}
		variant[key] = value
		return variant
	}
	return []skillRenderVariant{
		{label: "has_git=false", vars: fork("has_git", false)},
		{label: "root_count=0", vars: fork("root_count", 0)},
		{label: "root_count=2", vars: fork("root_count", 2)},
	}
}

// ValidateSkills checks every tool and command program a stock skill names is
// reachable by every profile the skill is offered to.
func ValidateSkills(c *Catalog, agents []AgentSurface, loaded []skills.Skill) error {
	byName := make(map[string]skills.Skill, len(loaded))
	var problems []string
	for _, s := range loaded {
		byName[s.Name] = s
		if s.UserProvided {
			continue
		}
		problems = append(problems, skillVocabularyProblems(c, s)...)
	}
	offeredByProfile := map[string]bool{}
	validationRenderCache := map[string]skillRenderMemo{}
	for _, agent := range agents {
		reader, err := c.profileReader(agent.ProfileID)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		held := reader.Held()
		vars, err := prompts.SkillVars(reader)
		if err != nil {
			problems = append(problems, err.Error())
			continue
		}
		defaultKey := ""
		variants := skillRenderVarVariants(vars)
		variantKeys := make([]string, len(variants))
		memoRender := func(_ string) func(string, map[string]any) (string, error) {
			return func(body string, renderVars map[string]any) (string, error) {
				return renderSkillTextProjected(validationRenderCache, body, renderVars)
			}
		}
		seen := map[string]bool{}
		report := func(problem, label string) {
			if seen[problem] {
				return
			}
			seen[problem] = true
			if label != "" {
				problem += " [rendered with " + label + "]"
			}
			problems = append(problems, problem)
		}
		for _, name := range offeredSkills(agent.Skills, loaded) {
			skill, ok := byName[name]
			if !ok {
				problems = append(problems, fmt.Sprintf(
					"agent %q selects skill %q, which is not loaded", agent.AgentID, name))
				continue
			}
			if skill.UserProvided {
				continue
			}
			// Runtime and the contract matrix only offer a skill to readers
			// whose tools and projected schemas cover its rendered body, so
			// validation checks the same eligibility set.
			offerKey := reader.Fingerprint() + "\x00" + skill.Name + "\x00" + skill.Body
			isOffered, cachedOffer := offeredByProfile[offerKey]
			if !cachedOffer {
				isOffered = skillToolsOfferedForReaderWith(skill, reader, validationRenderCache)
				offeredByProfile[offerKey] = isOffered
			}
			if !isOffered {
				continue
			}
			for _, problem := range skillReachProblems(c, agent, skill, held, vars, memoRender(defaultKey)) {
				report(problem, "")
			}
			for i, variant := range variants {
				for _, problem := range skillReachProblems(c, agent, skill, held, variant.vars, memoRender(variantKeys[i])) {
					report(problem, variant.label)
				}
			}
		}
	}
	return joinProblems(problems)
}

func offeredSkills(sel skills.Selector, loaded []skills.Skill) []string {
	if sel.Empty() {
		return nil
	}
	if sel.All {
		out := make([]string, 0, len(loaded))
		for _, s := range loaded {
			out = append(out, s.Name)
		}
		sort.Strings(out)
		return out
	}
	out := append([]string(nil), sel.Names...)
	sort.Strings(out)
	return out
}

// StockCatalog returns the bundled stock tool vocabulary (native manifest plus
// pack tool and operation schemas).
func StockCatalog() *Catalog {
	if c := bundledStockCatalog(); c != nil {
		return c
	}
	return fallbackStockCatalog()
}

// bundledStockCatalog builds the full stock vocabulary from the bundled
// configuration tree, so the gate recognizes tool names without a device
// catalog: NewCatalog merges the native manifest with the pack's tool and
// operation schemas.
var bundledStockCatalog = sync.OnceValue(func() *Catalog {
	schemas, err := toolschema.LoadBundled()
	if err != nil {
		return nil
	}
	c, err := NewCatalog(schemas, []sandbox.ToolProfile{{ID: "stock"}}, Provenance{})
	if err != nil {
		return nil
	}
	return c
})

// fallbackStockCatalog is the host-produced vocabulary for processes with no
// active pack set: host tools and command-language operations only.
var fallbackStockCatalog = sync.OnceValue(func() *Catalog {
	c, _ := NewCatalog(&toolschema.Config{}, []sandbox.ToolProfile{{ID: "stock"}}, Provenance{})
	return c
})

// SkillToolsOfferedForReader reports whether reader's offered tools and
// projected schemas cover sk's rendered body, host_resources, and any_of_tools.
func SkillToolsOfferedForReader(sk skills.Skill, reader prompts.Reader) bool {
	return skillToolsOfferedForReaderWith(sk, reader, nil)
}

// A non-nil localCache keeps one validation pass's renders out of the
// process-wide cache.
func skillToolsOfferedForReaderWith(sk skills.Skill, reader prompts.Reader, localCache map[string]skillRenderMemo) bool {
	if sk.UserProvided {
		return true
	}
	if !reader.Valid() {
		return false
	}
	fp := reader.Fingerprint()
	var memoKey string
	if fp != "" {
		h := sha256.New()
		h.Write([]byte(fp))
		h.Write([]byte{0})
		h.Write([]byte(sk.Name))
		h.Write([]byte{0})
		h.Write([]byte(sk.Description))
		h.Write([]byte{0})
		h.Write([]byte(sk.Metadata["host_resources"]))
		h.Write([]byte{0})
		h.Write([]byte(sk.Metadata["paintedwolf.any_of_tools"]))
		h.Write([]byte{0})
		h.Write([]byte(sk.Body))
		memoKey = string(h.Sum(nil))
		if cached, ok := skillOfferedForReaderCache.Load(memoKey); ok {
			return cached
		}
	}
	var (
		vars map[string]any
		err  error
	)
	if fp != "" {
		if cachedVars, ok := readerSkillVarsCache.Load(fp); ok {
			vars = cachedVars
		} else {
			vars, err = prompts.SkillVars(reader)
			if err == nil {
				readerSkillVarsCache.Store(fp, vars)
			}
		}
	} else {
		vars, err = prompts.SkillVars(reader)
	}
	if err != nil {
		return false
	}
	c := StockCatalog()
	if c == nil {
		return true
	}
	// A host_resources skill needs a tool accepting the field; decide that
	// before rendering, so an unoffered skill never renders for this reader.
	if strings.TrimSpace(sk.Metadata["host_resources"]) != "" {
		if hostResTools, _ := vars["runner_host_resources_tools"].([]string); len(hostResTools) == 0 {
			if memoKey != "" {
				skillOfferedForReaderCache.Store(memoKey, false)
			}
			return false
		}
	}
	offered := reader.Held()
	reachable := reader.Reachable()
	anyOf := sk.AnyOfTools()
	rendered, renderErr := renderSkillTextProjected(localCache, sk.Body, vars)
	if renderErr != nil {
		rendered = sk.Body
	}
	res := evalSkillRenderedReach(c, sk, offered, reachable, reader.Requestable(), anyOf, rendered)
	if memoKey != "" {
		skillOfferedForReaderCache.Store(memoKey, res)
	}
	return res
}

func evalSkillRenderedReach(
	c *Catalog,
	sk skills.Skill,
	offered map[string]bool,
	reachable map[string]bool,
	requestable []string,
	anyOf []string,
	rendered string,
) bool {
	checkText := rendered
	if desc := strings.TrimSpace(sk.Description); desc != "" {
		checkText = desc + "\n" + rendered
	}
	analysis := analyzeSkillText(c, checkText)
	if offered[toolreach.LoaderTool] && len(requestable) > 0 {
		for _, call := range UnheldCalls(c, checkText, offered, requestable) {
			if !slices.Contains(anyOf, call.Tool) {
				return false
			}
		}
		if !offered[toolreach.ProgramTool] && slices.Contains(requestable, toolreach.ProgramTool) &&
			!slices.Contains(anyOf, toolreach.ProgramTool) &&
			strings.TrimSpace(sk.Metadata["authoring_reference"]) != "true" {
			if analysis.hasUnloadedCmdSpans {
				return false
			}
		}
	}
	for _, name := range analysis.toolsIn {
		if reachable[name] || toolcontract.CommandLanguageReachable(name, reachable) {
			continue
		}
		if !slices.Contains(anyOf, name) {
			return false
		}
	}
	for _, name := range analysis.hyphenForms {
		if reachable[name] || toolcontract.CommandLanguageReachable(name, reachable) {
			continue
		}
		if !slices.Contains(anyOf, name) {
			return false
		}
	}
	for _, name := range toolcontract.MutatingMixedModeInvocationsIn(checkText) {
		if (!reachable[toolcontract.ReachCommandMutation] || !toolcontract.CommandLanguageReachable(name, reachable)) &&
			!slices.Contains(anyOf, name) {
			return false
		}
	}
	if analysis.hasEmptyHandle && !slices.Contains(anyOf, "#") {
		return false
	}
	if len(analysis.handleTokens) > 0 {
		minted := c.mintFacts(reachable)
		for _, name := range analysis.handleTokens {
			ok, kind := minted[name]
			if (kind && !ok) || (!kind && (c.registered[name] || c.operations[name])) {
				if !slices.Contains(anyOf, name+"#") {
					return false
				}
			}
		}
	}
	if len(anyOf) == 0 {
		return true
	}
	for _, tool := range anyOf {
		if offered[tool] {
			return true
		}
	}
	if offered[toolreach.LoaderTool] && len(requestable) > 0 {
		unheld := UnheldCalls(c, checkText, offered, requestable)
		for _, tool := range anyOf {
			if !slices.Contains(requestable, tool) {
				continue
			}
			if slices.ContainsFunc(unheld, func(call Call) bool { return call.Tool == tool }) {
				continue
			}
			if tool == toolreach.ProgramTool {
				if deferredCommandLoadedBeforeUse(c, checkText) {
					return true
				}
				continue
			}
			for _, calls := range analysis.blockCalls {
				if LoadedBefore(c, calls, tool, len(checkText)+1) {
					return true
				}
			}
		}
	}
	return false
}

// deferredCommandLoadedBeforeUse reports whether text loads command via
// request_tools before any executable command span appears in document order.
func deferredCommandLoadedBeforeUse(c *Catalog, text string) bool {
	loaded := false
	for _, b := range Blocks(text) {
		if loaded {
			break
		}
		calls := Calls(c, b.Text)
		for _, bs := range ExtractInlineBackticks(b.Text) {
			if len(CommandSegmentsInSpan(bs.Span)) == 0 {
				continue
			}
			if !LoadedBefore(c, calls, toolreach.ProgramTool, bs.Start) {
				return false
			}
		}
		if LoadedBefore(c, calls, toolreach.ProgramTool, len(b.Text)+1) {
			loaded = true
		}
	}
	return loaded
}
