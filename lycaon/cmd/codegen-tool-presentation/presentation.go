package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lycaon/lycaon/internal/toolschema"
	"github.com/lycaon/lycaon/pkg/api"
)

const configPath = "config/packs/painted-wolf/platform/tools/tool-presentation.yaml"

const schemaDir = "config/packs/painted-wolf/platform/tools/schemas"

// Visibility is the static transcript visibility class.
type Visibility string

const (
	VisibilityDefault             Visibility = "default"
	VisibilityCoordinatorInternal Visibility = "coordinator_internal"
	VisibilityLongRunning         Visibility = "long_running"
)

var validVisibility = map[Visibility]bool{
	VisibilityDefault:             true,
	VisibilityCoordinatorInternal: true,
	VisibilityLongRunning:         true,
}

// Kind selects the tool detail renderer.
type Kind string

const (
	KindGeneric Kind = "generic"
	KindRead    Kind = "read"
	KindWrite   Kind = "write"
	KindCommand Kind = "command"
	KindSkill   Kind = "skill"
)

var validKind = map[Kind]bool{
	KindGeneric: true,
	KindRead:    true,
	KindWrite:   true,
	KindCommand: true,
	KindSkill:   true,
}

// KindValues lists every card rendering family, sorted.
func KindValues() []Kind { return sortedMapKeys(validKind) }

// ProgramActivity classifies tools whose execution projects command-program
// activities in Den.
type ProgramActivity string

const (
	ProgramActivityForm  ProgramActivity = "form"
	ProgramActivityPlain ProgramActivity = "plain"
)

var validProgramActivity = map[ProgramActivity]bool{
	ProgramActivityForm:  true,
	ProgramActivityPlain: true,
}

// ProgramActivityValues lists every program activity class, sorted.
func ProgramActivityValues() []ProgramActivity { return sortedMapKeys(validProgramActivity) }

// WatchRole classifies watch-related tools for Den watch controls.
type WatchRole string

const (
	WatchRoleCreate  WatchRole = "create"
	WatchRoleControl WatchRole = "control"
	WatchRoleSource  WatchRole = "source"
)

var validWatchRole = map[WatchRole]bool{
	WatchRoleCreate:  true,
	WatchRoleControl: true,
	WatchRoleSource:  true,
}

// WatchRoleValues lists every watch role, sorted.
func WatchRoleValues() []WatchRole { return sortedMapKeys(validWatchRole) }

// TitleFormat selects a specialized argument-title formatter.
type TitleFormat string

const (
	TitleFormatPair            TitleFormat = "pair"
	TitleFormatCommandPipeline TitleFormat = "command_pipeline"
	TitleFormatRecall          TitleFormat = "recall"
	TitleFormatWait            TitleFormat = "wait"
	TitleFormatPageAct         TitleFormat = "page_act"
)

var validTitleFormat = map[TitleFormat]bool{
	TitleFormatPair:            true,
	TitleFormatCommandPipeline: true,
	TitleFormatRecall:          true,
	TitleFormatWait:            true,
	TitleFormatPageAct:         true,
}

// TitleFormatValues lists every specialized title format, sorted.
func TitleFormatValues() []TitleFormat { return sortedMapKeys(validTitleFormat) }

// ChatItem is how a coordination tool's call reads in the chat: a note keeps
// the sender working, a question stops it until it is answered. An entry's
// chat_item is the only definition of which tools reach the coordinator.
type ChatItem string

const (
	ChatItemNote     ChatItem = "note"
	ChatItemQuestion ChatItem = "question"
)

var validChatItem = map[ChatItem]bool{
	ChatItemNote:     true,
	ChatItemQuestion: true,
}

// ChatItemValues lists every chat item, sorted.
func ChatItemValues() []ChatItem {
	out := make([]ChatItem, 0, len(validChatItem))
	for item := range validChatItem {
		out = append(out, item)
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// ActivitySalience weights a tool's headline vote.
type ActivitySalience string

const (
	ActivityIncidental ActivitySalience = "incidental"
	ActivitySupporting ActivitySalience = "supporting"
	ActivityPrimary    ActivitySalience = "primary"
	ActivityDefining   ActivitySalience = "defining"
)

var activitySalienceWeights = map[ActivitySalience]int{
	ActivityIncidental: 0,
	ActivitySupporting: 1,
	ActivityPrimary:    3,
	ActivityDefining:   6,
}

// ActivityRole categorizes a tool's semantic function in workflows.
type ActivityRole string

const (
	RoleInterfaceTest ActivityRole = "interface_test"
	RoleEndpoint      ActivityRole = "endpoint"
	RoleMutation      ActivityRole = "mutation"
	RoleInvestigation ActivityRole = "investigation"
	RoleCommand       ActivityRole = "command"
	RoleInspection    ActivityRole = "inspection"
	RoleResearch      ActivityRole = "research"
	RoleCoordination  ActivityRole = "coordination"
	RoleProcess       ActivityRole = "process"
	RoleSecurityScan  ActivityRole = "security_scan"
)

// activityRoleTiers ranks roles by intent specificity; higher tiers never yield to lower tiers.
var activityRoleTiers = map[ActivityRole]int{
	RoleInvestigation: 1,
	RoleCommand:       1,
	RoleSecurityScan:  1,
	RoleEndpoint:      2,
	RoleInspection:    2,
	RoleProcess:       2,
	RoleCoordination:  2,
	RoleResearch:      3,
	RoleMutation:      3,
	RoleInterfaceTest: 3,
}

// ActivityRoles lists the roles in tier order, then by name.
func ActivityRoles() []ActivityRole {
	roles := make([]ActivityRole, 0, len(activityRoleTiers))
	for role := range activityRoleTiers {
		roles = append(roles, role)
	}
	sort.Slice(roles, func(i, j int) bool {
		if activityRoleTiers[roles[i]] != activityRoleTiers[roles[j]] {
			return activityRoleTiers[roles[i]] < activityRoleTiers[roles[j]]
		}
		return roles[i] < roles[j]
	})
	return roles
}

// Tier is the role's headline rank.
func (r ActivityRole) Tier() int {
	return activityRoleTiers[r]
}

// ActivityPresentation is a tool's headline vote.
type ActivityPresentation struct {
	Headline string           `yaml:"headline"`
	Salience ActivitySalience `yaml:"salience"`
	Role     ActivityRole     `yaml:"role"`
}

// Entry is one tool's transcript presentation metadata.
type Entry struct {
	// Label is the action card's verb-first name.
	Label                 string                  `yaml:"label"`
	Kind                  Kind                    `yaml:"kind"`
	TitleKeys             []string                `yaml:"title_keys"`
	PreviewTitleKeys      []string                `yaml:"preview_title_keys"`
	TitleFallback         string                  `yaml:"title_fallback"`
	RunningLabel          string                  `yaml:"running_label"`
	Visibility            Visibility              `yaml:"visibility"`
	PathEntry             api.NavigationEntryKind `yaml:"path_entry"`
	ChatItem              ChatItem                `yaml:"chat_item"`
	ProgramActivity       ProgramActivity         `yaml:"program_activity"`
	Discovery             bool                    `yaml:"discovery"`
	OutputRead            bool                    `yaml:"output_read"`
	WaitTool              bool                    `yaml:"wait_tool"`
	WatchRole             WatchRole               `yaml:"watch_role"`
	StatusFromAction      bool                    `yaml:"status_from_action"`
	TitleFormat           TitleFormat             `yaml:"title_format"`
	Noun                  string                  `yaml:"noun"`
	SessionStep           string                  `yaml:"session_step"`
	SuppressSubjectDetail bool                    `yaml:"suppress_subject_detail"`
	Activity              ActivityPresentation    `yaml:"activity"`
}

// Config is the parsed tool-presentation.yaml.
type Config struct {
	WaitConditions    []waitCondition  `yaml:"wait_conditions"`
	ProgramWaits      programWaits     `yaml:"program_waits"`
	FallbackTitleKeys []string         `yaml:"fallback_title_keys"`
	RetiredTools      map[string]Entry `yaml:"retired_tools"`
	RecordCards       map[string]Entry `yaml:"record_cards"`
	Tools             map[string]Entry `yaml:"tools"`
}

// WorkerDispatchTools are the tools whose stored calls stand for a worker that
// they started. No live tool starts one.
func (c Config) WorkerDispatchTools(retired map[string][]string) ([]string, error) {
	var out []string
	for _, name := range sortedKeys(retired) {
		if !slices.Contains(retired[name], "task_dispatch") {
			continue
		}
		if _, ok := c.RetiredTools[name]; !ok {
			return nil, fmt.Errorf("retired_tool_classes: %q needs a retired_tools entry to be shown", name)
		}
		out = append(out, name)
	}
	return out, nil
}

// Load reads and parses the presentation catalog at path.
func Load(path string) (Config, error) {
	data, err := os.ReadFile(path) // #nosec G304 -- bundled pack path from the Taskfile
	if err != nil {
		return Config{}, err
	}
	var cfg Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&cfg); err != nil && !errors.Is(err, io.EOF) {
		return Config{}, fmt.Errorf("%s: %w", path, err)
	}
	if len(cfg.Tools) == 0 {
		return Config{}, fmt.Errorf("%s: no tools declared", path)
	}
	return cfg, nil
}

// Validate rejects catalog, schema, and retirement drift.
func (c Config) Validate(schemas *toolschema.Config, retirements map[string]toolRetirement) error {
	var problems []string

	if kinds, err := toolschema.LoadConditionKinds(); err != nil {
		problems = append(problems, err.Error())
	} else if err := errors.Join(validateWaitConditions(c.WaitConditions, releasedWaitKinds(kinds)), c.ProgramWaits.validate()); err != nil {
		problems = append(problems, err.Error())
	}
	if len(c.FallbackTitleKeys) == 0 {
		problems = append(problems, "fallback_title_keys is empty")
	}
	seenFallback := map[string]bool{}
	for _, key := range c.FallbackTitleKeys {
		if seenFallback[key] {
			problems = append(problems, fmt.Sprintf("fallback_title_keys: duplicate %q", key))
		}
		seenFallback[key] = true
	}

	for _, name := range sortedKeys(schemas.Tools) {
		if _, ok := c.Tools[name]; !ok && !schemas.Tools[name].ColumnsOnly {
			problems = append(problems, fmt.Sprintf(
				"tool %q has tools/schemas/%s.yaml but no tool-presentation.yaml entry", name, name))
		}
	}

	for _, name := range sortedKeys(c.Tools) {
		entry := c.Tools[name]
		schema, ok := schemas.Tools[name]
		if !ok {
			problems = append(problems, fmt.Sprintf(
				"tool %q has a tool-presentation.yaml entry but no tools/schemas/%s.yaml", name, name))
			continue
		}

		vis := entry.Visibility
		if vis == "" {
			vis = VisibilityDefault
		}
		if !validVisibility[vis] {
			problems = append(problems, fmt.Sprintf("tool %q: unknown visibility %q", name, vis))
		}
		problems = append(problems, validateBaseEntry(fmt.Sprintf("tool %q", name), entry)...)
		if entry.WatchRole != "" && !validWatchRole[entry.WatchRole] {
			problems = append(problems, fmt.Sprintf("tool %q: unknown watch_role %q", name, entry.WatchRole))
		}
		if entry.Noun != "" && entry.Noun != strings.TrimSpace(entry.Noun) {
			problems = append(problems, fmt.Sprintf("tool %q: noun %q has surrounding whitespace", name, entry.Noun))
		}
		if entry.SessionStep != "" && entry.SessionStep != strings.TrimSpace(entry.SessionStep) {
			problems = append(problems, fmt.Sprintf("tool %q: session_step %q has surrounding whitespace", name, entry.SessionStep))
		}
		if entry.TitleFormat != "" {
			if !validTitleFormat[entry.TitleFormat] {
				problems = append(problems, fmt.Sprintf("tool %q: unknown title_format %q", name, entry.TitleFormat))
			} else if entry.TitleFormat == TitleFormatPair && len(entry.TitleKeys) < 2 {
				problems = append(problems, fmt.Sprintf("tool %q: title_format %q requires at least 2 title_keys", name, entry.TitleFormat))
			}
		}

		if entry.ChatItem != "" {
			if !validChatItem[entry.ChatItem] {
				problems = append(problems, fmt.Sprintf("tool %q: unknown chat_item %q", name, entry.ChatItem))
			} else if entry.Activity.Role != RoleCoordination {
				problems = append(problems, fmt.Sprintf(
					"tool %q: chat_item is declared but activity.role is %q, not coordination", name, entry.Activity.Role))
			}
		}

		args := argNames(schema)
		if entry.PathEntry != "" {
			if !slices.Contains(api.AllNavigationEntryKindValues(), entry.PathEntry) {
				problems = append(problems, fmt.Sprintf("tool %q: unknown path_entry %q", name, entry.PathEntry))
			} else if _, ok := titleKeyProperty(schema, "path"); !ok {
				problems = append(problems, fmt.Sprintf(
					"tool %q: path_entry is declared but tools/schemas/%s.yaml has no path property", name, name))
			}
		}
		for _, key := range entry.TitleKeys {
			if !args[key] {
				problems = append(problems, fmt.Sprintf(
					"tool %q: title key %q is not a property or arg alias of tools/schemas/%s.yaml", name, key, name))
				continue
			}
			prop, ok := titleKeyProperty(schema, key)
			if !ok {
				continue
			}
			if values := closedEnum(prop); len(values) > 0 {
				problems = append(problems, fmt.Sprintf(
					"tool %q: title key %q is a closed enum (%s) — the subtitle would print a fixed token, not content; drop the key or name a free-text property",
					name, key, strings.Join(values, "|")))
				continue
			}
			if described, printable := displayableTitleKey(prop); !printable {
				problems = append(problems, fmt.Sprintf(
					"tool %q: title key %q is %s — Den prints a string, an array of strings, or an array of {from,to}; this key always resolves to no subtitle. Name a string property or set title_keys: []",
					name, key, described))
			}
		}
		for _, key := range entry.PreviewTitleKeys {
			if !args[key] {
				problems = append(problems, fmt.Sprintf(
					"tool %q: preview_title_keys entry %q is not a property or arg alias of tools/schemas/%s.yaml", name, key, name))
			}
		}
	}

	for _, name := range sortedKeys(c.RecordCards) {
		if _, tool := schemas.Tools[name]; tool {
			problems = append(problems, fmt.Sprintf("record_cards: %q is a tool", name))
		}
		problems = append(problems, validateBaseEntry("record_cards "+name, c.RecordCards[name])...)
	}
	problems = append(problems, c.validateRetirements(retirements)...)

	if len(problems) > 0 {
		return fmt.Errorf("tool-presentation.yaml drift:\n  - %s", strings.Join(problems, "\n  - "))
	}
	return nil
}

// allEntries returns live tool entries merged with declared retired_tools and
// record_cards entries.
func (c Config) allEntries() map[string]Entry {
	out := make(map[string]Entry, len(c.Tools)+len(c.RetiredTools))
	maps.Copy(out, c.RetiredTools)
	maps.Copy(out, c.RecordCards)
	for name, entry := range c.Tools {
		out[name] = entry
	}
	return out
}

// ActivityPresentations returns every catalog headline vote (live and declared retired).
func (c Config) ActivityPresentations() map[string]ActivityPresentation {
	all := c.allEntries()
	out := make(map[string]ActivityPresentation, len(all))
	for name, entry := range all {
		out[name] = entry.Activity
	}
	return out
}

func (a ActivityPresentation) Weight() int {
	return activitySalienceWeights[a.Salience]
}

// argNames returns the schema property names a tool accepts.
func argNames(entry toolschema.Entry) map[string]bool {
	out := map[string]bool{}
	required, optional := toolschema.ArgFieldSummary(entry.Schema)
	for _, name := range required {
		out[name] = true
	}
	for _, name := range optional {
		out[name] = true
	}
	return out
}

// titleKeyProperty resolves a title key to its schema property.
func titleKeyProperty(entry toolschema.Entry, key string) (map[string]any, bool) {
	props, ok := entry.Schema["properties"].(map[string]any)
	if !ok {
		return nil, false
	}
	prop, ok := props[key].(map[string]any)
	return prop, ok
}

// closedEnum returns fixed string values.
func closedEnum(prop map[string]any) []string {
	raw, ok := prop["enum"].([]any)
	if !ok {
		return nil
	}
	out := make([]string, 0, len(raw))
	for _, v := range raw {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// displayableTitleKey matches the runtime subtitle shapes.
func displayableTitleKey(prop map[string]any) (described string, printable bool) {
	switch propType(prop) {
	case "string":
		return "a string", true
	case "array":
		items, ok := prop["items"].(map[string]any)
		if !ok {
			return "an array with no declared item type", false
		}
		switch propType(items) {
		case "string":
			return "an array of strings", true
		case "object":
			itemProps, _ := items["properties"].(map[string]any)
			_, hasFrom := itemProps["from"]
			_, hasTo := itemProps["to"]
			_, hasLabel := itemProps["label"]
			_, hasID := itemProps["id"]
			if hasFrom && hasTo {
				return "an array of {from,to}", true
			}
			if hasLabel || hasID {
				return "an array of {label} or {id}", true
			}
			return "an array of objects without from/to", false
		default:
			return "an array of " + propType(items), false
		}
	case "":
		return "a property with no declared type", false
	default:
		return "a" + article(propType(prop)) + propType(prop), false
	}
}

func propType(prop map[string]any) string {
	t, _ := prop["type"].(string)
	return t
}

func article(t string) string {
	if strings.HasPrefix(t, "i") || strings.HasPrefix(t, "o") {
		return "n "
	}
	return " "
}

// ToolsWithVisibility lists tools in the given class, sorted.
func (c Config) ToolsWithVisibility(want Visibility) []string {
	var out []string
	for name, entry := range c.Tools {
		vis := entry.Visibility
		if vis == "" {
			vis = VisibilityDefault
		}
		if vis == want {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// ToolsWithKind lists tools in the given rendering family, sorted.
func (c Config) ToolsWithKind(want Kind) []string {
	var out []string
	for name, entry := range c.Tools {
		kind := entry.Kind
		if kind == "" {
			kind = KindGeneric
		}
		if kind == want {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// TitleKeys returns ordered per-tool title keys. A retired tool that declares
// none keeps the fallback keys.
func (c Config) TitleKeys() map[string][]string {
	out := map[string][]string{}
	for name, entry := range c.RetiredTools {
		if entry.TitleKeys != nil {
			out[name] = append([]string{}, entry.TitleKeys...)
		}
	}
	for name, entry := range c.Tools {
		out[name] = append([]string{}, entry.TitleKeys...)
	}
	return out
}

// Kinds is tool → card rendering family for tools that are not generic.
func (c Config) Kinds() map[string]Kind {
	out := map[string]Kind{}
	for name, entry := range c.allEntries() {
		if entry.Kind != "" && entry.Kind != KindGeneric {
			out[name] = entry.Kind
		}
	}
	return out
}

// PathEntries is tool → the entry kind its path argument addresses.
func (c Config) PathEntries() map[string]api.NavigationEntryKind {
	out := map[string]api.NavigationEntryKind{}
	for name, entry := range c.allEntries() {
		if entry.PathEntry != "" {
			out[name] = entry.PathEntry
		}
	}
	return out
}

// ChatItems is tool → chat item for coordination tools that declare one.
func (c Config) ChatItems() map[string]ChatItem {
	out := map[string]ChatItem{}
	for name, entry := range c.Tools {
		if entry.ChatItem != "" {
			out[name] = entry.ChatItem
		}
	}
	return out
}

// ProgramActivities is tool → program activity class for tools that declare one.
func (c Config) ProgramActivities() map[string]ProgramActivity {
	out := map[string]ProgramActivity{}
	for name, entry := range c.allEntries() {
		if entry.ProgramActivity != "" {
			out[name] = entry.ProgramActivity
		}
	}
	return out
}

// WatchRoles is tool → watch role for tools that declare one.
func (c Config) WatchRoles() map[string]WatchRole {
	out := map[string]WatchRole{}
	for name, entry := range c.Tools {
		if entry.WatchRole != "" {
			out[name] = entry.WatchRole
		}
	}
	return out
}

// TitleFormats is tool → specialized title format for tools that declare one.
func (c Config) TitleFormats() map[string]TitleFormat {
	out := map[string]TitleFormat{}
	for name, entry := range c.Tools {
		if entry.TitleFormat != "" {
			out[name] = entry.TitleFormat
		}
	}
	return out
}

// ToolsMatching lists live tools satisfying predicate, sorted.
func (c Config) ToolsMatching(predicate func(Entry) bool) []string {
	var out []string
	for name, entry := range c.Tools {
		if predicate(entry) {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

// Labels is tool → action card label for tools that declare one.
func (c Config) Labels() map[string]string {
	out := map[string]string{}
	for name, entry := range c.allEntries() {
		if entry.Label != "" {
			out[name] = entry.Label
		}
	}
	return out
}

// RunningLabels is tool → in-flight label for tools that declare one.
func (c Config) RunningLabels() map[string]string {
	out := map[string]string{}
	for name, entry := range c.allEntries() {
		if entry.RunningLabel != "" {
			out[name] = entry.RunningLabel
		}
	}
	return out
}

// TitleFallbacks is tool → fallback title for tools that declare one.
func (c Config) TitleFallbacks() map[string]string {
	out := map[string]string{}
	for name, entry := range c.allEntries() {
		if entry.TitleFallback != "" {
			out[name] = entry.TitleFallback
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func schemaDirPath(root string) string { return filepath.Join(root, schemaDir) }

func configFilePath(root string) string { return filepath.Join(root, configPath) }
