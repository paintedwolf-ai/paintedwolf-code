package main

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/extpacks"
	"github.com/lycaon/lycaon/internal/hintregistry"
	"github.com/lycaon/lycaon/internal/wireschema"
)

// EnumDef is one docs/openapi/vocab/<Name>.yaml file.
type EnumDef struct {
	Name        string `yaml:"name"`
	Description string `yaml:"description"`
	// GoConstPrefix replaces the vocabulary's name in front of each constant.
	// Empty leaves the value alone, for a package that names what it is of.
	GoConstPrefix *string   `yaml:"go_const_prefix"`
	GoFile        string    `yaml:"go_file"`
	JSONSchema    string    `yaml:"json_schema"`
	HTTPStatus    bool      `yaml:"http_status"`
	TSLabels      *TSLabels `yaml:"ts_labels"`
	// TSGroups renders the groups as Den constants, so client code reads the
	// same membership as the host.
	TSGroups     *TSGroups     `yaml:"ts_groups"`
	StateMachine *StateMachine `yaml:"state_machine"`
	// ToolSchemas are repository paths of pack tool schemas whose lines marked
	// "# codegen:<Name>" carry the complete value list as a flow sequence.
	ToolSchemas []string `yaml:"tool_schemas"`
	// GoPackage is the repository directory of the package that owns a
	// storage vocabulary. Such a vocabulary is not on the wire: it renders Go
	// into that package and SQL regions, and no OpenAPI schema.
	GoPackage string `yaml:"go_package"`
	// OpenAPI also renders a storage vocabulary's OpenAPI schema, for a wire
	// field that carries its values while the Go stays in its package.
	OpenAPI bool `yaml:"openapi"`
	// GoUntyped renders a storage vocabulary's constants without a named
	// type, for a package whose fields hold these values as plain strings.
	GoUntyped bool `yaml:"go_untyped"`
	// GoType names a storage vocabulary's Go type when the owning package
	// already names it differently from the vocabulary.
	GoType string `yaml:"go_type"`
	// Groups names subsets of the values, each with the property its members
	// share. Each value lists the groups it belongs to.
	Groups map[string]string `yaml:"groups"`
	// Ranks names orderings over the values, each with what it orders. Every
	// value declares its position in every rank.
	Ranks map[string]string `yaml:"ranks"`
	// Restrictive names the value a security decision takes for anything the
	// vocabulary does not currently declare: the zero value, a retired value
	// or a value no build declares. The generator emits Effective, and
	// decisions read the value only through it.
	Restrictive string      `yaml:"restrictive"`
	Values      []EnumValue `yaml:"values"`
	// PolicyFamily makes the enum the codes of one policy code family, in
	// place of listed values.
	PolicyFamily  string `yaml:"policy_family"`
	sourcePath    string
	goPackageName string
}

type StateMachine struct {
	Initial     []string            `yaml:"initial"`
	Transitions map[string][]string `yaml:"transitions"`
	TSFile      string              `yaml:"ts_file"`
}

// TSGroups names the Den module that exports one set per group.
type TSGroups struct {
	Path       string `yaml:"path"`
	TypeImport string `yaml:"type_import"`
}

// TSLabels supplies static enum labels absent from wire responses.
type TSLabels struct {
	Path       string `yaml:"path"`
	Const      string `yaml:"const"`
	TypeImport string `yaml:"type_import"`
	Doc        string `yaml:"doc"`
}

// EnumValue is one wire string.
type EnumValue struct {
	ID       string `yaml:"id"`
	Go       string `yaml:"go"`
	Comment  string `yaml:"comment"`
	Label    string `yaml:"label"`
	Payload  string `yaml:"payload"`
	Status   int    `yaml:"status"`
	Recovery string `yaml:"recovery"`
	// ModelHistory says whether rows of a MessageKind enter model history.
	ModelHistory string `yaml:"model_history"`
	// DenPresentation names the Den transcript item drawn for rows of a
	// MessageKind, or hidden.
	DenPresentation string `yaml:"den_presentation"`
	// HostTurnOrigin names the TurnOrigin of a host turn opened with a
	// MessageKind; kinds that open no host turn leave it empty.
	HostTurnOrigin string `yaml:"host_turn_origin"`
	// DenDispatch declares how Den routes an EventTopic: "store" applies it to
	// AppStoreActions; "subscriber" delivers it only to per-topic handlers.
	DenDispatch string   `yaml:"den_dispatch"`
	Deprecated  bool     `yaml:"deprecated"`
	Successor   string   `yaml:"successor"`
	Groups      []string `yaml:"groups"`
	// Retired marks a value with no writer, kept so values a published build
	// stored stay readable. Groups and value regions, which writers use, refuse
	// it.
	Retired bool           `yaml:"retired"`
	Rank    map[string]int `yaml:"rank"`
}

func loadVocabDir(dir string) ([]EnumDef, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	var out []EnumDef
	for _, ent := range entries {
		if ent.IsDir() || !strings.HasSuffix(ent.Name(), ".yaml") {
			continue
		}
		path := filepath.Join(dir, ent.Name())
		data, err := os.ReadFile(path) // #nosec G304 -- vocab dir from flag
		if err != nil {
			return nil, err
		}
		dec := yaml.NewDecoder(bytes.NewReader(data))
		dec.KnownFields(true)
		var e EnumDef
		if err := dec.Decode(&e); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		e.sourcePath = path
		if family := strings.TrimSpace(e.PolicyFamily); family != "" {
			if len(e.Values) > 0 {
				return nil, fmt.Errorf("%s: policy_family and values are exclusive", path)
			}
			if e.Values, err = policyFamilyValues(hintregistry.Family(family)); err != nil {
				return nil, fmt.Errorf("%s: %w", path, err)
			}
		}
		if err := e.validate(ent.Name()); err != nil {
			return nil, fmt.Errorf("%s: %w", path, err)
		}
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	if err := validateHostTurnOrigins(out); err != nil {
		return nil, err
	}
	return out, nil
}

// validateHostTurnOrigins requires each declared host_turn_origin to be a
// current TurnOrigin, declared by a MessageKind that still has writers.
func validateHostTurnOrigins(enums []EnumDef) error {
	current := map[string]bool{}
	if origins, ok := findEnum(enums, "TurnOrigin"); ok {
		for _, value := range origins.Values {
			current[value.ID] = !value.Retired && !value.Deprecated
		}
	}
	for _, e := range enums {
		for i, value := range e.Values {
			if value.HostTurnOrigin == "" {
				continue
			}
			if value.Retired {
				return fmt.Errorf("%s values[%d]: a retired kind opens no host turn", e.Name, i)
			}
			if !current[value.HostTurnOrigin] {
				return fmt.Errorf("%s values[%d]: host_turn_origin %q is not a current TurnOrigin", e.Name, i, value.HostTurnOrigin)
			}
		}
	}
	return nil
}

func (e EnumDef) projectsToOpenAPI() bool {
	return e.GoPackage == "" || e.OpenAPI
}

func (e *EnumDef) validate(fileName string) error {
	e.Name = strings.TrimSpace(e.Name)
	if e.Name == "" {
		return fmt.Errorf("name required")
	}
	want := e.Name + ".yaml"
	if fileName != want {
		return fmt.Errorf("filename must be %s", want)
	}
	if len(e.Values) == 0 {
		return fmt.Errorf("values required")
	}
	if e.GoType != "" && e.GoPackage == "" {
		return fmt.Errorf("go_type needs go_package")
	}
	if e.GoUntyped && (e.GoPackage == "" || e.StateMachine != nil || e.HTTPStatus || e.TSLabels != nil) {
		return fmt.Errorf("go_untyped needs go_package and no state machine, HTTP status or labels")
	}
	seen := map[string]struct{}{}
	for i := range e.Values {
		id := strings.TrimSpace(e.Values[i].ID)
		// A storage vocabulary may store the empty string for "none yet";
		// its constant needs an explicit name.
		if id == "" && (e.GoPackage == "" || strings.TrimSpace(e.Values[i].Go) == "") {
			return fmt.Errorf("values[%d]: id required", i)
		}
		if _, dup := seen[id]; dup {
			return fmt.Errorf("duplicate id %q", id)
		}
		seen[id] = struct{}{}
		e.Values[i].ID = id
		e.Values[i].Go = strings.TrimSpace(e.Values[i].Go)
		e.Values[i].Comment = strings.TrimSpace(e.Values[i].Comment)
		e.Values[i].Label = strings.TrimSpace(e.Values[i].Label)
		e.Values[i].Payload = strings.TrimSpace(e.Values[i].Payload)
		e.Values[i].Successor = strings.TrimSpace(e.Values[i].Successor)
		if e.Name == "EventTopic" && e.Values[i].Payload == "" {
			return fmt.Errorf("values[%d]: EventTopic payload required", i)
		}
		if e.Name != "EventTopic" && e.Values[i].Payload != "" {
			return fmt.Errorf("values[%d]: payload is only valid for EventTopic", i)
		}
		recovery := e.Values[i].Recovery
		if recovery != "" && (e.Name != "ApiErrorCode" || recovery != "provider_setup") {
			return fmt.Errorf("values[%d]: unknown recovery %q for %s", i, recovery, e.Name)
		}
		if err := e.validateStatus(i); err != nil {
			return err
		}
		if err := e.validateModelHistory(i); err != nil {
			return err
		}
		if err := e.validateDenPresentation(i); err != nil {
			return err
		}
		e.Values[i].HostTurnOrigin = strings.TrimSpace(e.Values[i].HostTurnOrigin)
		if e.Name != "MessageKind" && e.Values[i].HostTurnOrigin != "" {
			return fmt.Errorf("values[%d]: host_turn_origin is only valid for MessageKind", i)
		}
		if err := e.validateDenDispatch(i); err != nil {
			return err
		}
	}
	for i, value := range e.Values {
		if value.Deprecated && value.Successor == "" {
			return fmt.Errorf("values[%d]: deprecated value requires successor", i)
		}
		if value.Retired && value.Deprecated {
			return fmt.Errorf("values[%d]: retired and deprecated are exclusive", i)
		}
		if !value.Deprecated && value.Successor != "" {
			return fmt.Errorf("values[%d]: successor requires deprecated", i)
		}
		if value.Deprecated && value.Successor == value.ID {
			return fmt.Errorf("values[%d]: successor must differ from id", i)
		}
		if value.Successor != "" {
			if _, ok := seen[value.Successor]; !ok {
				return fmt.Errorf("values[%d]: successor %q is not in the vocabulary", i, value.Successor)
			}
		}
	}
	if err := e.validateTSGroups(); err != nil {
		return err
	}
	if err := e.validateTSLabels(); err != nil {
		return err
	}
	for i, path := range e.ToolSchemas {
		path = strings.TrimSpace(path)
		if path == "" || filepath.IsAbs(path) || strings.HasPrefix(filepath.Clean(path), "..") {
			return fmt.Errorf("tool_schemas[%d]: repository-relative path required", i)
		}
		e.ToolSchemas[i] = path
	}
	if err := e.validateGroups(); err != nil {
		return err
	}
	if err := e.validateRanks(); err != nil {
		return err
	}
	if err := e.validateRestrictive(); err != nil {
		return err
	}
	return e.validateStateMachine(seen)
}

// validateRestrictive requires a restrictive value to be a current value of a
// typed vocabulary, since Effective returns it in place of every other value.
func (e *EnumDef) validateRestrictive() error {
	e.Restrictive = strings.TrimSpace(e.Restrictive)
	if e.Restrictive == "" {
		return nil
	}
	if e.GoUntyped || e.PolicyFamily != "" {
		return fmt.Errorf("restrictive needs a typed vocabulary with listed values")
	}
	for _, value := range e.Values {
		if value.ID == e.Restrictive {
			if value.Retired || value.Deprecated {
				return fmt.Errorf("restrictive value %q must be current", value.ID)
			}
			return nil
		}
	}
	return fmt.Errorf("restrictive value %q is not in the vocabulary", e.Restrictive)
}

// validateModelHistory requires every MessageKind value to declare whether its
// rows enter model history, and rejects the declaration anywhere else.
func (e *EnumDef) validateModelHistory(i int) error {
	e.Values[i].ModelHistory = strings.TrimSpace(e.Values[i].ModelHistory)
	declared := e.Values[i].ModelHistory
	if e.Name != "MessageKind" {
		if declared != "" {
			return fmt.Errorf("values[%d]: model_history is only valid for MessageKind", i)
		}
		return nil
	}
	if declared != modelHistoryIncluded && declared != modelHistoryExcluded {
		return fmt.Errorf("values[%d]: model_history must be %s or %s, got %q", i, modelHistoryIncluded, modelHistoryExcluded, declared)
	}
	return nil
}

// validateDenPresentation requires every MessageKind value to name what Den
// draws for its rows, and rejects the declaration anywhere else. Den's type
// check confirms each name is one of its transcript items.
func (e *EnumDef) validateDenPresentation(i int) error {
	e.Values[i].DenPresentation = strings.TrimSpace(e.Values[i].DenPresentation)
	declared := e.Values[i].DenPresentation
	if e.Name != "MessageKind" {
		if declared != "" {
			return fmt.Errorf("values[%d]: den_presentation is only valid for MessageKind", i)
		}
		return nil
	}
	if !denPresentationPattern.MatchString(declared) {
		return fmt.Errorf("values[%d]: den_presentation must be a lower_snake_case Den item or %s, got %q", i, denPresentationHidden, declared)
	}
	return nil
}

var denPresentationPattern = regexp.MustCompile(`^[a-z][a-z_]*$`)

const denPresentationHidden = "hidden"

const (
	modelHistoryIncluded = "included"
	modelHistoryExcluded = "excluded"
	denDispatchStore     = "store"
	denDispatchSub       = "subscriber"
)

// validateDenDispatch requires every EventTopic value to declare whether Den
// routes it through AppStoreActions ("store") or subscriber handlers only
// ("subscriber"), and rejects the declaration anywhere else.
func (e *EnumDef) validateDenDispatch(i int) error {
	e.Values[i].DenDispatch = strings.TrimSpace(e.Values[i].DenDispatch)
	declared := e.Values[i].DenDispatch
	if e.Name != "EventTopic" {
		if declared != "" {
			return fmt.Errorf("values[%d]: den_dispatch is only valid for EventTopic", i)
		}
		return nil
	}
	if declared != denDispatchStore && declared != denDispatchSub {
		return fmt.Errorf("values[%d]: den_dispatch must be %s or %s, got %q", i, denDispatchStore, denDispatchSub, declared)
	}
	return nil
}

// validateStatus requires one HTTP error status per value of an enum that
// declares http_status, and rejects statuses anywhere else.
func (e *EnumDef) validateStatus(i int) error {
	status := e.Values[i].Status
	if !e.HTTPStatus {
		if status != 0 {
			return fmt.Errorf("values[%d]: status is only valid for an enum that declares http_status", i)
		}
		return nil
	}
	if status < 400 || status > 599 {
		return fmt.Errorf("values[%d]: http_status enum needs an error status (400-599), got %d", i, status)
	}
	return nil
}

func (e *EnumDef) validateStateMachine(values map[string]struct{}) error {
	if e.StateMachine == nil {
		return nil
	}
	if len(e.StateMachine.Transitions) != len(values) {
		return fmt.Errorf("state_machine transitions must name every value")
	}
	if len(e.StateMachine.Initial) == 0 {
		return fmt.Errorf("state_machine initial values required")
	}
	for _, initial := range e.StateMachine.Initial {
		if _, ok := values[initial]; !ok {
			return fmt.Errorf("state_machine initial value %q is not a value", initial)
		}
	}
	for from, targets := range e.StateMachine.Transitions {
		if _, ok := values[from]; !ok {
			return fmt.Errorf("state_machine transition source %q is not a value", from)
		}
		for _, target := range targets {
			if _, ok := values[target]; !ok {
				return fmt.Errorf("state_machine transition target %q is not a value", target)
			}
		}
	}
	if strings.TrimSpace(e.JSONSchema) == "" || strings.TrimSpace(e.StateMachine.TSFile) == "" {
		return fmt.Errorf("state_machine needs json_schema and ts_file")
	}
	return nil
}

var groupName = regexp.MustCompile(`^[a-z][a-z0-9]*(_[a-z0-9]+)*$`)

// validateGroups requires each group to be declared with its property, named
// in snake_case, and to hold at least one value.
func (e *EnumDef) validateGroups() error {
	members := make(map[string]int, len(e.Groups))
	for name, property := range e.Groups {
		if !groupName.MatchString(name) {
			return fmt.Errorf("group %q is not snake_case", name)
		}
		if strings.TrimSpace(property) == "" {
			return fmt.Errorf("group %q needs a description of the property its values share", name)
		}
		members[name] = 0
	}
	for _, value := range e.Values {
		if value.Retired && len(value.Groups) > 0 {
			return fmt.Errorf("retired value %q cannot belong to a group", value.ID)
		}
		seen := map[string]bool{}
		for _, group := range value.Groups {
			if _, ok := members[group]; !ok {
				return fmt.Errorf("value %q names undeclared group %q", value.ID, group)
			}
			if seen[group] {
				return fmt.Errorf("value %q names group %q twice", value.ID, group)
			}
			seen[group] = true
			members[group]++
		}
	}
	for name, count := range members {
		if count == 0 {
			return fmt.Errorf("group %q has no values", name)
		}
	}
	return nil
}

// validateRanks requires each rank to be declared with what it orders and
// every value to hold a distinct position in it.
func (e *EnumDef) validateRanks() error {
	for name, property := range e.Ranks {
		if !groupName.MatchString(name) {
			return fmt.Errorf("rank %q is not snake_case", name)
		}
		if strings.TrimSpace(property) == "" {
			return fmt.Errorf("rank %q needs a description of what it orders", name)
		}
		positions := map[int]string{}
		for _, value := range e.Values {
			position, ok := value.Rank[name]
			if !ok {
				return fmt.Errorf("value %q has no position in rank %q", value.ID, name)
			}
			if other, dup := positions[position]; dup {
				return fmt.Errorf("values %q and %q share position %d in rank %q", other, value.ID, position, name)
			}
			positions[position] = value.ID
		}
	}
	for _, value := range e.Values {
		for name := range value.Rank {
			if _, ok := e.Ranks[name]; !ok {
				return fmt.Errorf("value %q names undeclared rank %q", value.ID, name)
			}
		}
	}
	return nil
}

// currentValues returns the values a current build may write: every value but
// the retired ones.
func (e EnumDef) currentValues() []EnumValue {
	out := make([]EnumValue, 0, len(e.Values))
	for _, value := range e.Values {
		if !value.Retired {
			out = append(out, value)
		}
	}
	return out
}

// groupValues returns the values of one group in vocab order, or every value
// a stored row may hold, retired ones included, when group is empty.
func (e EnumDef) groupValues(group string) ([]EnumValue, error) {
	if group == "" {
		return e.Values, nil
	}
	if _, ok := e.Groups[group]; !ok {
		return nil, fmt.Errorf("%s declares no group %q", e.Name, group)
	}
	var out []EnumValue
	for _, value := range e.Values {
		if slices.Contains(value.Groups, group) {
			out = append(out, value)
		}
	}
	return out, nil
}

func (e EnumDef) groupNames() []string {
	names := make([]string, 0, len(e.Groups))
	for name := range e.Groups {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

// validateTSGroups requires a Den path and type import for a wire
// vocabulary that declares groups.
func (e *EnumDef) validateTSGroups() error {
	t := e.TSGroups
	if t == nil {
		return nil
	}
	t.Path, t.TypeImport = strings.TrimSpace(t.Path), strings.TrimSpace(t.TypeImport)
	if t.Path == "" || t.TypeImport == "" || e.GoPackage != "" || len(e.Groups) == 0 {
		return fmt.Errorf("ts_groups needs path, type_import, a wire vocabulary and groups")
	}
	return nil
}

// validateTSLabels requires complete label tables.
func (e *EnumDef) validateTSLabels() error {
	t := e.TSLabels
	if t == nil {
		for _, v := range e.Values {
			if v.Label != "" {
				return fmt.Errorf("value %q has a label but the enum declares no ts_labels", v.ID)
			}
		}
		return nil
	}
	t.Path = strings.TrimSpace(t.Path)
	t.Const = strings.TrimSpace(t.Const)
	t.TypeImport = strings.TrimSpace(t.TypeImport)
	t.Doc = strings.TrimSpace(t.Doc)
	if t.Path == "" || t.Const == "" || t.TypeImport == "" {
		return fmt.Errorf("ts_labels needs path, const and type_import")
	}
	for _, v := range e.Values {
		if v.Label == "" {
			return fmt.Errorf("ts_labels declared but value %q has no label", v.ID)
		}
	}
	return nil
}

func (e EnumDef) openAPIFileName() string {
	return kebabSchemaFile(e.Name) + ".generated.yaml"
}

// resolvePackage reads the package name from the Go sources in dir, so a
// storage vocabulary renders into the package that owns it.
func (e *EnumDef) resolvePackage(dir string) error {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return fmt.Errorf("%s: go package %s: %w", e.Name, e.goDir(), err)
	}
	for _, ent := range entries {
		name := ent.Name()
		if ent.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == e.goFileName() {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, name)) // #nosec G304 -- repository Go source
		if err != nil {
			return err
		}
		if m := packageClause.FindSubmatch(data); m != nil {
			e.goPackageName = string(m[1])
			return nil
		}
	}
	return fmt.Errorf("%s: go package %s has no Go source to name its package", e.Name, e.goDir())
}

var packageClause = regexp.MustCompile(`(?m)^package ([a-z][a-z0-9_]*)\s*$`)

func (e EnumDef) packageName() string {
	if e.goPackageName != "" {
		return e.goPackageName
	}
	return "api"
}

// goDir returns the repository directory the Go rendering belongs in.
func (e EnumDef) goDir() string {
	if e.GoPackage != "" {
		return e.GoPackage
	}
	return "lycaon/pkg/api"
}

// goTypeName is the Go type the vocabulary renders.
func (e EnumDef) goTypeName() string {
	if e.GoType != "" {
		return e.GoType
	}
	return e.Name
}

func (e EnumDef) goFileName() string {
	return wireschema.EnumFile(e.Name, e.GoFile)
}

func (e EnumDef) constName(v EnumValue) (string, error) {
	return wireschema.EnumConstant(e.Name, e.GoConstPrefix, v.ID, v.Go)
}

// policyFamilyValues lists the stock policy codes that declare family, each
// with its policy message as the constant's comment.
func policyFamilyValues(family hintregistry.Family) ([]EnumValue, error) {
	catalog, err := extpacks.ResolveStockCatalog(context.Background(), nil)
	if err != nil {
		return nil, fmt.Errorf("resolve stock policy: %w", err)
	}
	entries, err := hintregistry.ListEffectiveWithCatalog(catalog)
	if err != nil {
		return nil, err
	}
	var out []EnumValue
	for _, entry := range entries {
		if !entry.Properties.Has(family) {
			continue
		}
		var body struct {
			Message string `yaml:"message"`
		}
		if err := yaml.Unmarshal(entry.Body, &body); err != nil {
			return nil, fmt.Errorf("policy %s: %w", entry.Code, err)
		}
		out = append(out, EnumValue{ID: entry.Code, Go: wireschema.SnakeToExported(strings.ToLower(entry.Code)), Comment: strings.TrimSpace(body.Message) + "."})
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("policy family %q declares no codes", family)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out, nil
}
