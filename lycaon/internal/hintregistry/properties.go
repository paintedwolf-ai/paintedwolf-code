package hintregistry

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"weak"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/recordrelations"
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
	// PrerequisiteRecord is the relation of the records database in which a
	// change clears this code's rejection.
	PrerequisiteRecord string
	// Families are the declared code families; Family lists the closed set.
	Families []Family
	// UIVisibility is the result visibility the code's declared category,
	// severity and emit channel imply in the policy vocabulary.
	UIVisibility api.ToolResultUiVisibility
	// IsolationDisposition is the disposition the policy vocabulary gives the
	// category of a code in FamilyIsolation.
	IsolationDisposition string
	// DecidedBy declares whether the refusal is decided only by host-visible
	// facts ("host") or can depend on outside state ("outside", or "" unknown).
	DecidedBy RefusalBasis
}

// RefusalBasis declares what facts decide a refusal code. An empty value means
// unknown and is treated as outside-dependent so a call is never wrongly stopped.
type RefusalBasis string

const (
	// RefusalBasisUnknown is the default when a code declares nothing.
	RefusalBasisUnknown RefusalBasis = ""
	// RefusalBasisHost means the refusal is decided only by facts the host
	// sees (rules, mode, approvals, rows, attached folders, call arguments).
	RefusalBasisHost RefusalBasis = "host"
	// RefusalBasisOutside means the refusal can depend on outside state
	// (a path outside attached folders, a program, a network address, or another service).
	RefusalBasisOutside RefusalBasis = "outside"
)

// DecidedByHost reports whether the code explicitly declares that only
// host-visible facts decide it. Undeclared and outside-dependent codes return false.
func (p Properties) DecidedByHost() bool {
	return p.DecidedBy == RefusalBasisHost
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
	// FamilyIsolation: an agent isolation stop whose category declares its
	// disposition.
	FamilyIsolation Family = "isolation"
)

var families = []Family{
	FamilyInvalidArguments, FamilyUndecodedArguments, FamilyRepeatedCall,
	FamilyCitationsRequired, FamilyCitationRepair, FamilyReportDocument,
	FamilyFatalReportDefect, FamilyPresentation, FamilyGroundingFriction,
	FamilyHostBlock, FamilySandboxPostInvoke,
	FamilyVerdictRepairable, FamilyPeerShared, FamilyPathNotFound,
	FamilySpecPosture, FamilyIsolation,
}

// Has reports whether p declares family.
func (p Properties) Has(family Family) bool {
	return slices.Contains(p.Families, family)
}

func (p Properties) clone() Properties {
	p.Families = slices.Clone(p.Families)
	return p
}

type propertyKeys struct {
	SpecVersion          string   `yaml:"spec_version"`
	PrerequisiteTool     string   `yaml:"x-paintedwolf-prerequisite-tool"`
	Families             []Family `yaml:"x-paintedwolf-families"`
	PrerequisiteRecord   string   `yaml:"x-paintedwolf-prerequisite-record"`
	FlatPrerequisiteTool string   `yaml:"prerequisite_tool"`
	FlatFamilies         []Family `yaml:"families"`
	Category             string   `yaml:"x-paintedwolf-category"`
	Severity             string   `yaml:"severity"`
	Emit                 string   `yaml:"x-paintedwolf-emit"`
	DecidedBy            string   `yaml:"x-paintedwolf-decided-by"`
	FlatCategory         string   `yaml:"category"`
	FlatEmit             string   `yaml:"emit"`
	FlatDecidedBy        string   `yaml:"decided_by"`
}

// Sentinel errors returned when validating policy properties or rows.
var (
	ErrNonStockHostProperty      = errors.New("non-stock policy cannot declare stock selectors or host code families")
	ErrUnknownCodeFamily         = errors.New("unknown code family")
	ErrRetiredPrerequisiteTool   = errors.New("prerequisite tool is retired")
	ErrUnknownPrerequisiteTool   = errors.New("prerequisite tool has no tool contract")
	ErrUnknownPrerequisiteRecord = errors.New("prerequisite record names no relation an agent can change")
	ErrMissingPolicyRows         = errors.New("codes with no policy registry row")
	ErrIsolationDisposition      = errors.New("isolation code category declares no isolation disposition")
	ErrUnknownDecidedBy          = errors.New("unknown decided_by value")
)

// decodeProperties reads and validates one flat policy body's properties.
// Host code families are accepted only when allowFamilies is true (bundled
// stock packs with explicit StockAuthority).
func decodeProperties(body []byte, allowFamilies bool) (Properties, error) {
	var keys propertyKeys
	if err := yaml.Unmarshal(body, &keys); err != nil {
		return Properties{}, err
	}
	props := Properties{
		PrerequisiteTool: keys.FlatPrerequisiteTool,
		Families:         keys.FlatFamilies,
		DecidedBy:        RefusalBasis(strings.TrimSpace(keys.FlatDecidedBy)),
	}
	meta := policycode.Metadata{Category: keys.FlatCategory, Severity: keys.Severity, Emit: keys.FlatEmit}
	if strings.TrimSpace(keys.SpecVersion) != "" {
		props = Properties{
			PrerequisiteTool:   keys.PrerequisiteTool,
			PrerequisiteRecord: strings.TrimSpace(keys.PrerequisiteRecord),
			Families:           keys.Families,
			DecidedBy:          RefusalBasis(strings.TrimSpace(keys.DecidedBy)),
		}
		meta = policycode.Metadata{Category: keys.Category, Severity: keys.Severity, Emit: keys.Emit}
	}
	switch props.DecidedBy {
	case RefusalBasisUnknown, RefusalBasisHost, RefusalBasisOutside:
	default:
		return Properties{}, fmt.Errorf("%w: %q", ErrUnknownDecidedBy, props.DecidedBy)
	}
	vocabulary, err := policycode.LoadVocabulary()
	if err != nil {
		return Properties{}, err
	}
	if props.UIVisibility, err = vocabulary.Visibility(meta); err != nil {
		return Properties{}, err
	}
	props.PrerequisiteTool = strings.TrimSpace(props.PrerequisiteTool)
	if tool := props.PrerequisiteTool; tool != "" {
		if _, retired := toolcontract.Retired(tool); retired {
			return Properties{}, fmt.Errorf("%w: %q", ErrRetiredPrerequisiteTool, tool)
		}
		if _, ok := toolcontract.Lookup(tool); !ok {
			return Properties{}, fmt.Errorf("%w: %q", ErrUnknownPrerequisiteTool, tool)
		}
	}
	if record := props.PrerequisiteRecord; record != "" {
		if spec, ok := recordrelations.Lookup(record); !ok || spec.Write == nil {
			return Properties{}, fmt.Errorf("%w: %q", ErrUnknownPrerequisiteRecord, record)
		}
	}
	if len(props.Families) > 0 && !allowFamilies {
		return Properties{}, ErrNonStockHostProperty
	}
	for _, family := range props.Families {
		if !slices.Contains(families, family) {
			return Properties{}, fmt.Errorf("%w: %q", ErrUnknownCodeFamily, family)
		}
	}
	if props.Has(FamilyIsolation) {
		category := strings.TrimSpace(meta.Category)
		props.IsolationDisposition = vocabulary.Categories[category].IsolationDisposition
		if props.IsolationDisposition == "" {
			return Properties{}, fmt.Errorf("%w: %q", ErrIsolationDisposition, category)
		}
	}
	return props, nil
}

var (
	propertiesMu    sync.Mutex
	propertiesCache = map[weak.Pointer[extpacks.EffectiveCatalog]]map[string]Properties{}
)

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

// PropertiesOf returns code's declared properties from the validated effective
// catalog. A code the registry does not hold, or a registry that fails
// validation, declares none.
func PropertiesOf(code string) Properties {
	all, err := effectiveProperties()
	if err != nil {
		return Properties{}
	}
	return all[strings.TrimSpace(code)].clone()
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
		return fmt.Errorf("%w: %s", ErrMissingPolicyRows, strings.Join(missing, ", "))
	}
	return nil
}

// CodesIn returns every code in the validated effective catalog that declares
// family, sorted. Only bundled stock packs may declare families.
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

// InFamily reports whether code declares family in the validated effective
// catalog.
func InFamily(code string, family Family) bool {
	return PropertiesOf(code).Has(family)
}
