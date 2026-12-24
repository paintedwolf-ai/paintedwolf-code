// Package secretharvest holds protected values for exact-match screening.
package secretharvest

import (
	"slices"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/lycaon/lycaon/internal/secretmatch"
)

// MaxValuesPerContainer bounds one container's contribution.
const MaxValuesPerContainer = 256

// Value is one value held for its provenance.
type Value struct {
	// Name identifies the original binding.
	Name string
	// Container identifies the protected source.
	Container string
	// Fingerprint is the device-keyed identity shared with the shape lens.
	Fingerprint secretmatch.SecretFingerprint
	// RuleID and Title keep the identity the value was first recognized under.
	RuleID string
	Title  string
	// Source names which lens established the value as a secret.
	Source secretmatch.RedactionSource
	// Reference is the managed capability that can replace the raw value.
	Reference string
	// Retired marks bytes no longer held by their active source.
	Retired bool
	// NonDisclosable prevents this exact value from crossing the model boundary.
	NonDisclosable bool
	secret         string
}

// Secret returns the raw value for exact matching.
func (v Value) Secret() string { return v.secret }

// Runtime holds session evidence and retained project file bindings.
type Runtime struct {
	mu sync.RWMutex
	// Eviction would remove active screening evidence.
	fileStore    fileValueStore
	byFile       map[fileIdentity]map[string]Value
	retiredFiles map[string]map[string]Value
	bySession    map[string]map[string]Value // root session → secret → Value
	// projects caches each session tree's project; a tree never changes project.
	projects  map[string]string
	projectOf func(rootSessionID string) string
	fp        *secretmatch.Fingerprinter
	// generation increases when a tree gains evidence.
	generation map[string]uint64
	observers  []func(rootSessionID string, generation uint64)
	// filesChanged is told the project whose file bindings changed.
	filesChanged func(projectID string)
}

// NewRuntime returns an empty harvest store.
func NewRuntime(fp *secretmatch.Fingerprinter) *Runtime {
	return &Runtime{
		byFile:       map[fileIdentity]map[string]Value{},
		retiredFiles: map[string]map[string]Value{},
		bySession:    map[string]map[string]Value{},
		projects:     map[string]string{},
		generation:   map[string]uint64{},
		fp:           fp,
	}
}

// SetProjectResolver names the project a session tree belongs to, so a
// project-scoped screen reads only that project's evidence.
func (r *Runtime) SetProjectResolver(projectOf func(rootSessionID string) string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.projectOf = projectOf
}

// OnGrowth registers an unlocked evidence-growth callback.
func (r *Runtime) OnGrowth(fn func(rootSessionID string, generation uint64)) {
	if r == nil || fn == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.observers = append(r.observers, fn)
}

// OnFilesChanged registers an unlocked callback for a project's file bindings.
func (r *Runtime) OnFilesChanged(fn func(projectID string)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.filesChanged = fn
}

// Advance moves the tree's evidence clock for a source outside the session,
// whose values are not copied into every chat.
func (r *Runtime) Advance(rootSessionID string) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.generation[rootSessionID]++
	return r.generation[rootSessionID]
}

// ContainerRead is the exact content one read delivered from a credential file.
type ContainerRead struct {
	RootSessionID, ProjectID string
	// Container names the file as the read addressed it.
	Container string
	Content   []byte
	// Held reports bytes already accounted for: model-authored or managed.
	Held func(secretmatch.SecretFingerprint) bool
}

// Harvest records the bindings of a credential file read that no stronger
// evidence already accounts for.
func (r *Runtime) Harvest(read ContainerRead) []Value {
	if r == nil || strings.TrimSpace(read.RootSessionID) == "" {
		return nil
	}
	pairs := ParseContainer(read.Container, read.Content)
	if len(pairs) == 0 {
		return nil
	}
	r.BindSessionProject(read.RootSessionID, read.ProjectID)
	values := make([]Value, 0, len(pairs))
	for _, p := range pairs {
		if read.Held != nil && r.fp != nil && read.Held(r.fp.Fingerprint(p.Value)) {
			continue
		}
		values = append(values, Value{
			Name:      p.Name,
			Container: read.Container,
			RuleID:    secretmatch.HarvestRuleID,
			Title:     "A value from " + read.Container,
			Source:    secretmatch.SourceContainerHarvest,
			secret:    p.Value,
		})
	}
	return r.add(read.RootSessionID, values)
}

// BindSessionProject scopes file evidence and later transcript sweeps to this chat.
func (r *Runtime) BindSessionProject(rootSessionID, projectID string) {
	if strings.TrimSpace(projectID) == "" || strings.TrimSpace(rootSessionID) == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.projects[rootSessionID] = projectID
}

// Remember adds confirmed values to exact-match screening.
func (r *Runtime) Remember(rootSessionID string, items ...secretmatch.Remembered) []Value {
	if r == nil || strings.TrimSpace(rootSessionID) == "" || len(items) == 0 {
		return nil
	}
	return r.add(rootSessionID, rememberedValues(items))
}

// Restore returns values to a tree without announcing growth: the sweep that
// kept them is the one that asks.
func (r *Runtime) Restore(rootSessionID string, items ...secretmatch.Remembered) {
	r.hold(rootSessionID, rememberedValues(items))
}

func rememberedValues(items []secretmatch.Remembered) []Value {
	values := make([]Value, 0, len(items))
	for _, item := range items {
		if utf8.RuneCountInString(item.Secret) < secretmatch.MinNeedleRunes(item.NonDisclosable) {
			// Values below the match floor add no screening evidence.
			continue
		}
		source := item.Source
		if source == "" {
			source = secretmatch.SourceRememberedMatch
		}
		values = append(values, Value{
			Name:           item.Name,
			Container:      item.Origin,
			RuleID:         item.RuleID,
			Title:          item.Title,
			Source:         source,
			Reference:      item.Reference,
			Retired:        item.Retired,
			NonDisclosable: item.NonDisclosable,
			secret:         item.Secret,
		})
	}
	return values
}

// stronger reports whether held evidence outranks a candidate for the same
// bytes: protected over disclosable, live over retired, referenced over bare.
func stronger(held, candidate Value) bool {
	if held.NonDisclosable != candidate.NonDisclosable {
		return held.NonDisclosable
	}
	if held.Retired != candidate.Retired {
		return candidate.Retired
	}
	return held.Reference != "" && candidate.Reference == ""
}

// add announces new evidence.
func (r *Runtime) add(rootSessionID string, values []Value) []Value {
	if len(values) == 0 {
		return nil
	}
	out, generation, grown := r.hold(rootSessionID, values)
	if grown {
		r.mu.RLock()
		observers := slices.Clone(r.observers)
		r.mu.RUnlock()
		for _, observe := range observers {
			observe(rootSessionID, generation)
		}
	}
	return out
}

// hold advances the generation only for new evidence.
func (r *Runtime) hold(rootSessionID string, values []Value) (out []Value, generation uint64, grown bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	sess := r.bySession[rootSessionID]
	if sess == nil {
		sess = map[string]Value{}
		r.bySession[rootSessionID] = sess
	}
	for _, v := range values {
		if r.fp != nil {
			v.Fingerprint = r.fp.Fingerprint(v.secret)
		}
		held, known := sess[v.secret]
		if !known {
			grown = true
		} else if stronger(held, v) {
			out = append(out, held)
			continue
		}
		sess[v.secret] = v
		out = append(out, v)
	}
	if grown {
		r.generation[rootSessionID]++
	}
	return out, r.generation[rootSessionID], grown
}

// Has reports whether the session tree harvested this fingerprint.
func (r *Runtime) Has(rootSessionID string, fp secretmatch.SecretFingerprint) bool {
	if r == nil || fp == "" || strings.TrimSpace(rootSessionID) == "" {
		return false
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	for _, v := range r.bySession[rootSessionID] {
		if v.Fingerprint == fp {
			return true
		}
	}
	return false
}

// ValuesFor returns the session tree's harvested values.
func (r *Runtime) ValuesFor(rootSessionID string) []Value {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	sess := r.bySession[rootSessionID]
	out := make([]Value, 0, len(sess))
	for _, v := range sess {
		out = append(out, v)
	}
	return out
}

// ValuesForProject returns the evidence of every session tree in one project,
// for screens attributed to a project without a chat.
func (r *Runtime) ValuesForProject(projectID string) []Value {
	if r == nil || strings.TrimSpace(projectID) == "" {
		return nil
	}
	r.mu.RLock()
	resolve := r.projectOf
	var unbound []string
	for root := range r.bySession {
		if _, ok := r.projects[root]; !ok {
			unbound = append(unbound, root)
		}
	}
	r.mu.RUnlock()
	// Resolution may read the store, so it runs outside the lock.
	resolved := make(map[string]string, len(unbound))
	if resolve != nil {
		for _, root := range unbound {
			if project := resolve(root); project != "" {
				resolved[root] = project
			}
		}
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	for root, project := range resolved {
		r.projects[root] = project
	}
	out := r.fileValuesLocked(projectID)
	for root, sess := range r.bySession {
		if r.projects[root] != projectID {
			continue
		}
		for _, v := range sess {
			out = append(out, v)
		}
	}
	return out
}

// AllValues supports screens without session attribution.
func (r *Runtime) AllValues() []Value {
	if r == nil {
		return nil
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	out := r.fileValuesLocked("")
	for _, sess := range r.bySession {
		for _, v := range sess {
			out = append(out, v)
		}
	}
	return out
}

// Forget drops a session tree's harvested values.
func (r *Runtime) Forget(rootSessionID string) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.bySession, rootSessionID)
	delete(r.projects, rootSessionID)
}
