package recordrelations

import (
	"errors"
	"fmt"
	"slices"
)

// WatchKind classifies a watchable relation as state or occurrence.
type WatchKind string

const (
	WatchKindState      WatchKind = "state"
	WatchKindOccurrence WatchKind = "occurrence"
)

// WatchContract classifies how a revision input advances.
type WatchContract string

const (
	WatchContractTransactional WatchContract = "transactional"
	WatchContractObserved      WatchContract = "observed"
	// WatchContractSnapshot is a store in memory that a statement reads as of the
	// same moment as the host store, so a write meanwhile cannot spoil the look.
	WatchContractSnapshot WatchContract = "snapshot"
	WatchContractClock    WatchContract = "clock"
)

// WatchScope is the ordering scope for a watchable relation.
type WatchScope string

const (
	WatchScopeSession       WatchScope = "session"
	WatchScopeParentSession WatchScope = "parent_session"
	WatchScopeProject       WatchScope = "project"
)

// WatchKeyStability classifies whether a unique key survives unrelated edits.
type WatchKeyStability string

const (
	WatchKeyStable     WatchKeyStability = "stable"
	WatchKeyPositional WatchKeyStability = "positional"
)

// WatchKeyDisclosure controls whether removed key values may be retained.
type WatchKeyDisclosure string

const (
	WatchKeyRetained WatchKeyDisclosure = "retained"
	WatchKeyHashed   WatchKeyDisclosure = "hashed"
)

// WatchUnwatchableReason is the closed set of catalog reasons why a relation
// is never watchable.
type WatchUnwatchableReason string

const (
	UnwatchableHostOperation WatchUnwatchableReason = "host_operation"
	UnwatchableFeedsDelivery WatchUnwatchableReason = "feeds_delivery"
	UnwatchablePreviewSource WatchUnwatchableReason = "preview_source"
	UnwatchableHistory       WatchUnwatchableReason = "history"
	UnwatchableWithheld      WatchUnwatchableReason = "withheld"
)

var (
	watchKinds          = []WatchKind{WatchKindState, WatchKindOccurrence}
	watchContracts      = []WatchContract{WatchContractTransactional, WatchContractObserved, WatchContractSnapshot, WatchContractClock}
	watchScopes         = []WatchScope{WatchScopeSession, WatchScopeParentSession, WatchScopeProject}
	watchKeyStabilities = []WatchKeyStability{WatchKeyStable, WatchKeyPositional}
	watchKeyDisclosures = []WatchKeyDisclosure{WatchKeyRetained, WatchKeyHashed}
	unwatchableReasons  = []WatchUnwatchableReason{
		UnwatchableHostOperation,
		UnwatchableFeedsDelivery,
		UnwatchablePreviewSource,
		UnwatchableHistory,
		UnwatchableWithheld,
	}
)

// WatchRevisionInput declares one revision input advancing a watchable relation.
type WatchRevisionInput struct {
	Store    string        `yaml:"store"`
	Table    string        `yaml:"table,omitempty"`
	Contract WatchContract `yaml:"contract"`
	// ClockColumn is a duration in milliseconds that the reader counts up to
	// the evaluation's reading of time.
	ClockColumn string `yaml:"clock_column,omitempty"`
	Generated   bool   `yaml:"generated,omitempty"`
}

// WatchSinceOpen declares which occurrences --since open replays: those of one
// kind whose StateKey names a row of StateRelation in OpenState.
type WatchSinceOpen struct {
	EventValue    string `yaml:"event_value"`
	StateRelation Name   `yaml:"state_relation"`
	StateKey      string `yaml:"state_key"`
	OpenState     string `yaml:"open_state"`
}

// WatchKey declares one unique key on a watchable relation.
type WatchKey struct {
	Columns    []string           `yaml:"columns"`
	Stability  WatchKeyStability  `yaml:"stability"`
	Disclosure WatchKeyDisclosure `yaml:"disclosure"`
}

// WatchKindEntry declares one kind value on a question relation (tasks, events, requirements).
type WatchKindEntry struct {
	Kind                string               `yaml:"kind"`
	RevisionInputs      []WatchRevisionInput `yaml:"revision_inputs,omitempty"`
	InapplicableColumns []string             `yaml:"inapplicable_columns,omitempty"`
}

// Watch is the closed watch: metadata block on a record relation catalog entry.
type Watch struct {
	Kind              WatchKind              `yaml:"kind,omitempty"`
	UnwatchableReason WatchUnwatchableReason `yaml:"unwatchable_reason,omitempty"`
	RevisionInputs    []WatchRevisionInput   `yaml:"revision_inputs,omitempty"`
	Coalesce          string                 `yaml:"coalesce,omitempty"` // "" | "newest"
	RevisionScope     WatchScope             `yaml:"revision_scope,omitempty"`
	OccurrenceKey     string                 `yaml:"occurrence_key,omitempty"`
	Epoch             string                 `yaml:"epoch,omitempty"`
	Retention         int                    `yaml:"retention,omitempty"`
	SinceOpen         *WatchSinceOpen        `yaml:"since_open,omitempty"`
	Keys              []WatchKey             `yaml:"keys,omitempty"`
	SnapshotScoped    []string               `yaml:"snapshot_scoped,omitempty"`
	Kinds             []WatchKindEntry       `yaml:"kinds,omitempty"`
}

func (w *Watch) validate() error {
	if w == nil {
		return nil
	}
	if w.UnwatchableReason != "" {
		if !slices.Contains(unwatchableReasons, w.UnwatchableReason) {
			return fmt.Errorf("unknown watch.unwatchable_reason %q", w.UnwatchableReason)
		}
		if w.Kind != "" || len(w.RevisionInputs) > 0 {
			return errors.New("unwatchable relation must not declare watch.kind or watch.revision_inputs")
		}
		return nil
	}
	if !slices.Contains(watchKinds, w.Kind) {
		return fmt.Errorf("unknown watch.kind %q", w.Kind)
	}
	if !slices.Contains(watchScopes, w.RevisionScope) {
		return fmt.Errorf("unknown watch.revision_scope %q", w.RevisionScope)
	}
	if w.Coalesce != "" && w.Coalesce != "newest" {
		return fmt.Errorf("unknown watch.coalesce %q", w.Coalesce)
	}
	for _, inp := range w.RevisionInputs {
		if inp.Store == "" {
			return errors.New("watch.revision_inputs entry requires store")
		}
		if !slices.Contains(watchContracts, inp.Contract) {
			return fmt.Errorf("unknown watch.revision_inputs contract %q", inp.Contract)
		}
		if w.Kind == WatchKindOccurrence && inp.Contract == WatchContractObserved {
			return errors.New("occurrence relation cannot use observed revision_input")
		}
	}
	if w.Kind == WatchKindOccurrence {
		if w.OccurrenceKey == "" || w.Epoch == "" {
			return errors.New("occurrence relation requires watch.occurrence_key and watch.epoch")
		}
	}
	for _, k := range w.Keys {
		if len(k.Columns) == 0 {
			return errors.New("watch.keys entry requires at least one column")
		}
		if !slices.Contains(watchKeyStabilities, k.Stability) {
			return fmt.Errorf("unknown watch.keys stability %q", k.Stability)
		}
		if !slices.Contains(watchKeyDisclosures, k.Disclosure) {
			return fmt.Errorf("unknown watch.keys disclosure %q", k.Disclosure)
		}
	}
	for _, ke := range w.Kinds {
		if ke.Kind == "" {
			return errors.New("watch.kinds entry requires kind")
		}
	}
	return nil
}

func (w *Watch) namedColumns() []string {
	if w == nil {
		return nil
	}
	var cols []string
	if w.OccurrenceKey != "" {
		cols = append(cols, w.OccurrenceKey)
	}
	if w.Epoch != "" {
		cols = append(cols, w.Epoch)
	}
	for _, inp := range w.RevisionInputs {
		if inp.ClockColumn != "" {
			cols = append(cols, inp.ClockColumn)
		}
	}
	for _, k := range w.Keys {
		cols = append(cols, k.Columns...)
	}
	cols = append(cols, w.SnapshotScoped...)
	if w.SinceOpen != nil {
		cols = append(cols, w.SinceOpen.StateKey)
	}
	for _, ke := range w.Kinds {
		cols = append(cols, ke.InapplicableColumns...)
	}
	return cols
}
