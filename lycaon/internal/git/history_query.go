package git

import (
	"context"
	"fmt"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
)

// resolveCommit freezes a single revision and rejects ambiguous or non-commit objects.
func resolveCommit(ctx context.Context, dir, ref string) (string, error) {
	if err := validateGitRef(ref, "ref"); err != nil {
		return "", err
	}
	if ctx.Err() == nil {
		if validObjectID(ref) {
			kind, _, ok, lErr := readLooseGitObject(dir, ref)
			if lErr != nil {
				return "", lErr
			}
			if ok && kind == "commit" {
				return ref, nil
			}
		} else if ref == "HEAD" {
			if state, err := readRepositoryMetadata(ctx, dir); err == nil && validObjectID(state.Head) {
				kind, _, ok, lErr := readLooseGitObject(dir, state.Head)
				if lErr != nil {
					return "", lErr
				}
				if ok && kind == "commit" {
					return state.Head, nil
				}
			}
		}
	}
	out, err := restoreGit(ctx, dir, hermeticOpts(0), "rev-parse", "--verify", "--end-of-options", ref+"^{commit}")
	if err != nil {
		return "", err
	}
	oid := strings.TrimSpace(string(out))
	if !validObjectID(oid) {
		return "", fmt.Errorf("invalid commit object identity")
	}
	return oid, nil
}

// validObjectID accepts lowercase hex only: it reads ids git itself printed.
func validObjectID(oid string) bool {
	if len(oid) != 40 && len(oid) != 64 {
		return false
	}
	for _, c := range oid {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return false
		}
	}
	return true
}

// GitComparison counts commits unique to each frozen tip.
type GitComparison struct {
	BaseRef    string   `json:"base_ref"`
	HeadRef    string   `json:"head_ref"`
	BaseOID    string   `json:"base_oid"`
	HeadOID    string   `json:"head_oid"`
	Ahead      int      `json:"ahead"`
	Behind     int      `json:"behind"`
	MergeBases []string `json:"merge_bases"`
}

func (m *gitCommitManager) Compare(ctx context.Context, projectDir, base, head string) (GitComparison, error) {
	result := GitComparison{BaseRef: base, HeadRef: head, MergeBases: []string{}}
	dir, err := repositoryProjectDir(projectDir)
	if err != nil {
		return result, err
	}
	result.BaseOID, err = resolveCommit(ctx, dir, base)
	if err != nil {
		return result, err
	}
	result.HeadOID, err = resolveCommit(ctx, dir, head)
	if err != nil {
		return result, err
	}
	out, err := restoreGit(ctx, dir, hermeticOpts(0), "rev-list", "--left-right", "--count", result.BaseOID+"..."+result.HeadOID)
	if err != nil {
		return result, err
	}
	if _, err = fmt.Sscanf(string(out), "%d %d", &result.Behind, &result.Ahead); err != nil {
		return result, err
	}
	out, code, err := gitexec.Run(ctx, dir, []string{"merge-base", "--all", "--", result.BaseOID, result.HeadOID}, hermeticOpts(0))
	if err != nil {
		return result, err
	}
	if code > 1 {
		return result, fmt.Errorf("merge-base failed: %s", out)
	}
	if code == 0 {
		result.MergeBases = strings.Fields(string(out))
	}
	return result, nil
}
