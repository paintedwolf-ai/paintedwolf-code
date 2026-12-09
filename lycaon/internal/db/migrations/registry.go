// Package migrations plans and executes explicitly registered released-schema upgrades.
package migrations

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
)

// Baseline identifies a schema independently of the product version.
type Baseline struct {
	Revision int    `json:"revision"`
	Shape    string `json:"shape"`
}

// Step is a reviewed database-only transformation.
type Step struct {
	// Source embeds the actual implementation file or executed SQL definition.
	Source       []byte
	ScratchBytes uint64
	ID           string
	// Revision is the destination revision. The registry resolves From and
	// To from the published and current schemas, and computes Checksum, the
	// SHA-256 of Source; a step to a published revision is sealed to it.
	Revision int
	Checksum string
	// RebuildTables requires foreign-key enforcement off on the migration's
	// held connection while tables are replaced. Execute still checks every
	// foreign key before committing the complete route.
	RebuildTables bool
	From          Baseline
	To            Baseline
	Apply         func(context.Context, *sql.Tx) error
	Validate      func(context.Context, *sql.Tx) error
	RetainedCopy  *RetainedCopy
	// Writes bounds the bytes the step writes to the store being upgraded.
	// A step without it may rewrite the whole store.
	Writes func(ctx context.Context, store DBTX, storeBytes uint64) (uint64, error)
}

// RetainedCopy selects source rows for a new file before an expensive retirement.
// Sources are SQL FROM clauses using the read-only original schema and alias e.
// Unlisted tables are copied completely. After runs before indexes and triggers.
type RetainedCopy struct {
	Sources         map[string]string
	SourceRevisions []int
	ExpectedRows    map[string]string
	After           []string
}

// CopyPlan may precede earlier migrations only for explicitly reviewed source
// shapes sharing the retained tables. The full registered route still executes.
func (p Plan) CopyPlan() *RetainedCopy {
	for _, step := range p.steps {
		if copy := step.RetainedCopy; copy != nil {
			if step.From == p.Source {
				return copy
			}
			if slices.Contains(copy.SourceRevisions, p.Source.Revision) {
				return copy
			}
		}
	}
	return nil
}

// Plan contains a complete route; callers cannot replace its registered steps.
type Plan struct {
	Source                  Baseline `json:"source"`
	Target                  Baseline `json:"target"`
	steps                   []Step
	scratchBytes            uint64
	retainedStoragePrepared bool
	retainedEntryRows       uint64
	retainedTrees           map[string]retainedTree
	retainedStoreBytes      uint64
	retainedPageBytes       uint64
}

// Required reports whether the store needs transformation.
func (p Plan) Required() bool { return len(p.steps) != 0 }

// ScratchBytes is the checked sum of declared migration working-space budgets.
func (p Plan) ScratchBytes() uint64 { return p.scratchBytes }

// WriteBytes bounds what the route writes to a store of storeBytes, summing
// each step's declared bound and counting the whole store for a step that
// declares none.
func (p Plan) WriteBytes(ctx context.Context, store DBTX, storeBytes uint64) (uint64, error) {
	var total uint64
	for _, step := range p.steps {
		written := storeBytes
		if step.Writes != nil {
			var err error
			if written, err = step.Writes(ctx, store, storeBytes); err != nil {
				return 0, fmt.Errorf("estimate migration %s writes: %w", step.ID, err)
			}
		}
		if written > ^uint64(0)-total {
			return 0, fmt.Errorf("migration write estimate overflows at %s", step.ID)
		}
		total += written
	}
	return total, nil
}

// Published is a schema revision some published build holds. Step and
// Checksum identify the step that reaches it; the first revision has none.
type Published struct {
	Baseline
	Step     string `json:"step,omitempty"`
	Checksum string `json:"checksum,omitempty"`
}

// Registry contains the current shape, published shapes, and their upgrade routes.
type Registry struct {
	current   Baseline
	published map[int]Published
	known     map[int]Baseline
	steps     map[int]Step
	byID      map[string]Step
}

var ErrUnsupported = errors.New("unsupported store schema")

// New rejects ambiguous registrations and incomplete routes before any store is opened.
func New(current Baseline, published []Published, steps []Step) (*Registry, error) {
	r := &Registry{current: current, published: map[int]Published{}, known: map[int]Baseline{}, steps: map[int]Step{}, byID: map[string]Step{}}
	for _, entry := range published {
		if existing, ok := r.published[entry.Revision]; ok && existing != entry {
			return nil, fmt.Errorf("published schema revision %d is listed twice", entry.Revision)
		}
		r.published[entry.Revision] = entry
	}
	baselines := []Baseline{current}
	for _, entry := range published {
		baselines = append(baselines, entry.Baseline)
	}
	for _, baseline := range baselines {
		if baseline.Revision < 1 || !validDigest(baseline.Shape) {
			return nil, fmt.Errorf("invalid schema baseline %d", baseline.Revision)
		}
		if existing, ok := r.known[baseline.Revision]; ok && existing != baseline {
			return nil, fmt.Errorf("schema revision %d is published with shape %s, but the current schema has shape %s; advance SchemaVersion and add an adjacent step", baseline.Revision, existing.Shape, current.Shape)
		}
		r.known[baseline.Revision] = baseline
	}
	for _, step := range steps {
		if err := r.register(step); err != nil {
			return nil, err
		}
	}
	for _, entry := range r.published {
		if step, ok := r.steps[entry.Revision-1]; (ok || entry.Step != "") && (step.ID != entry.Step || step.Checksum != entry.Checksum) {
			return nil, fmt.Errorf("published schema revision %d records step %q with checksum %s; registered step %q has checksum %s", entry.Revision, entry.Step, entry.Checksum, step.ID, step.Checksum)
		}
	}
	for _, baseline := range r.known {
		if _, err := r.Plan(baseline); err != nil {
			return nil, err
		}
	}
	return r, nil
}

func (r *Registry) register(step Step) error {
	if strings.TrimSpace(step.ID) == "" || len(step.Source) == 0 || step.Apply == nil {
		return fmt.Errorf("invalid migration registration %q", step.ID)
	}
	sum := sha256.Sum256(step.Source)
	step.Checksum = hex.EncodeToString(sum[:])
	step.Source = append([]byte(nil), step.Source...)
	from, fromKnown := r.known[step.Revision-1]
	to, toKnown := r.known[step.Revision]
	if !fromKnown || !toKnown {
		return fmt.Errorf("migration %q does not connect adjacent known revisions", step.ID)
	}
	step.From, step.To = from, to
	if _, exists := r.steps[step.From.Revision]; exists {
		return fmt.Errorf("duplicate migration from revision %d", step.From.Revision)
	}
	if _, exists := r.byID[step.ID]; exists {
		return fmt.Errorf("duplicate migration ID %q", step.ID)
	}
	r.steps[step.From.Revision], r.byID[step.ID] = step, step
	return nil
}

// Publication is the record release preparation adds for the current revision.
func (r *Registry) Publication() Published {
	entry := Published{Baseline: r.current}
	if step, ok := r.steps[r.current.Revision-1]; ok {
		entry.Step, entry.Checksum = step.ID, step.Checksum
	}
	return entry
}

// sealed reports whether a published build holds the step's destination.
func (r *Registry) sealed(step Step) bool {
	_, ok := r.published[step.To.Revision]
	return ok
}

// Plan refuses unknown shapes and downgrades, including development shapes with a released marker.
func (r *Registry) Plan(source Baseline) (Plan, error) {
	p := Plan{Source: source, Target: r.current}
	if source == r.current {
		return p, nil
	}
	if source.Revision > r.current.Revision || r.known[source.Revision] != source {
		return p, fmt.Errorf("%w: revision %d shape %s", ErrUnsupported, source.Revision, source.Shape)
	}
	for next := source; next != r.current; {
		step, ok := r.steps[next.Revision]
		if !ok {
			return p, fmt.Errorf("%w: no migration from revision %d", ErrUnsupported, next.Revision)
		}
		if step.ScratchBytes > ^uint64(0)-p.scratchBytes {
			return p, fmt.Errorf("migration scratch budget overflows from revision %d", source.Revision)
		}
		p.scratchBytes += step.ScratchBytes
		p.steps = append(p.steps, step)
		next = step.To
	}
	return p, nil
}

func validDigest(value string) bool {
	decoded, err := hex.DecodeString(value)
	return err == nil && len(decoded) == 32 && value == strings.ToLower(value)
}
