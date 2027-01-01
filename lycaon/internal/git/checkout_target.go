package git

import (
	"context"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
)

// actionStay checks the current commit out again and leaves HEAD on its branch.
const actionStay = "stay"

// ModeForce lets a checkout throw uncommitted changes away.
const ModeForce = "force"

// NamedCheckout is the checkout that a name asks for: a branch, the current
// commit, or another commit with HEAD detached. A name that names none of them
// is taken for a branch, which the operation then reports as missing.
func NamedCheckout(ctx context.Context, dir, name string) (OperationRequest, error) {
	req := OperationRequest{Kind: "checkout"}
	if name == "HEAD" || name == "@" {
		req.Action = actionStay
		return req, nil
	}
	if name == "-" {
		name = "@{-1}"
	}
	if strings.HasPrefix(name, "@{-") {
		out, code, err := gitexec.Run(ctx, dir, []string{"check-ref-format", "--branch", name}, hermeticOpts(0))
		if err != nil {
			return req, err
		}
		if code == 0 {
			name = gitLine(out)
		}
	}
	_, branch, err := localBranchTip(ctx, dir, name)
	if err != nil {
		return req, err
	}
	if !branch {
		_, commit, err := NamedCommit(ctx, dir, name)
		if err != nil {
			return req, err
		}
		if commit {
			req.Action, req.Ref = "detach", name
			return req, nil
		}
	}
	req.Branch = name
	return req, nil
}

// discards reports a request that throws uncommitted changes of the whole work
// tree away.
func (r OperationRequest) discards() bool {
	return r.Kind == "reset" && r.Mode == "hard" || r.Kind == "checkout" && r.Mode == ModeForce
}

// overwrites reports a request that writes over uncommitted changes.
func (r OperationRequest) overwrites() bool {
	return r.discards() || r.Kind == "checkout" && r.Action == "paths"
}

// checkoutArgs starts the command line of a checkout.
func (p *operationPlan) checkoutArgs(args ...string) []string {
	start := []string{"checkout", "--no-recurse-submodules"}
	if p.request.Mode == ModeForce {
		start = append(start, "--force")
	}
	return append(start, args...)
}
