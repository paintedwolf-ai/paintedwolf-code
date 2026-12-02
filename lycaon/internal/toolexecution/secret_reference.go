package toolexecution

import (
	"context"
	"errors"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/internal/tools"
	"strings"

	"github.com/lycaon/lycaon/internal/secretcap"
)

// SetSecretResolver installs host-side capability substitution.
func (e *Secrets) SetSecretResolver(resolver *secretcap.Service) {
	if e == nil {
		return
	}
	e.secretService = resolver
	if resolver == nil {
		e.secretResolver = nil
		return
	}
	e.secretResolver = resolver.Resolve
}

type secretBindingsContextKey struct{}
type secretBindingLoaderContextKey struct{}

// WithSecretBindings attaches a pre-fetched secret variable snapshot to ctx so
// declaration validation and program execution observe a single consistent view.
func WithSecretBindings(ctx context.Context, bindings map[string]string) context.Context {
	return context.WithValue(ctx, secretBindingsContextKey{}, bindings)
}

// SecretBindingsFrom returns the pre-fetched secret variable snapshot attached
// to ctx, if present.
func SecretBindingsFrom(ctx context.Context) (map[string]string, bool) {
	val, ok := ctx.Value(secretBindingsContextKey{}).(map[string]string)
	return val, ok
}

// WithSecretBindingLoader attaches a lazy single-snapshot secret binding loader
// to ctx so secret-free programs do not query the secret store.
func WithSecretBindingLoader(ctx context.Context, load func() (map[string]string, error)) context.Context {
	return context.WithValue(ctx, secretBindingLoaderContextKey{}, load)
}

// SecretBindingLoaderFrom returns the lazy secret binding loader attached to ctx.
func SecretBindingLoaderFrom(ctx context.Context) (func() (map[string]string, error), bool) {
	val, ok := ctx.Value(secretBindingLoaderContextKey{}).(func() (map[string]string, error))
	return val, ok && val != nil
}

// SecretBindings returns the chat's visible secret variable -> reference map.
func (e *Secrets) SecretBindings(ctx context.Context, projectID, chatSessionID string) (map[string]string, error) {
	if e == nil || e.secretService == nil || strings.TrimSpace(projectID) == "" {
		return nil, nil
	}
	bindings, err := e.secretService.ResolvableVariables(ctx, projectID, chatSessionID)
	if err != nil {
		return nil, err
	}
	if len(bindings) == 0 {
		return nil, nil
	}
	out := make(map[string]string, len(bindings))
	for name, b := range bindings {
		out[name] = b.Reference
	}
	return out, nil
}

// LiveSecretVariables returns the chat's usable secret variable names (capped at 16)
// and the count of omitted names, for refusal alternatives.
func (e *Secrets) LiveSecretVariables(ctx context.Context, projectID, chatSessionID string) ([]string, int, error) {
	if e == nil || e.secretService == nil || strings.TrimSpace(projectID) == "" {
		return nil, 0, nil
	}
	return e.secretService.LiveVariableNames(ctx, projectID, chatSessionID)
}

// resolveSecretReferences resolves only for tools whose contract names the
// outbound screen that reviews the substituted copy.
func (e *Secrets) resolveSecretReferences(
	ctx context.Context,
	tool string,
	args map[string]any,
	tc tools.ToolContext,
) (*secretcap.Resolution, error) {
	if !tc.Invocation.Contract.AcceptsSecretReferences() {
		return &secretcap.Resolution{Arguments: args}, nil
	}
	if resolveRef, ok := args["resolve_secret_references"].(bool); ok && !resolveRef {
		return &secretcap.Resolution{Arguments: args}, nil
	}
	use := secretcap.ReferenceUseInSlots(args, tc.Invocation.Contract.SecretReferenceArgs)
	if use.Malformed {
		return nil, errSecretReferenceMalformed
	}
	if !use.Complete {
		return &secretcap.Resolution{Arguments: args}, nil
	}
	if e == nil || e.secretResolver == nil {
		return nil, errSecretReferenceUnavailable
	}
	return e.secretResolver(ctx, args, secretcap.ResolveContext{
		ProjectID: strings.TrimSpace(tc.Identity.ProjectID), ChatSessionID: tc.ChatSessionID(),
		SessionID: strings.TrimSpace(tc.Identity.SessionID), ToolName: strings.TrimSpace(tool), ToolCallID: tc.Identity.ToolCallID,
		Slots: tc.Invocation.Contract.SecretReferenceArgs,
	})
}

var (
	errSecretReferenceUnavailable = errors.New("secret reference resolver is unavailable")
	// A damaged token would otherwise reach the consumer as literal text.
	errSecretReferenceMalformed = errors.New("secret reference is malformed")
)

func secretReferenceReject(err error) *toolrejection.ToolReject {
	if reject, ok := toolrejection.SecretCapabilityReject(err); ok {
		return reject
	}
	code := "SECRET_REFERENCE_FAILED"
	retryable := false
	switch {
	case errors.Is(err, errSecretReferenceUnavailable):
		code = "SECRET_REFERENCE_UNAVAILABLE"
	case errors.Is(err, errSecretReferenceMalformed):
		code, retryable = "SECRET_REFERENCE_MALFORMED", true
	case errors.Is(err, secretcap.ErrTooManyReferences):
		code, retryable = "SECRET_REFERENCE_LIMIT", true
	}
	reject := &toolrejection.ToolReject{Code: code, Retryable: retryable}
	var limit *secretcap.ReferenceLimitError
	if errors.As(err, &limit) {
		reject.Data = map[string]any{"secret_reference_count": limit.Count, "secret_reference_limit": limit.Limit}
	}
	return reject
}
