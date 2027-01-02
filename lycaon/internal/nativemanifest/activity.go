package nativemanifest

import (
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/pkg/api"
)

// When an activity entry applies. Entries of a command or operation are tried
// in declaration order within their stage: first the always, read-only and
// not-read-only entries; then, for an execution that mutates, the mutation
// entries; then, for one that does not, the otherwise entries. An execution
// no entry presents takes the presentation its typed effect facts select
// (lycaon/internal/invocation).
const (
	ActivityAlways      = "always"
	ActivityReadOnly    = "read_only"
	ActivityNotReadOnly = "not_read_only"
	ActivityMutation    = "mutation"
	ActivityOtherwise   = "otherwise"
)

// Activity roles. A row is primary unless its entry declares another role.
// A support row backs a primary one; a container row holds its children.
const (
	ActivityRolePrimary   = "primary"
	ActivityRoleContext   = "context"
	ActivityRoleSupport   = "support"
	ActivityRoleContainer = "container"
)

// Presentations command_activity.defaults declares for executions that no
// command or operation entry presents, keyed by the typed fact selecting each.
const (
	ActivityDefaultBackgroundJob = "background_job"
	ActivityDefaultConstruct     = "construct"
	ActivityDefaultMutation      = "mutation"
	ActivityDefaultNetwork       = "network"
	ActivityDefaultRead          = "read"
	ActivityDefaultFilter        = "filter"
	ActivityDefaultRun           = "run"
)

var activityDefaultKeys = []string{
	ActivityDefaultBackgroundJob, ActivityDefaultConstruct, ActivityDefaultMutation,
	ActivityDefaultNetwork, ActivityDefaultRead, ActivityDefaultFilter, ActivityDefaultRun,
}

// ActivityEntry declares how executions of a command or native operation
// present in command activity rows. The command language catalog declares
// it per command (activity) and native-operations.yaml per operation that is
// not also a catalog command (command_activity.operations). Group and label are display
// copy Den shows as written.
type ActivityEntry struct {
	When  string `yaml:"when" json:"when"`
	Group string `yaml:"group" json:"group"`
	// HeadlineTier ranks the entry's display group within its phase when naming
	// a span of activities (0 = setup/bookkeeping, 1 = main work, 2 = codebase-wide).
	HeadlineTier int                      `yaml:"headline_tier,omitempty" json:"headline_tier,omitempty"`
	Label        string                   `yaml:"label" json:"label"`
	Phase        api.CommandActivityPhase `yaml:"phase" json:"phase"`
	Role         string                   `yaml:"role,omitempty" json:"role,omitempty"`
	// Process marks an external process launch, whose row shows its command.
	Process bool `yaml:"process,omitempty" json:"process,omitempty"`
	// NeedsReads applies the entry only when the execution names read paths.
	NeedsReads bool `yaml:"needs_reads,omitempty" json:"needs_reads,omitempty"`
	// Standalone applies the entry only outside a pipeline stage.
	Standalone bool   `yaml:"standalone,omitempty" json:"standalone,omitempty"`
	Subject    string `yaml:"subject,omitempty" json:"subject,omitempty"`
}

// ActivitySubject describes the argument displayed after the read paths.
type ActivitySubject struct {
	Argument  string
	Fallback  string
	Separator string
}

func (e ActivityEntry) SubjectFormat() (ActivitySubject, bool) {
	switch e.Subject {
	case "":
		return ActivitySubject{}, true
	case "focus":
		return ActivitySubject{Argument: e.Subject, Fallback: "task", Separator: " — "}, true
	case "bundle":
		return ActivitySubject{Argument: e.Subject, Separator: " · "}, true
	default:
		return ActivitySubject{}, false
	}
}

// Validate refuses an entry with an unknown stage, phase or role, or without
// display copy.
func (e ActivityEntry) Validate() error {
	switch e.When {
	case ActivityAlways, ActivityReadOnly, ActivityNotReadOnly, ActivityMutation, ActivityOtherwise:
	default:
		return fmt.Errorf("activity when %q is not declared", e.When)
	}
	if !slices.Contains(api.AllCommandActivityPhaseValues(), e.Phase) {
		return fmt.Errorf("activity phase %q is not declared", e.Phase)
	}
	switch e.Role {
	case "", ActivityRoleContext, ActivityRoleSupport, ActivityRoleContainer:
	default:
		return fmt.Errorf("activity role %q is not declared", e.Role)
	}
	if _, ok := e.SubjectFormat(); !ok {
		return fmt.Errorf("activity subject %q is not declared", e.Subject)
	}
	if e.HeadlineTier < 0 || e.HeadlineTier > 2 {
		return fmt.Errorf("activity headline_tier %d must be between 0 and 2", e.HeadlineTier)
	}
	if strings.TrimSpace(e.Group) == "" || strings.TrimSpace(e.Label) == "" {
		return fmt.Errorf("activity entry needs a group and a label")
	}
	return nil
}

// RowRole is the entry's declared row role.
func (e ActivityEntry) RowRole() string {
	if e.Role == "" {
		return ActivityRolePrimary
	}
	return e.Role
}

// CommandActivity is one manifest's command activity presentation.
type CommandActivity struct {
	// Operations presents executions of operations that are not command
	// language catalog commands.
	Operations map[string][]ActivityEntry `yaml:"operations"`
	// Defaults presents executions no entry presents.
	Defaults map[string]ActivityEntry `yaml:"defaults"`
	// Retired presents stored executions of commands and operations no caller
	// can run any more. It never makes one runnable.
	Retired RetiredActivity `yaml:"retired"`
}

// RetiredActivity is the presentation history keeps for retired forms.
type RetiredActivity struct {
	Commands   map[string][]ActivityEntry          `yaml:"commands"`
	Operations map[string]RetiredOperationActivity `yaml:"operations"`
}

// RetiredOperationActivity presents a retired operation. Owner is the owner
// its receipts recorded, when the manifest declared one.
type RetiredOperationActivity struct {
	Owner   string          `yaml:"owner,omitempty"`
	Entries []ActivityEntry `yaml:"entries"`
}

// ValidateCommandActivity checks known operation names and every entry.
func (c Config) ValidateCommandActivity(known func(string) bool) error {
	for _, key := range activityDefaultKeys {
		entry, ok := c.CommandActivity.Defaults[key]
		if !ok {
			return fmt.Errorf("command_activity.defaults: %q is not declared", key)
		}
		if err := entry.Validate(); err != nil {
			return fmt.Errorf("command_activity.defaults[%s]: %w", key, err)
		}
	}
	for key := range c.CommandActivity.Defaults {
		if !slices.Contains(activityDefaultKeys, key) {
			return fmt.Errorf("command_activity.defaults: unknown fact %q", key)
		}
	}
	for operation, entries := range c.CommandActivity.Operations {
		if !known(operation) && !c.HasOperation(operation) {
			return fmt.Errorf("command_activity.operations: unknown operation %q", operation)
		}
		if err := validateActivityEntries("operations["+operation+"]", entries); err != nil {
			return err
		}
	}
	for operation, retired := range c.CommandActivity.Retired.Operations {
		if known(operation) || c.HasOperation(operation) {
			return fmt.Errorf("command_activity.retired.operations: %q is a live operation", operation)
		}
		if err := validateActivityEntries("retired.operations["+operation+"]", retired.Entries); err != nil {
			return err
		}
	}
	for command, entries := range c.CommandActivity.Retired.Commands {
		if _, declared := c.CommandActivity.Retired.Operations[command]; declared {
			return fmt.Errorf("command_activity.retired: %q is declared as a command and as an operation", command)
		}
		if err := validateActivityEntries("retired.commands["+command+"]", entries); err != nil {
			return err
		}
	}
	return nil
}

func validateActivityEntries(at string, entries []ActivityEntry) error {
	if len(entries) == 0 {
		return fmt.Errorf("command_activity.%s: no entries", at)
	}
	for i, entry := range entries {
		if err := entry.Validate(); err != nil {
			return fmt.Errorf("command_activity.%s[%d]: %w", at, i, err)
		}
	}
	return nil
}
