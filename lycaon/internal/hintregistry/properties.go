package hintregistry

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"weak"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/toolcontract"
	"github.com/lycaon/lycaon/pkg/api"
)

// Properties is the host behaviour one policy code declares. An OAR document
// carries the keys under x-paintedwolf- names; a copy-only unit under plain
// names. Every reader of these properties reaches them through this type.
type Properties struct {
	// PrerequisiteTool is the tool whose completed call clears this code's
	// rejection, so the rejected call can be retried.
	PrerequisiteTool string
	// Families are the declared code families; Family lists the closed set.
	Families []Family
	// UIVisibility is the result visibility the code's declared category,
	// severity and emit channel imply in the policy vocabulary.
	UIVisibility api.ToolResultUiVisibility
}

// Family names a group of codes that host code treats alike.
type Family string

// Code families. A code joins one by declaring it.
const (
	// FamilyInvalidArguments: the call's arguments failed the tool's schema.
	FamilyInvalidArguments Family = "invalid_arguments"
	// FamilyUndecodedArguments: the arguments never decoded, so only the raw
	// payload identifies the attempt.
	FamilyUndecodedArguments Family = "undecoded_arguments"
	// FamilyRepeatedCall: the call repeated an earlier rejected attempt.
	FamilyRepeatedCall Family = "repeated_call"
	// FamilyCitationsRequired: a closeout cited nothing although the ledger
	// holds observations.
	FamilyCitationsRequired Family = "citations_required"
	// FamilyCitationRepair: a closeout refusal the next attempt repairs by
	// correcting its citations.
	FamilyCitationRepair Family = "citation_repair"
	// FamilyReportDocument: a closeout refusal of the run report's document
	// fields.
	FamilyReportDocument Family = "report_document"
	// FamilyFatalReportDefect: a report defect that invalidates the report.
	FamilyFatalReportDefect Family = "fatal_report_defect"
	// FamilyPresentation: a closeout refusal of how the body presents
	// artifacts, repaired by sending the body back.
	FamilyPresentation Family = "presentation"
	// FamilyGroundingFriction: withholding a mid-turn note spends grounding
	// friction.
	FamilyGroundingFriction Family = "grounding_friction"
	// FamilyHostBlock: a code whose `Code:` line marks host-written block text.
	FamilyHostBlock Family = "host_block"
	// FamilyProgressSnapshot: a progress rejection that carries the checklist
	// snapshot it was judged against.
	FamilyProgressSnapshot Family = "progress_snapshot"
	// FamilySandboxPostInvoke: a code whose copy reads the post-invoke
	// sandbox and transport observation.
	FamilySandboxPostInvoke Family = "sandbox_post_invoke"
	// FamilyVerdictRepairable: a refused verdict the reviewer repairs by
	// submitting it again.
	FamilyVerdictRepairable Family = "verdict_repairable"
	// FamilyPeerShared: a rejection sibling workers are told about so they do
	// not repeat it.
	FamilyPeerShared Family = "peer_shared"
	// FamilyPathNotFound: the call named a project path that does not exist.
	FamilyPathNotFound Family = "path_not_found"
	// FamilySpecPosture: a refusal from the spec posture gate.
	FamilySpecPosture Family = "spec_posture"
)

var families = []Family{
	FamilyInvalidArguments, FamilyUndecodedArguments, FamilyRepeatedCall,
	FamilyCitationsRequired, FamilyCitationRepair, FamilyReportDocument,
	FamilyFatalReportDefect, FamilyPresentation, FamilyGroundingFriction,
	FamilyHostBlock, FamilyProgressSnapshot, FamilySandboxPostInvoke,
	FamilyVerdictRepairable, FamilyPeerShared, FamilyPathNotFound,
	FamilySpecPosture,
}

// Has reports whether p declares family.
func (p Properties) Has(family Family) bool {
	return slices.Contains(p.Families, family)
}

type propertyKeys struct {
	SpecVersion          string   `yaml:"spec_version"`
	PrerequisiteTool     string   `yaml:"x-paintedwolf-prerequisite-tool"`
	Families             []Family `yaml:"x-paintedwolf-families"`
	FlatPrerequisiteTool string   `yaml:"prerequisite_tool"`
	FlatFamilies         []Family `yaml:"families"`
	Category             string   `yaml:"x-paintedwolf-category"`
	Severity             string   `yaml:"severity"`
	Emit                 string   `yaml:"x-paintedwolf-emit"`
	FlatCategory         string   `yaml:"category"`
	FlatEmit             string   `yaml:"emit"`
}

// decodeProperties reads and validates one flat policy body's properties.
func decodeProperties(body []byte) (Properties, error) {
	var keys propertyKeys
	if err := yaml.Unmarshal(body, &keys); err != nil {
		return Properties{}, err
	}
	props := Properties{PrerequisiteTool: keys.FlatPrerequisiteTool, Families: keys.FlatFamilies}
	meta := Metadata{Category: keys.FlatCategory, Severity: keys.Severity, Emit: keys.FlatEmit}
	if strings.TrimSpace(keys.SpecVersion) != "" {
		props = Properties{PrerequisiteTool: keys.PrerequisiteTool, Families: keys.Families}
		meta = Metadata{Category: keys.Category, Severity: keys.Severity, Emit: keys.Emit}
	}
	vocabulary, err := LoadVocabulary()
	if err != nil {
		return Properties{}, err
	}
	if props.UIVisibility, err = vocabulary.Visibility(meta); err != nil {
		return Properties{}, err
	}
	props.PrerequisiteTool = strings.TrimSpace(props.PrerequisiteTool)
	if tool := props.PrerequisiteTool; tool != "" {
		if _, retired := toolcontract.Retired(tool); retired {
			return Properties{}, fmt.Errorf("prerequisite tool %q is retired", tool)
		}
		if _, ok := toolcontract.Lookup(tool); !ok {
			return Properties{}, fmt.Errorf("prerequisite tool %q has no tool contract", tool)
		}
	}
	for _, family := range props.Families {
		if !slices.Contains(families, family) {
			return Properties{}, fmt.Errorf("unknown code family %q", family)
		}
	}
	return props, nil
}

var (
	propertiesMu    sync.Mutex
	propertiesCache = map[weak.Pointer[extpacks.EffectiveCatalog]]map[string]Properties{}
)

// EffectiveProperties returns every policy code's declared properties from the
// process catalog.
func EffectiveProperties() (map[string]Properties, error) {
	all, err := effectiveProperties()
	return maps.Clone(all), err
}

func effectiveProperties() (map[string]Properties, error) {
	catalog, err := extpacks.CatalogForConsumers()
	if err != nil {
		return nil, err
	}
	key := weak.Make(catalog)
	propertiesMu.Lock()
	cached, ok := propertiesCache[key]
	propertiesMu.Unlock()
	if ok {
		return cached, nil
	}
	entries, err := ListEffectiveWithCatalog(catalog)
	if err != nil {
		return nil, err
	}
	out := make(map[string]Properties, len(entries))
	for _, entry := range entries {
		out[entry.Code] = entry.Properties
	}
	propertiesMu.Lock()
	if len(propertiesCache) >= effectiveEntriesCap {
		propertiesCache = map[weak.Pointer[extpacks.EffectiveCatalog]]map[string]Properties{}
	}
	propertiesCache[key] = out
	propertiesMu.Unlock()
	return out, nil
}

// Lookup returns code's declared properties and whether the registry holds a
// row for it.
func Lookup(code string) (Properties, bool) {
	all, err := effectiveProperties()
	if err != nil {
		return Properties{}, false
	}
	props, ok := all[strings.TrimSpace(code)]
	return props, ok
}

// PropertiesOf returns code's declared properties. A code the registry does
// not hold, or a registry that fails to load, declares none.
func PropertiesOf(code string) Properties {
	all, err := effectiveProperties()
	if err != nil {
		return Properties{}
	}
	return all[strings.TrimSpace(code)]
}

// RequireRows refuses codes the registry holds no row for, so every code a rule
// can raise renders its declared copy and visibility.
func RequireRows(codes []string) error {
	all, err := effectiveProperties()
	if err != nil {
		return err
	}
	var missing []string
	for _, code := range codes {
		if _, ok := all[strings.TrimSpace(code)]; !ok {
			missing = append(missing, code)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("codes with no policy registry row: %s", strings.Join(missing, ", "))
	}
	return nil
}

// CodesIn returns every code that declares family, sorted.
func CodesIn(family Family) []string {
	all, err := effectiveProperties()
	if err != nil {
		return nil
	}
	var out []string
	for code, props := range all {
		if props.Has(family) {
			out = append(out, code)
		}
	}
	slices.Sort(out)
	return out
}

// InFamily reports whether code declares family.
func InFamily(code string, family Family) bool {
	return PropertiesOf(code).Has(family)
}
