// Package grantedpath reads approved filesystem access outside project roots
// from the unified path grant store.
package grantedpath

import (
	"sync"
	"time"

	"github.com/lycaon/lycaon/internal/pathgrant"
)

// Mode is the direction a grant permits.
type Mode string

const (
	// ModeRead permits reads only.
	ModeRead Mode = "read"
	// ModeWrite permits writes and reads of the same path.
	ModeWrite Mode = "write"
)

func (m Mode) access() pathgrant.Access {
	if m == ModeWrite {
		return pathgrant.AccessWrite
	}
	if m == ModeRead {
		return pathgrant.AccessRead
	}
	return ""
}

// Grant is filesystem access a person allowed.
type Grant struct {
	// ID is the shared approval identity.
	ID string
	// SourceCheckpointID identifies the rollback checkpoint of this chat-scoped grant.
	SourceCheckpointID string
	// Path is absolute and canonical.
	Path string
	Mode Mode
	// Tree covers Path and every descendant. Exact grants cover Path only.
	Tree bool
	// ExpiresAt bounds the grant.
	ExpiresAt *time.Time
}

// PathGrantsSource returns active path grants for a chat session and project.
type PathGrantsSource func(session, project string) []pathgrant.Path

// Runtime reads session and durable path grants from the gate's unified store.
type Runtime struct {
	mu         sync.RWMutex
	pathGrants PathGrantsSource
}

// NewRuntime constructs an empty runtime.
func NewRuntime() *Runtime { return &Runtime{} }

// SetPathGrantsSource connects this runtime to the gate's unified path grant store.
func (r *Runtime) SetPathGrantsSource(fn PathGrantsSource) {
	if r == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.pathGrants = fn
}

// Covers reports live authority for a path and mode.
func (r *Runtime) Covers(rootSession, projectID, abs string, mode Mode) (Grant, bool) {
	if r == nil {
		return Grant{}, false
	}
	clean := pathgrant.Canonical(abs)
	if clean == "" {
		return Grant{}, false
	}
	r.mu.RLock()
	pathGrants := r.pathGrants
	r.mu.RUnlock()
	if pathGrants == nil {
		return Grant{}, false
	}
	want := mode.access()
	for _, p := range pathGrants(rootSession, projectID) {
		if pathgrant.CoversCanonicalTarget(p, clean, want) {
			grantMode := ModeRead
			if p.Access == pathgrant.AccessWrite {
				grantMode = ModeWrite
			}
			return Grant{Path: pathgrant.Canonical(p.Path), Mode: grantMode, Tree: p.Tree}, true
		}
	}
	return Grant{}, false
}
