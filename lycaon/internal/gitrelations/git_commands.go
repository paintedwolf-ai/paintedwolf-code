package gitrelations

import (
	"context"
	"strings"
)

type revParseOutcome uint8

const (
	revParseFound revParseOutcome = iota
	revParseMissing
	revParseUnreadable
)

// revParseVerify runs `git rev-parse --verify --quiet <rev>` and interprets its
// exit code in one place: 0 means found, 1 means missing, anything else is unreadable.
func (r *Reader) revParseVerify(ctx context.Context, repoRoot, rev string) (string, revParseOutcome, error) {
	out, code, err := r.runBounded(ctx, repoRoot, []string{"rev-parse", "--verify", "--quiet", rev})
	if err != nil {
		if isFatalError(ctx, err) {
			return "", revParseUnreadable, err
		}
		return "", revParseUnreadable, nil
	}
	switch code {
	case 0:
		return strings.TrimSpace(string(out)), revParseFound, nil
	case 1:
		return "", revParseMissing, nil
	default:
		return "", revParseUnreadable, nil
	}
}

type symbolicRefOutcome uint8

const (
	symbolicRefAttached symbolicRefOutcome = iota
	symbolicRefDetached
	symbolicRefUnreadable
)

// symbolicRefHead runs `git symbolic-ref --quiet HEAD` and interprets its exit
// code in one place: 0 with a non-empty ref means attached, 1 means detached
// HEAD, and any other exit code (such as 128) is unreadable.
func (r *Reader) symbolicRefHead(ctx context.Context, repoRoot string) (string, symbolicRefOutcome, error) {
	out, code, err := r.runBounded(ctx, repoRoot, []string{"symbolic-ref", "--quiet", "HEAD"})
	if err != nil {
		if isFatalError(ctx, err) {
			return "", symbolicRefUnreadable, err
		}
		return "", symbolicRefUnreadable, nil
	}
	switch code {
	case 0:
		ref := strings.TrimSpace(string(out))
		if ref == "" {
			return "", symbolicRefUnreadable, nil
		}
		return ref, symbolicRefAttached, nil
	case 1:
		return "", symbolicRefDetached, nil
	default:
		return "", symbolicRefUnreadable, nil
	}
}

type showRefOutcome uint8

const (
	showRefPresent showRefOutcome = iota
	showRefMissing
	showRefUnreadable
)

// showRefVerify runs `git show-ref --verify --quiet <ref>` and interprets its
// exit code in one place: 0 means present, 1 means missing, anything else is unreadable.
func (r *Reader) showRefVerify(ctx context.Context, repoRoot, ref string) (showRefOutcome, error) {
	_, code, err := r.runBounded(ctx, repoRoot, []string{"show-ref", "--verify", "--quiet", ref})
	if err != nil {
		if isFatalError(ctx, err) {
			return showRefUnreadable, err
		}
		return showRefUnreadable, nil
	}
	switch code {
	case 0:
		return showRefPresent, nil
	case 1:
		return showRefMissing, nil
	default:
		return showRefUnreadable, nil
	}
}

type mergeBaseOutcome uint8

const (
	mergeBaseFound mergeBaseOutcome = iota
	mergeBaseMissing
	mergeBaseUnknownObject
	mergeBaseUnreadable
)

// A common base can be a different commit. Exit 128 leaves the object
// identity unresolved until the caller checks the requested commit.
func (r *Reader) mergeBase(ctx context.Context, repoRoot, sha, tipSHA string) (string, mergeBaseOutcome, error) {
	out, code, err := r.runBounded(ctx, repoRoot, []string{"merge-base", sha, tipSHA})
	if err != nil {
		if isFatalError(ctx, err) {
			return "", mergeBaseUnreadable, err
		}
		return "", mergeBaseUnreadable, nil
	}
	switch code {
	case 0:
		base := strings.TrimSuffix(string(out), "\n")
		if len(base) != len(tipSHA) || !isCanonicalHex(base) {
			return "", mergeBaseUnreadable, nil
		}
		return base, mergeBaseFound, nil
	case 1:
		return "", mergeBaseMissing, nil
	case 128:
		return "", mergeBaseUnknownObject, nil
	default:
		return "", mergeBaseUnreadable, nil
	}
}
