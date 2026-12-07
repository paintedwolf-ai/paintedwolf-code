// Package branchgen tracks opaque incarnation tokens for worker branch trees.
//
// Each Registry carries a random engine-start nonce and a per-branch-root
// generation counter. Tokens encode the engine nonce, a digest of the
// canonical branch root path, and the per-root counter (plus optional lane
// generation), so moving a binding to a new root always yields a distinct
// token even when both roots' counters read 1. Cold restarts retire every
// prior token through a new Registry nonce.
package branchgen

import (
	"crypto/rand"
	"crypto/sha256"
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
	byRoot map[string]uint64
	nextID uint64
	subs   map[uint64]func(branchRoot string)
}

// New creates an incarnation registry with a fresh random engine-start nonce.
func New() *Registry {
	var raw [12]byte
	if _, err := rand.Read(raw[:]); err != nil {
		panic(fmt.Sprintf("branchgen: random nonce: %v", err))
	}
	return &Registry{
		nonce:  hex.EncodeToString(raw[:]),
		byRoot: make(map[string]uint64),
		subs:   make(map[uint64]func(branchRoot string)),
	}
}

// Subscribe registers a callback invoked after any branch incarnation advances
// (D22, D29). The returned function unregisters the callback.
func (r *Registry) Subscribe(fn func(branchRoot string)) func() {
	if r == nil || fn == nil {
		return func() {}
	}
	r.mu.Lock()
	if r.subs == nil {
		r.subs = make(map[uint64]func(branchRoot string))
	}
	r.nextID++
	id := r.nextID
	r.subs[id] = fn
	r.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			r.mu.Lock()
			delete(r.subs, id)
			r.mu.Unlock()
		})
	}
}

func normalizeKey(branchRoot string) string {
	trimmed := strings.TrimSpace(branchRoot)
	if trimmed == "" {
		return ""
	}
	return filepath.Clean(trimmed)
}

func rootDigest(cleanRoot string) string {
	sum := sha256.Sum256([]byte(cleanRoot))
	return hex.EncodeToString(sum[:8])
}

func (r *Registry) formatToken(cleanRoot string, gen uint64, laneGeneration int64) string {
	base := "inc_" + r.nonce + "_" + rootDigest(cleanRoot) + "_" + strconv.FormatUint(gen, 10)
	if laneGeneration > 0 {
		return base + "_g" + strconv.FormatInt(laneGeneration, 10)
	}
	return base
}

// Advance increments the incarnation counter for branchRoot and returns the
// new token. Call only at commit points that created, replaced, or removed a
// tree.
func (r *Registry) Advance(branchRoot string) string {
	key := normalizeKey(branchRoot)
	if key == "" {
		return ""
	}
	r.mu.Lock()
	gen := r.byRoot[key] + 1
	r.byRoot[key] = gen
	var listeners []func(string)
	for _, fn := range r.subs {
		listeners = append(listeners, fn)
	}
	r.mu.Unlock()
	token := r.formatToken(key, gen, 0)
	for _, fn := range listeners {
		fn(key)
	}
	return token
}

// Token returns the current opaque incarnation token for branchRoot.
func (r *Registry) Token(branchRoot string) string {
	return r.TokenForLane(branchRoot, 0)
}

// TokenForLane returns the current opaque incarnation token for branchRoot at
// laneGeneration. Any workspace commit on branchRoot, move to a different
// branch root, or change in laneGeneration yields a distinct token.
func (r *Registry) TokenForLane(branchRoot string, laneGeneration int64) string {
	key := normalizeKey(branchRoot)
	if key == "" {
		return ""
	}
	r.mu.RLock()
	gen, ok := r.byRoot[key]
	r.mu.RUnlock()
	if ok {
		return r.formatToken(key, gen, laneGeneration)
	}
	r.mu.Lock()
	gen, ok = r.byRoot[key]
	if !ok {
		gen = 1
		r.byRoot[key] = gen
	}
	r.mu.Unlock()
	return r.formatToken(key, gen, laneGeneration)
}
