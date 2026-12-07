// Package branchgen tracks opaque incarnation tokens for worker branch trees.
//
// Each Registry carries a random engine-start nonce and a monotonic sequence
// counter per branch root. Tokens advance once per committed tree replacement
// or eviction (create, stacked create, rebuild, recovered rebuild, restore,
// eviction, destroy, or lane-generation change). Cold restarts retire every
// prior token through the new nonce.
package branchgen

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
)

// Registry holds the engine-start nonce and per-branch generation counters.
type Registry struct {
	nonce  string
	mu     sync.RWMutex
	seq    uint64
	byRoot map[string]uint64
}

var processRegistry = New()

// Process returns the process-wide incarnation registry.
func Process() *Registry { return processRegistry }

// New creates an isolated incarnation registry with a fresh random nonce.
func New() *Registry {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic(fmt.Sprintf("branchgen: random nonce: %v", err))
	}
	return &Registry{
		nonce:  hex.EncodeToString(raw[:]),
		byRoot: make(map[string]uint64),
	}
}

func normalizeKey(branchRoot string) string {
	trimmed := strings.TrimSpace(branchRoot)
	if trimmed == "" {
		return ""
	}
	return filepath.Clean(trimmed)
}

func (r *Registry) formatToken(gen uint64, laneGeneration int64) string {
	if laneGeneration > 0 {
		return "inc_" + r.nonce + "_" + strconv.FormatUint(gen, 10) + "_g" + strconv.FormatInt(laneGeneration, 10)
	}
	return "inc_" + r.nonce + "_" + strconv.FormatUint(gen, 10)
}

// Advance increments the incarnation for branchRoot and returns the new token.
// Call only at commit points that created, replaced, or removed a tree.
func (r *Registry) Advance(branchRoot string) string {
	key := normalizeKey(branchRoot)
	if key == "" {
		return ""
	}
	r.mu.Lock()
	r.seq++
	gen := r.seq
	r.byRoot[key] = gen
	r.mu.Unlock()
	return r.formatToken(gen, 0)
}

// Token returns the current opaque incarnation token for branchRoot.
func (r *Registry) Token(branchRoot string) string {
	return r.TokenForLane(branchRoot, 0)
}

// TokenForLane returns the current opaque incarnation token for branchRoot at
// laneGeneration. Any workspace commit on branchRoot or change in
// laneGeneration yields a distinct token.
func (r *Registry) TokenForLane(branchRoot string, laneGeneration int64) string {
	key := normalizeKey(branchRoot)
	if key == "" {
		return ""
	}
	r.mu.RLock()
	gen, ok := r.byRoot[key]
	r.mu.RUnlock()
	if ok {
		return r.formatToken(gen, laneGeneration)
	}
	r.mu.Lock()
	gen, ok = r.byRoot[key]
	if !ok {
		r.seq++
		gen = r.seq
		r.byRoot[key] = gen
	}
	r.mu.Unlock()
	return r.formatToken(gen, laneGeneration)
}
