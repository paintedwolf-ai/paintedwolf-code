package tools

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"sync"

	"github.com/lycaon/lycaon/internal/agentpolicy"
	"github.com/lycaon/lycaon/internal/policycode"
	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/internal/toolrejection"
	"github.com/lycaon/lycaon/pkg/api"
)

// AgentPolicyCheck is frozen from the request that proposed the operation.
type AgentPolicyCheck func(context.Context, []agentpolicy.Target) error

// AgentPolicyBinding seals candidate authentication against the final request.
type AgentPolicyBinding func([]api.Message) AgentPolicyCheck

type agentPolicyKey struct{}

func WithAgentPolicy(ctx context.Context, check AgentPolicyCheck) context.Context {
	return context.WithValue(ctx, agentPolicyKey{}, check)
}

// CheckPathPolicy checks the most specific attached root of a resolved path.
func (tc ToolContext) CheckPathPolicy(ctx context.Context, path string, mutation bool) error {
	return tc.CheckPolicyTargets(ctx, []agentpolicy.Target{{Path: path, Mutation: mutation}})
}

// CheckPolicyTargets reviews all endpoints in one pre-effect policy snapshot.
func (tc ToolContext) CheckPolicyTargets(ctx context.Context, targets []agentpolicy.Target) error {
	check, _ := ctx.Value(agentPolicyKey{}).(AgentPolicyCheck)
	if check == nil {
		return nil
	}
	var bound []agentpolicy.Target
	seen := map[agentpolicy.Target]bool{}
	for _, target := range targets {
		if target.Path == "" {
			continue
		}
		if !filepath.IsAbs(target.Path) {
			return fmt.Errorf("policy admission requires a resolved absolute path")
		}
		target = tc.branchPolicyTarget(target)
		if target.RootID != "" {
			root, ok := projectroot.RootRefByID(tc.Source.Roots, target.RootID)
			if !ok {
				return fmt.Errorf("policy root %q: %w", target.RootID, projectroot.ErrUnknownRootLabel)
			}
			if !policyPathWithinRoot(root.Path, target.Path) {
				return fmt.Errorf("policy root %q: %w", target.RootID, projectroot.ErrPathEscape)
			}
		} else {
			var rootPath string
			for _, root := range tc.Source.Roots {
				if policyPathWithinRoot(root.Path, target.Path) && len(root.Path) > len(rootPath) {
					target.RootID, rootPath = root.ID, root.Path
				}
			}
		}
		if target.RootID == "" {
			continue
		}
		if !seen[target] {
			seen[target] = true
			bound = append(bound, target)
		}
	}
	if len(bound) == 0 {
		return nil
	}
	return check(ctx, bound)
}

// branchPolicyTarget reviews a worker branch path as the root location it mirrors.
func (tc ToolContext) branchPolicyTarget(target agentpolicy.Target) agentpolicy.Target {
	if strings.TrimSpace(tc.Source.WorkerBranchRoot) == "" {
		return target
	}
	root, rel, ok := tc.SourceLocation(target.Path)
	if !ok || root.ID == "" {
		return target
	}
	target.RootID, target.Path = root.ID, filepath.Join(root.Path, filepath.FromSlash(rel))
	return target
}

// PathWithheld reports whether a path rule keeps a file, or a directory with
// all it holds, from the agent.
type PathWithheld func(root projectroot.RootRef, rel string, dir bool) bool

// ReadAllowed reports whether the agent's policy lets it read a resolved path.
// An error means that the policy could not be asked, which is not a refusal.
func (tc ToolContext) ReadAllowed(ctx context.Context, path string) (bool, error) {
	err := tc.CheckPathPolicy(ctx, path, false)
	if refusal, ok := errors.AsType[*toolrejection.ToolReject](err); ok && refusal.Code != policycode.PolicyContextUnavailable {
		return false, nil
	}
	return err == nil, err
}

// NameCheck reports whether the host may name a file, or a directory with all
// it holds. An error means that this could not be decided.
type NameCheck func(ctx context.Context, path string, dir bool) (bool, error)

// NameAuthority returns the check for a path the host names on its own account:
// the agent's policy and the person's path rules both have to allow it.
func (tc ToolContext) NameAuthority(ctx context.Context) NameCheck {
	withheld := sync.OnceValue(func() PathWithheld {
		if tc.Host.WithheldPaths == nil {
			return nil
		}
		return tc.Host.WithheldPaths(context.WithoutCancel(ctx))
	})
	return func(ctx context.Context, path string, dir bool) (bool, error) {
		if allowed, err := tc.ReadAllowed(ctx, path); !allowed || withheld() == nil {
			return allowed, err
		}
		root, rel, ok := tc.SourceLocation(path)
		return ok && !withheld()(root, rel, dir), nil
	}
}

func policyPathWithinRoot(root, path string) bool {
	rel, err := filepath.Rel(root, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

// CheckScopePolicy preserves resolved root identity and resolves declared relative scopes.
func (tc ToolContext) CheckScopePolicy(ctx context.Context, rootID, path string, mutation bool) error {
	if check, _ := ctx.Value(agentPolicyKey{}).(AgentPolicyCheck); check == nil {
		return nil
	}
	if path == "" {
		path = "."
	}
	if filepath.IsAbs(path) {
		if rootID != "" {
			if _, ok := projectroot.RootRefByID(tc.Source.Roots, rootID); !ok {
				return fmt.Errorf("policy root %q: %w", rootID, projectroot.ErrUnknownRootLabel)
			}
		}
		attached := false
		for _, root := range tc.Source.Roots {
			attached = attached || policyPathWithinRoot(root.Path, path)
		}
		if !attached {
			return tc.CheckPathPolicy(ctx, path, mutation)
		}
		return tc.CheckPolicyTargets(ctx, []agentpolicy.Target{{RootID: rootID, Path: path, Mutation: mutation}})
	}
	abs, root, err := projectroot.ResolveAbs(tc.Source.Roots, rootID, path)
	if err != nil {
		return err
	}
	return tc.CheckPolicyTargets(ctx, []agentpolicy.Target{{RootID: root.ID, Path: abs, Mutation: mutation}})
}
