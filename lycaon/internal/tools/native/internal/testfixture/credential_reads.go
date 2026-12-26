package testfixture

import (
	"context"
	"maps"
	"slices"
	"sync"

	"github.com/lycaon/lycaon/internal/tools"
)

// CredentialReads collects the credential files a chat was recorded as reading.
type CredentialReads struct {
	// Refuse is returned for every record when set.
	Refuse error

	mu    sync.Mutex
	files map[string]string
}

func (*CredentialReads) Start(string)                                      {}
func (*CredentialReads) Current(context.Context, string) (bool, error)     { return true, nil }
func (*CredentialReads) Await(context.Context, tools.CredentialWait) error { return nil }
func (*CredentialReads) ForgetProject(context.Context, string) error       { return nil }
func (*CredentialReads) RetryCoverage(string)                              {}
func (*CredentialReads) Authored(context.Context, tools.AuthoredCredentialValues) error {
	return nil
}

func (r *CredentialReads) Delivered(_ context.Context, read tools.CredentialFileRead) error {
	if r.Refuse != nil {
		return r.Refuse
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.files == nil {
		r.files = map[string]string{}
	}
	r.files[read.Container] += read.Content
	return nil
}

// Files lists the recorded files in order.
func (r *CredentialReads) Files() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Sorted(maps.Keys(r.files))
}

// Content is all text recorded for one file.
func (r *CredentialReads) Content(file string) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.files[file]
}
