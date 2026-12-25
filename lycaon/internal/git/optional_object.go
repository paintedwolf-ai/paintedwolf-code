package git

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/lycaon/lycaon/internal/gitexec"
	"github.com/lycaon/lycaon/internal/gitrepo"
)

// ResolveOptionalObject reads an object selector. An empty identity means that
// the selector is known to name nothing. A reference or an object that is there
// and cannot be read is an error.
func ResolveOptionalObject(ctx context.Context, dir, selector string) (string, error) {
	if ctx.Err() == nil {
		oid, err := objectFromFiles(dir, selector)
		if err != nil || oid != "" {
			return oid, err
		}
	}
	return resolveOptionalObjectWithGit(ctx, dir, selector)
}

// objectFromFiles reads a selector without Git. An empty identity says only that
// the files do not show the object, not that it is absent.
func objectFromFiles(dir, selector string) (string, error) {
	oid, commitOnly := strings.CutSuffix(selector, "^{commit}")
	if !validObjectID(oid) {
		repo, ok := gitrepo.Discover(dir)
		switch {
		case !ok || repo.CommonDir == "":
			return "", nil
		case oid == "HEAD":
			// Git says what is wrong with a HEAD that cannot be read here.
			_, oid, _ = headFromFiles(repo)
		case strings.HasPrefix(oid, "refs/") && !strings.Contains(oid, ".."):
			oid = referenceFromFiles(repo, oid)
		default:
			return "", nil
		}
		if oid == "" {
			return "", nil
		}
	}
	kind, _, ok, err := readLooseGitObject(dir, oid)
	if err != nil || !ok || commitOnly && kind != "commit" {
		return "", err
	}
	return oid, nil
}

// headFromFiles reads the current branch and commit. An empty commit says only
// that the files do not show it.
func headFromFiles(repo gitrepo.Repo) (branch, oid string, err error) {
	content, err := readRestoreContent(filepath.Join(repo.GitDir, "HEAD"))
	if err != nil {
		return "", "", err
	}
	line := strings.TrimSpace(string(content.Bytes))
	if ref, ok := strings.CutPrefix(line, "ref:"); ok {
		ref = strings.TrimSpace(ref)
		return strings.TrimPrefix(ref, "refs/heads/"), referenceFromFiles(repo, ref), nil
	}
	if !validObjectID(line) {
		return "", "", nil
	}
	return "", line, nil
}

// referenceFromFiles reads the object of a reference. An empty identity says only
// that the files do not show it: the reference can be damaged, or the repository
// can keep its references in tables.
func referenceFromFiles(repo gitrepo.Repo, ref string) string {
	for _, dir := range []string{repo.GitDir, repo.CommonDir} {
		content, err := readRestoreContent(filepath.Join(dir, filepath.FromSlash(ref)))
		if err != nil {
			return ""
		}
		if content.Exists {
			// A packed value would be older than this file.
			if oid := strings.TrimSpace(string(content.Bytes)); validObjectID(oid) {
				return oid
			}
			return ""
		}
	}
	oid, err := resolvePackedRef(repo.CommonDir, ref)
	if err != nil || !validObjectID(oid) {
		return ""
	}
	return oid
}

func resolveOptionalObjectWithGit(ctx context.Context, dir, selector string) (string, error) {
	out, code, err := gitexec.Run(ctx, dir, []string{"rev-parse", "--verify", "--quiet", "--end-of-options", selector}, hermeticOpts(0))
	if err != nil {
		return "", err
	}
	if code == 1 {
		return "", confirmAbsent(ctx, dir, selector)
	}
	if code != 0 {
		return "", fmt.Errorf("resolve Git selector failed: %s", out)
	}
	oid := strings.TrimSpace(string(out))
	if !validObjectID(oid) {
		return "", fmt.Errorf("malformed Git selector identity")
	}
	return oid, nil
}

// referenceRules are the places where Git looks for a short reference name.
var referenceRules = []string{"refs/%s", "refs/tags/%s", "refs/heads/%s", "refs/remotes/%s", "refs/remotes/%s/HEAD"}

// Git keeps references such as HEAD and MERGE_AUTOSTASH beside its other files.
var rootReference = regexp.MustCompile(`^[A-Z][A-Z_-]*$`)

// confirmAbsent returns an error unless a selector that Git did not resolve is
// known to name nothing. rev-parse gives one answer for what is absent, cannot be
// read, or is damaged.
func confirmAbsent(ctx context.Context, dir, selector string) error {
	name := selector
	if end := strings.IndexAny(name, "^~:"); end >= 0 {
		name = name[:end]
	}
	name, _, _ = strings.Cut(name, "@{")
	if name == "@" {
		name = "HEAD"
	}
	if validObjectID(name) {
		return confirmReadableOrMissing(ctx, dir, name)
	}
	var places []string
	if strings.HasPrefix(name, "refs/") {
		places = []string{name}
	} else if name != "" {
		if rootReference.MatchString(name) {
			places = append(places, name)
		}
		for _, rule := range referenceRules {
			places = append(places, fmt.Sprintf(rule, name))
		}
	}
	for _, ref := range places {
		exists, err := referenceExists(ctx, dir, ref)
		if err != nil {
			return err
		}
		if exists {
			return confirmReadsNothing(ctx, dir, ref, name == selector)
		}
	}
	return nil
}

// confirmReadsNothing returns an error unless the reference, which exists, can be
// read: a branch without a commit, or an object without what the selector asks of
// it. plain says that the selector asks for the reference itself.
func confirmReadsNothing(ctx context.Context, dir, ref string, plain bool) error {
	target, code, err := gitexec.Run(ctx, dir, []string{"symbolic-ref", "--quiet", ref}, hermeticOpts(0))
	if err != nil {
		return err
	}
	if code == 0 {
		exists, err := referenceExists(ctx, dir, strings.TrimSpace(string(target)))
		if err != nil || !exists {
			return err
		}
	}
	if !plain {
		readable, err := objectReadable(ctx, dir, ref)
		if err != nil || readable {
			return err
		}
	}
	return fmt.Errorf("the Git reference %s cannot be read", ref)
}

func confirmReadableOrMissing(ctx context.Context, dir, oid string) error {
	readable, err := objectReadable(ctx, dir, oid)
	if err != nil || readable {
		return err
	}
	_, code, err := gitexec.Run(ctx, dir, []string{"cat-file", "-e", oid}, hermeticOpts(0))
	if err != nil {
		return err
	}
	if code != 1 {
		return fmt.Errorf("the Git object %s cannot be read", oid)
	}
	return nil
}

func objectReadable(ctx context.Context, dir, object string) (bool, error) {
	_, code, err := gitexec.Run(ctx, dir, []string{"cat-file", "-t", object}, hermeticOpts(0))
	return err == nil && code == 0, err
}

// referenceExists reports whether a reference is there. One that cannot be read
// is an error.
func referenceExists(ctx context.Context, dir, ref string) (bool, error) {
	out, code, err := gitexec.Run(ctx, dir, []string{"show-ref", "--exists", "--end-of-options", ref}, hermeticOpts(0))
	if err != nil {
		return false, err
	}
	switch code {
	case 0:
		return true, nil
	case 2:
		return false, nil
	default:
		return false, fmt.Errorf("read the Git reference %s: %s", ref, strings.TrimSpace(string(out)))
	}
}
