package managedwrite

import (
	"context"

	"github.com/lycaon/lycaon/internal/secretcap"
	"github.com/lycaon/lycaon/internal/tools"
)

// ResolveRequest carries the validated, opaque operands and target identity to
// the single host secret-resolution and file-screen boundary.
type ResolveRequest struct {
	Command           string
	TargetDisplayPath string
	TargetAbsPath     string
	Operands          []SecretOperand
	LineOriented      bool
}

// Resolver is the single auditable host boundary that checks file-write secret
// grants/posture, resolves approved opaque references privately, checks unsafe
// line bytes when LineOriented, and prechecks held handoffs.
type Resolver interface {
	ResolveForFileWrite(ctx context.Context, tc tools.ToolContext, req ResolveRequest) (*secretcap.Resolution, error)
}

// ResolverFunc adapts a function to Resolver.
type ResolverFunc func(ctx context.Context, tc tools.ToolContext, req ResolveRequest) (*secretcap.Resolution, error)

func (f ResolverFunc) ResolveForFileWrite(ctx context.Context, tc tools.ToolContext, req ResolveRequest) (*secretcap.Resolution, error) {
	return f(ctx, tc, req)
}

type resolverContextKey struct{}

// WithResolver attaches the host file-write secret resolver to ctx.
func WithResolver(ctx context.Context, resolver Resolver) context.Context {
	return context.WithValue(ctx, resolverContextKey{}, resolver)
}

// ResolverFrom retrieves the host file-write secret resolver from ctx.
func ResolverFrom(ctx context.Context) Resolver {
	r, _ := ctx.Value(resolverContextKey{}).(Resolver)
	return r
}
