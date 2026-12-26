package tools

import (
	"context"
	"log/slog"
	"strings"
	"time"

	"github.com/lycaon/lycaon/internal/fspath"
	"github.com/lycaon/lycaon/internal/observability"
	"github.com/lycaon/lycaon/internal/protectedpath"
	"github.com/lycaon/lycaon/internal/secretharvest"
)

// CredentialFiles indexes credential bindings and records attributed delivery.
type CredentialFiles interface {
	// Start begins indexing the project's roots without waiting for them.
	Start(projectID string)
	// Current reports whether every admitted root of the project is current
	// without waiting for any build, refresh, or watcher publication.
	Current(ctx context.Context, projectID string) (bool, error)
	// Await returns once every admitted root of the project is current.
	Await(ctx context.Context, wait CredentialWait) error
	ForgetProject(ctx context.Context, projectID string) error
	// RetryCoverage clears preserved coverage and transient failures so a
	// person's new prompt attempts a fresh full pass.
	RetryCoverage(projectID string)
	// Delivered records the session's exposure to a credential file.
	Delivered(ctx context.Context, read CredentialFileRead) error
	// Authored records values the model already holds.
	Authored(ctx context.Context, written AuthoredCredentialValues) error
}

// CredentialWait names the project a caller waits on and the session, when
// there is one, that is shown the wait.
// The waiting call's identity comes from its context; Role names the role of
// a tool call's session, which the context does not carry.
type CredentialWait struct {
	ProjectID, SessionID string
	Role                 observability.CallRole
	ObserveRootWait      func(CredentialRootWait)
}

// CredentialRootWait describes one completed wait on an active root pass.
type CredentialRootWait struct {
	RootID    string
	Duration  time.Duration
	Failed    bool
	Withdrawn bool
}

// CredentialFileRead is the text one read delivered from a credential file.
// RootID and Path are empty for a file outside the attached roots.
type CredentialFileRead struct {
	ProjectID, SessionID, RootSessionID string
	RootID, Path                        string
	Container                           string
	Content                             string
}

// AuthoredCredentialValues are the bindings of one credential-file write whose
// bytes appear literally in the call's reference-bearing arguments.
type AuthoredCredentialValues struct {
	ProjectID, RootSessionID, SessionID, ToolCallID string
	RootID, Path                                    string
	Values                                          []string
}

// CredentialPath returns the path that makes a file a credential file: its own,
// relative to its attached root, or that of the file a link leads to.
func (tc ToolContext) CredentialPath(absPath string) (string, bool) {
	for _, path := range []string{absPath, fspath.CanonicalPath(absPath)} {
		if _, rel, ok := tc.SourceLocation(path); ok {
			path = rel
		}
		if protectedpath.IsCredentialFile(path) {
			return path, true
		}
	}
	return "", false
}

// ObserveCredentialDelivery records content delivered from a credential path.
func (tc ToolContext) ObserveCredentialDelivery(ctx context.Context, absPath, displayPath, content string) error {
	if tc.Effects.CredentialFiles == nil || content == "" {
		return nil
	}
	read := CredentialFileRead{
		ProjectID: tc.Identity.ProjectID, SessionID: tc.Identity.SessionID, RootSessionID: tc.ChatSessionID(),
		Container: displayPath, Content: content,
	}
	credential, ok := tc.CredentialPath(absPath)
	if !ok {
		return nil
	}
	if !protectedpath.IsCredentialFile(displayPath) {
		read.Container = credential
	}
	if root, path, ok := tc.SourceLocation(absPath); ok {
		read.RootID, read.Path = root.ID, path
	}
	return tc.Effects.CredentialFiles.Delivered(ctx, read)
}

// RecordModelAuthoredCredentials records the bindings of a landed credential
// file that appear literally in this call's arguments. A resolved reference
// never qualifies: the arguments hold its token.
func (tc ToolContext) RecordModelAuthoredCredentials(ctx context.Context, absPath string, content []byte) {
	if tc.Effects.CredentialFiles == nil || tc.Identity.ProjectID == "" || len(content) == 0 {
		return
	}
	root, path, ok := tc.SourceLocation(absPath)
	if !ok || !protectedpath.IsCredentialFile(path) {
		return
	}
	emitted := argumentStrings(tc.Effects.CanonicalArgs)
	if len(emitted) == 0 {
		return
	}
	var values []string
	for _, pair := range secretharvest.ParseContainer(path, content) {
		for _, text := range emitted {
			if strings.Contains(text, pair.Value) {
				values = append(values, pair.Value)
				break
			}
		}
	}
	if len(values) == 0 {
		return
	}
	err := tc.Effects.CredentialFiles.Authored(context.WithoutCancel(ctx), AuthoredCredentialValues{
		ProjectID: tc.Identity.ProjectID, RootSessionID: tc.ChatSessionID(),
		SessionID: tc.Identity.SessionID, ToolCallID: tc.Identity.ToolCallID,
		RootID: root.ID, Path: path, Values: values,
	})
	if err != nil {
		// Unrecorded authorship leaves the values to the harvest, which asks.
		slog.WarnContext(ctx, "credential authorship not recorded",
			"component", "secret_harvest", "tool_call_id", tc.Identity.ToolCallID, "error", err)
	}
}

// argumentStrings lists every string the model supplied in its arguments.
func argumentStrings(value any) []string {
	var out []string
	var walk func(any)
	walk = func(value any) {
		switch typed := value.(type) {
		case string:
			if typed != "" {
				out = append(out, typed)
			}
		case []string:
			for _, item := range typed {
				walk(item)
			}
		case []any:
			for _, item := range typed {
				walk(item)
			}
		case map[string]any:
			for _, item := range typed {
				walk(item)
			}
		}
	}
	walk(value)
	return out
}
