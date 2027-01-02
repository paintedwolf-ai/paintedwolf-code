package oar

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/lycaon/lycaon/internal/anchorcatalog"
	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/guidance"
	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/oarcore"
)

// Author-check result codes are stable rule-test outcomes.
const (
	RuleCheckOK               = ""
	RuleCheckLoadError        = "load_error"
	RuleCheckSchemaInvalid    = "schema_invalid"
	RuleCheckConditionInvalid = "condition_invalid"
	RuleCheckScenarioMismatch = "scenario_mismatch"
)

// RuleCheckResult is one rule's author-check outcome. Rules and their
// conformance fixtures are checked together: a rule that loads but whose own
// fixtures disagree with it is still a failing rule.
type RuleCheckResult struct {
	RuleID    string `json:"rule_id"`
	Path      string `json:"path"`
	Code      string `json:"code"`
	Detail    string `json:"detail,omitempty"`
	Scenarios int    `json:"scenarios"`
}

// OK reports whether the rule passed every check.
func (r RuleCheckResult) OK() bool { return r.Code == RuleCheckOK }

// RuleCheckOptions configures CheckRuleFiles.
type RuleCheckOptions struct {
	// SchemaDir holds oar.schema.json and its siblings.
	SchemaDir string
	// AnchorCatalogPath is the host anchor catalog a rule must use.
	AnchorCatalogPath string
	// EffectiveCatalog, when non-nil, validates resolved policy rules from
	// that catalog instead of bare on-disk policy directories. Any paths
	// passed alongside it still contribute conformance fixtures.
	EffectiveCatalog *extpacks.EffectiveCatalog
}

type admittedRule struct {
	rule     *Rule
	fallback string
}

func installRuleCheckCatalogs(opts RuleCheckOptions) error {
	if catalog := strings.TrimSpace(opts.AnchorCatalogPath); catalog != "" {
		if err := anchorcatalog.InstallFile(catalog); err != nil {
			return fmt.Errorf("install anchor catalog: %w", err)
		}
	} else if err := anchorcatalog.InstallBundled(); err != nil {
		return fmt.Errorf("install bundled anchor catalog: %w", err)
	}
	return InstallEngineDeclarationBundled(strings.TrimSpace(opts.SchemaDir))
}

// CheckRuleFiles validates rule documents and runs the conformance fixtures
// that sit beside them. Paths may be rule files, directories of rules (a pack's
// policy/ tree), or conformance fixture JSON. A directory is also searched for
// a sibling conformance/ directory of fixtures. When opts.EffectiveCatalog is
// set, policy rules are admitted from that resolved catalog while bare-file
// admission remains strictly separated.
//
// The result set is one row per rule plus one row per fixture that names a
// rule no checked file provided.
func CheckRuleFiles(ctx context.Context, paths []string, opts RuleCheckOptions) ([]RuleCheckResult, error) {
	if opts.EffectiveCatalog == nil && len(paths) == 0 {
		return nil, fmt.Errorf("no rule paths given")
	}
	// Install the catalog before loading rules.
	if err := installRuleCheckCatalogs(opts); err != nil {
		return nil, err
	}
	var (
		ruleDirs     []ruleCheckDir
		fixtureFiles []fixtureFileRef
		err          error
	)
	if len(paths) > 0 {
		ruleDirs, fixtureFiles, err = classifyRulePaths(paths)
		if err != nil {
			return nil, err
		}
	}

	loader, err := NewLoader(opts.SchemaDir)
	if err != nil {
		return nil, fmt.Errorf("oar loader: %w", err)
	}
	runner, err := NewHostConformanceRunner(opts.SchemaDir, InstalledEngineDeclaration())
	if err != nil {
		return nil, fmt.Errorf("conformance runner: %w", err)
	}

	fixtures, err := loadRuleCheckFixtures(fixtureFiles)
	if err != nil {
		return nil, err
	}

	admitted, neighbours, out, err := loadRuleCheckAdmitted(loader, opts, ruleDirs)
	if err != nil {
		return nil, err
	}

	// Standalone fixture mode: no rules were admitted (only .json fixtures were
	// passed), so run the generic fixture corpus as-is.
	if len(admitted) == 0 && len(ruleDirs) == 0 && opts.EffectiveCatalog == nil {
		return runStandaloneFixtures(ctx, runner, fixtures), nil
	}

	fixturesByRule, bindErrors, err := bindRuleCheckFixtures(admitted, neighbours, fixtures)
	if err != nil {
		return nil, err
	}
	out = append(out, bindErrors...)

	for _, item := range admitted {
		out = append(out, checkAdmittedRule(ctx, runner, item, fixturesByRule[item.rule]))
	}

	sortRuleCheckResults(out)
	return out, nil
}

func loadRuleCheckFixtures(fixtureFiles []fixtureFileRef) ([]fixtureEntry, error) {
	var fixtures []fixtureEntry
	var rawFixtures []ConformanceFixture
	for _, ref := range fixtureFiles {
		fxs, err := loadFixtureFile(ref.path)
		if err != nil {
			return nil, err
		}
		for _, fx := range fxs {
			fixtures = append(fixtures, fixtureEntry{path: ref.path, explicit: ref.explicit, fx: fx})
			rawFixtures = append(rawFixtures, fx)
		}
	}
	if err := ValidateUniqueFixtureIDs(rawFixtures); err != nil {
		return nil, err
	}
	return fixtures, nil
}

// ruleNeighbours is what lies beside the rule files an author named: the rules
// that compile, and the fixtures that may belong to a rule that does not.
type ruleNeighbours struct {
	rules          []*Rule
	brokenFixtures map[string]bool
}

func loadRuleCheckAdmitted(loader *Loader, opts RuleCheckOptions, ruleDirs []ruleCheckDir) ([]admittedRule, ruleNeighbours, []RuleCheckResult, error) {
	var out []RuleCheckResult
	var admitted []admittedRule
	neighbours := ruleNeighbours{brokenFixtures: map[string]bool{}}
	if opts.EffectiveCatalog != nil {
		rs, err := loader.LoadEffectivePolicyWithCatalog(opts.EffectiveCatalog)
		if err != nil {
			return nil, neighbours, nil, fmt.Errorf("load effective policy: %w", err)
		}
		for _, rule := range rs.All() {
			admitted = append(admitted, admittedRule{rule: rule, fallback: rule.Source})
		}
		return admitted, neighbours, out, nil
	}
	for _, dir := range ruleDirs {
		if len(dir.files) > 0 {
			rules, failed := loadNamedRules(loader, dir, &neighbours)
			admitted = append(admitted, rules...)
			out = append(out, failed...)
			continue
		}
		rs, err := loader.LoadDir(extpacks.OnDisk(dir.dir))
		if err != nil {
			out = append(out, loadErrorResults(dir.label, err)...)
			continue
		}
		for _, rule := range rs.All() {
			admitted = append(admitted, admittedRule{rule: rule, fallback: dir.label})
		}
	}
	for _, dir := range ruleDirs {
		if len(dir.files) == 0 {
			for _, path := range discoverFixtureFiles(dir.dir) {
				delete(neighbours.brokenFixtures, path)
			}
		}
	}
	return admitted, neighbours, out, nil
}

// loadNamedRules loads each named file of dir by itself. The other files of the
// directory only supply the rules that a named one refers to; what is wrong
// with them is reported when the author checks the directory.
func loadNamedRules(loader *Loader, dir ruleCheckDir, neighbours *ruleNeighbours) ([]admittedRule, []RuleCheckResult) {
	var out []RuleCheckResult
	var admitted []admittedRule
	var named []*Rule
	var hints []*oarcore.Hint
	for _, file := range slices.Sorted(maps.Keys(dir.files)) {
		rs, err := loader.compileFile(extpacks.OnDisk(file))
		if err != nil {
			out = append(out, loadErrorResults(file, err)...)
			continue
		}
		if rs.Len() == 0 {
			out = append(out, RuleCheckResult{
				Path:   file,
				Code:   RuleCheckLoadError,
				Detail: "named rule file produced no rule",
			})
		}
		for _, rule := range rs.All() {
			named = append(named, rule)
			admitted = append(admitted, admittedRule{rule: rule, fallback: file})
		}
		hints = append(hints, rs.hints...)
	}

	files, err := hintregistry.Files(extpacks.OnDisk(dir.dir))
	broken := err != nil
	var beside []*Rule
	for _, file := range files {
		if dir.files[normalizeCheckPath(file.String())] {
			continue
		}
		rs, err := loader.compileFile(file)
		if err != nil {
			broken = true
			continue
		}
		beside = append(beside, rs.All()...)
	}
	neighbours.rules = append(neighbours.rules, beside...)
	if broken {
		for _, path := range discoverFixtureFiles(dir.dir) {
			neighbours.brokenFixtures[path] = true
		}
	}

	set := NewRuleSet(append(named, linkableNeighbours(named, beside)...))
	set.setHints(hints)
	if _, err := linkRuleSet(set); err != nil {
		return nil, append(out, loadErrorResults(dir.label, err)...)
	}
	return admitted, out
}

// linkableNeighbours returns the rules of beside that can join named in one
// rule set: those that repeat no identity and whose own references resolve.
func linkableNeighbours(named, beside []*Rule) []*Rule {
	known := make(map[string]bool, len(named)+len(beside))
	for _, rule := range named {
		known[rule.Qualified()] = true
	}
	var kept []*Rule
	for _, rule := range beside {
		if !known[rule.Qualified()] {
			known[rule.Qualified()] = true
			kept = append(kept, rule)
		}
	}
	for {
		before := len(kept)
		kept = slices.DeleteFunc(kept, func(rule *Rule) bool {
			for _, ref := range ruleReferences(rule) {
				if !known[ref] {
					delete(known, rule.Qualified())
					return true
				}
			}
			return false
		})
		if len(kept) == before {
			return kept
		}
	}
}

// ruleReferences are the identities that rule needs in its rule set.
func ruleReferences(rule *Rule) []string {
	var refs []string
	if want := errorSubstitute(rule); want != "" {
		refs = append(refs, want)
	}
	if rule.document != nil {
		for _, id := range rule.document.CounterReads {
			refs = append(refs, oarcore.Identity(rule.Namespace, id))
		}
	}
	return refs
}

func runStandaloneFixtures(ctx context.Context, runner *ConformanceRunner, fixtures []fixtureEntry) []RuleCheckResult {
	out := make([]RuleCheckResult, 0, len(fixtures))
	for _, entry := range fixtures {
		res := RuleCheckResult{
			RuleID:    fixtureRuleID(entry.fx),
			Path:      fixtureName(entry.fx),
			Scenarios: 1,
		}
		if err := runner.RunFixture(ctx, entry.fx); err != nil {
			res.Code = RuleCheckScenarioMismatch
			res.Detail = err.Error()
		}
		out = append(out, res)
	}
	sortRuleCheckResults(out)
	return out
}

func bindRuleCheckFixtures(admitted []admittedRule, neighbours ruleNeighbours, fixtures []fixtureEntry) (map[*Rule][]ConformanceFixture, []RuleCheckResult, error) {
	admittedRules := make([]*Rule, 0, len(admitted))
	for _, item := range admitted {
		admittedRules = append(admittedRules, item.rule)
	}
	idx, err := NewAdmittedRuleIndex(admittedRules)
	if err != nil {
		return nil, nil, err
	}
	// A neighbour that repeats an identity adds nothing to the index.
	corpus := slices.Clone(admittedRules)
	seen := make(map[string]bool, len(admittedRules)+len(neighbours.rules))
	for _, rule := range admittedRules {
		seen[rule.Qualified()] = true
	}
	for _, rule := range neighbours.rules {
		if !seen[rule.Qualified()] {
			seen[rule.Qualified()] = true
			corpus = append(corpus, rule)
		}
	}
	corpusIdx, err := NewAdmittedRuleIndex(corpus)
	if err != nil {
		return nil, nil, err
	}

	fixturesByRule := map[*Rule][]ConformanceFixture{}
	var bindErrors []RuleCheckResult
	for _, entry := range fixtures {
		bound, rules, bindErr := idx.BindFixture(entry.fx)
		if bindErr != nil {
			if !entry.explicit && fixtureTargetsNeighbour(entry.fx, idx, corpusIdx, neighbours.brokenFixtures[entry.path]) {
				continue
			}
			bindErrors = append(bindErrors, RuleCheckResult{
				RuleID:    fixtureRuleID(entry.fx),
				Path:      fixtureName(entry.fx),
				Code:      RuleCheckScenarioMismatch,
				Detail:    bindErr.Error(),
				Scenarios: 1,
			})
			continue
		}
		fixturesByRule[rules[0]] = append(fixturesByRule[rules[0]], bound)
	}
	return fixturesByRule, bindErrors, nil
}

func checkAdmittedRule(ctx context.Context, runner *ConformanceRunner, item admittedRule, fixtures []ConformanceFixture) RuleCheckResult {
	rule := item.rule
	res := RuleCheckResult{RuleID: rule.ID, Path: ruleSourcePath(rule, item.fallback)}
	// A literal outside a fact's declared values never matches, so the
	// rule would load and silently never fire.
	if err := ValidateConditionFactValues(rule.When, nil); err != nil {
		res.Code = RuleCheckConditionInvalid
		res.Detail = err.Error()
		return res
	}
	for _, fx := range fixtures {
		res.Scenarios++
		if err := runner.RunFixture(ctx, fx); err != nil {
			res.Code = RuleCheckScenarioMismatch
			res.Detail = fmt.Sprintf("%s: %v", fixtureName(fx), err)
			break
		}
	}
	// Scenarios are the copy contract: render this Code with
	// these vars and it says these things.
	if res.Code == "" {
		rendered, mismatch := checkRenderScenarios(ctx, rule)
		res.Scenarios += rendered
		if mismatch != "" {
			res.Code = RuleCheckScenarioMismatch
			res.Detail = mismatch
		}
	}
	return res
}

func sortRuleCheckResults(out []RuleCheckResult) {
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].RuleID != out[j].RuleID {
			return out[i].RuleID < out[j].RuleID
		}
		return out[i].Path < out[j].Path
	})
}

type fixtureFileRef struct {
	path     string
	explicit bool
}

type fixtureEntry struct {
	path     string
	explicit bool
	fx       ConformanceFixture
}

// fixtureTargetsNeighbour reports whether fx tests only rules the author did not
// select. Beside a broken neighbour, a rule that is not known may be its rule.
func fixtureTargetsNeighbour(fx ConformanceFixture, admitted, corpus *AdmittedRuleIndex, brokenNeighbour bool) bool {
	refs, err := FixtureRuleRefs(fx)
	if err != nil || len(refs) == 0 {
		return false
	}
	for _, ref := range refs {
		if _, err := corpus.resolve(ref); err != nil && !brokenNeighbour {
			return false
		}
		if _, err := admitted.resolve(ref); err == nil {
			// Fixture references at least one selected rule alongside an
			// unselected sibling; do not silently skip it.
			return false
		}
	}
	return true
}

// ruleCheckDir is one directory of rule documents, optionally narrowed to the
// specific files the author named.
type ruleCheckDir struct {
	dir   string
	label string
	files map[string]bool
}

func classifyRulePaths(paths []string) ([]ruleCheckDir, []fixtureFileRef, error) {
	var dirs []ruleCheckDir
	var fixtures []fixtureFileRef
	dirIndex := map[string]int{}
	for _, raw := range paths {
		path := strings.TrimSpace(raw)
		if path == "" {
			continue
		}
		info, err := os.Stat(path)
		if err != nil {
			return nil, nil, fmt.Errorf("%s: %w", path, err)
		}
		if info.IsDir() {
			cleanDir := normalizeCheckPath(path)
			if i, exists := dirIndex[cleanDir]; exists {
				// Whole directory selection subsumes any prior file selections.
				dirs[i].files = nil
				dirs[i].label = path
			} else {
				dirIndex[cleanDir] = len(dirs)
				dirs = append(dirs, ruleCheckDir{dir: cleanDir, label: path})
			}
			for _, f := range discoverFixtureFiles(cleanDir) {
				fixtures = append(fixtures, fixtureFileRef{path: f, explicit: false})
			}
			continue
		}
		switch strings.ToLower(filepath.Ext(path)) {
		case ".json":
			fixtures = append(fixtures, fixtureFileRef{path: path, explicit: true})
		case ".yaml", ".yml":
			cleanDir := normalizeCheckPath(filepath.Dir(path))
			cleanFile := normalizeCheckPath(path)
			if i, exists := dirIndex[cleanDir]; exists {
				if dirs[i].files != nil {
					dirs[i].files[cleanFile] = true
				}
			} else {
				dirIndex[cleanDir] = len(dirs)
				dirs = append(dirs, ruleCheckDir{
					dir:   cleanDir,
					label: path,
					files: map[string]bool{cleanFile: true},
				})
			}
			for _, f := range discoverFixtureFiles(cleanDir) {
				fixtures = append(fixtures, fixtureFileRef{path: f, explicit: false})
			}
		default:
			return nil, nil, fmt.Errorf("%s: not a rule document or conformance fixture", path)
		}
	}
	if len(dirs) == 0 && len(fixtures) == 0 {
		return nil, nil, fmt.Errorf("no rule documents or fixtures found")
	}
	return dirs, dedupeFixtureFiles(fixtures), nil
}

// discoverFixtureFiles finds the conformance fixtures a pack ships beside its
// rules: <dir>/conformance and <dir>/../conformance.
func discoverFixtureFiles(dir string) []string {
	var out []string
	for _, candidate := range []string{
		filepath.Join(dir, "conformance"),
		filepath.Join(filepath.Dir(dir), "conformance"),
	} {
		ents, err := os.ReadDir(candidate)
		if err != nil {
			continue
		}
		for _, ent := range ents {
			if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".json") {
				continue
			}
			out = append(out, filepath.Join(candidate, ent.Name()))
		}
	}
	return out
}

func normalizeCheckPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return filepath.Clean(p)
}

func dedupeFixtureFiles(in []fixtureFileRef) []fixtureFileRef {
	byPath := make(map[string]bool, len(in))
	for _, ref := range in {
		clean := normalizeCheckPath(ref.path)
		byPath[clean] = byPath[clean] || ref.explicit
	}
	paths := make([]string, 0, len(byPath))
	for p := range byPath {
		paths = append(paths, p)
	}
	sort.Strings(paths)
	out := make([]fixtureFileRef, 0, len(paths))
	for _, p := range paths {
		out = append(out, fixtureFileRef{path: p, explicit: byPath[p]})
	}
	return out
}

// loadErrorResults turns a load failure into one row per broken rule document.
// The loader reports every bad file in one error; label names what was loaded
// when the error names no document.
func loadErrorResults(label string, err error) []RuleCheckResult {
	var out []RuleCheckResult
	for _, entry := range splitLoadErrorEntries(err.Error()) {
		path, detail := entry, entry
		if i := strings.Index(entry, ": "); i > 0 {
			path, detail = entry[:i], entry[i+2:]
		}
		fields := strings.Fields(path)
		ruleID := ""
		if len(fields) > 1 {
			ruleID = fields[len(fields)-1]
			path = strings.Join(fields[:len(fields)-1], " ")
		}
		out = append(out, RuleCheckResult{
			RuleID: ruleID,
			Path:   path,
			Code:   classifyLoadError(detail),
			Detail: detail,
		})
	}
	if len(out) == 0 {
		out = append(out, RuleCheckResult{
			Path:   label,
			Code:   classifyLoadError(err.Error()),
			Detail: err.Error(),
		})
	}
	return out
}

// splitLoadErrorEntries groups a joined load error by document.
func splitLoadErrorEntries(msg string) []string {
	var entries []string
	for _, line := range strings.Split(msg, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || trimmed == "oar load:" {
			continue
		}
		if startsLoadErrorEntry(trimmed) || len(entries) == 0 {
			entries = append(entries, trimmed)
			continue
		}
		entries[len(entries)-1] += "\n" + trimmed
	}
	return entries
}

func startsLoadErrorEntry(line string) bool {
	head := line
	if i := strings.IndexAny(head, " :"); i > 0 {
		head = head[:i]
	}
	ext := strings.ToLower(filepath.Ext(head))
	return ext == ".yaml" || ext == ".yml"
}

const (
	schemaInstanceErrorMarker = "schema instance"
	whenClauseErrorMarker     = "when \""
)

// classifyLoadError maps loader detail to an author-check code.
func classifyLoadError(msg string) string {
	switch {
	case strings.Contains(msg, "oar.schema.json"), strings.Contains(msg, schemaInstanceErrorMarker):
		return RuleCheckSchemaInvalid
	case strings.Contains(msg, whenClauseErrorMarker):
		return RuleCheckConditionInvalid
	default:
		return RuleCheckLoadError
	}
}

// loadFixtureFile reads one conformance fixture file, accepting either a single
// fixture object or a JSON array of them.
func loadFixtureFile(path string) ([]ConformanceFixture, error) {
	raw, err := os.ReadFile(path) // #nosec G304 -- author-supplied fixture path
	if err != nil {
		return nil, err
	}
	trimmed := strings.TrimSpace(string(raw))
	if strings.HasPrefix(trimmed, "[") {
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		list := make([]ConformanceFixture, 0, len(items))
		for i, item := range items {
			fx, err := decodeFixture(item)
			if err != nil {
				return nil, fmt.Errorf("%s[%d]: %w", path, i, err)
			}
			if strings.TrimSpace(fx.ID) == "" {
				fx.ID = fmt.Sprintf("%s[%d]", filepath.Base(path), i)
			}
			list = append(list, fx)
		}
		return list, nil
	}
	fx, err := decodeFixture(raw)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if strings.TrimSpace(fx.ID) == "" {
		fx.ID = strings.TrimSuffix(filepath.Base(path), ".json")
	}
	return []ConformanceFixture{fx}, nil
}

// fixtureRuleID reads the primary rule id out of a fixture's rule field.
func fixtureRuleID(fx ConformanceFixture) string {
	refs, err := FixtureRuleRefs(fx)
	if err == nil && len(refs) > 0 {
		return refs[0].ID
	}
	var doc struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(fx.Rule, &doc); err != nil {
		return ""
	}
	return strings.TrimSpace(doc.ID)
}

func fixtureName(fx ConformanceFixture) string {
	if name := strings.TrimSpace(fx.ID); name != "" {
		return name
	}
	return "(unnamed fixture)"
}

func ruleSourcePath(r *Rule, fallback string) string {
	if r != nil && strings.TrimSpace(r.Source) != "" {
		return r.Source
	}
	return fallback
}

// checkRenderScenarios renders the rule's copy for each scenario it declares
// through the host's own reject block, and reports how many ran plus the first
// mismatch.
func checkRenderScenarios(ctx context.Context, rule *Rule) (ran int, mismatch string) {
	if len(rule.Scenarios) == 0 {
		return 0, ""
	}
	entry := hintEntryForRule(rule)
	formatter := guidance.NewStaticRejectFormatter(&guidance.HintConfig{
		HintCodes: map[string]guidance.HintEntry{rule.ID: entry},
	})
	for _, sc := range rule.Scenarios {
		ran++
		body, err := formatter.Format(ctx, rule.ID, guidance.ScenarioVars(entry, sc))
		if err != nil {
			return ran, fmt.Sprintf("scenario %q: %v", sc.ID, err)
		}
		for _, want := range sc.ExpectContains {
			if !strings.Contains(body, want) {
				return ran, fmt.Sprintf("scenario %q: rendered copy does not contain %q", sc.ID, want)
			}
		}
	}
	return ran, ""
}

// hintEntryForRule projects a rule onto the copy fields the formatter reads.
func hintEntryForRule(rule *Rule) guidance.HintEntry {
	return guidance.HintEntry{
		Emit:    rule.Emit,
		Effect:  string(rule.Effect),
		Anchor:  rule.Anchor,
		Tools:   rule.Tools(),
		What:    rule.Copy.What,
		Cause:   rule.Copy.Cause,
		Why:     rule.Copy.Why,
		Fix:     rule.Copy.Fix,
		Instead: rule.Copy.Instead,
		Reasons: rule.Reasons,
	}
}
