package git

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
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
		oid, known, err := objectFromFiles(dir, selector)
		if err != nil || known {
			return oid, err
		}
	}
	return resolveOptionalObjectWithGit(ctx, dir, selector)
}

// objectFromFiles reads a selector without Git. Unless the answer is known, only
// Git can give it.
func objectFromFiles(dir, selector string) (oid string, known bool, err error) {
	oid, commitOnly := strings.CutSuffix(selector, "^{commit}")
	if !validObjectID(oid) {
		repo, _ := gitrepo.Discover(dir)
		if repo.CommonDir == "" {
			return "", false, nil
		}
		if oid != "HEAD" && !FullReference(oid) {
			return "", false, nil
		}
		// Git says what is wrong with what cannot be read here.
		if oid, known = referenceFromFiles(repo, oid); oid == "" {
			return "", known, nil
		}
	}
	kind, _, ok, err := readLooseGitObject(dir, oid)
	if err != nil || !ok || commitOnly && kind != "commit" {
		return "", false, err
	}
	return oid, true, nil
}

// referenceFromFiles reads HEAD or a full reference name.
func referenceFromFiles(repo gitrepo.Repo, ref string) (oid string, known bool) {
	if ref == "HEAD" {
		_, oid, err := headFromFiles(repo)
		return fromFiles(oid, err)
	}
	return fromFiles(resolveRef(repo, ref))
}

// fromFiles tells what the reader of references found: an object, nothing, or
// that only Git can know.
func fromFiles(oid string, err error) (string, bool) {
	return oid, err == nil || errors.Is(err, ErrRefNotFound)
}

func resolveOptionalObjectWithGit(ctx context.Context, dir, selector string) (string, error) {
	if err := refuseLinks(dir, selector); err != nil {
		return "", err
	}
	out, code, err := gitexec.Run(ctx, dir, []string{"rev-parse", "--verify", "--quiet", "--end-of-options", selector}, hermeticOpts(0))
	if err != nil {
		return "", err
	}
	if code == 1 {
		return "", confirmAbsent(ctx, dir, selector)
	}
	if code != 0 {
		return "", gitFailure(ctx, "resolve the Git selector "+selector, out, code)
	}
	oid := strings.TrimSpace(string(out))
	if !validObjectID(oid) {
		return "", fmt.Errorf("malformed Git selector identity")
	}
	return oid, nil
}

// gitFailure keeps what Git printed out of the error, which can reach a model: it
// can hold text of a file that Git could not read as its own.
func gitFailure(ctx context.Context, action string, out []byte, code int) error {
	slog.WarnContext(ctx, "git command failed", "action", action, "exit_code", code, "output", string(out))
	return fmt.Errorf("%s: exit status %d", action, code)
}

// refuseLinks returns an error if a reference that the selector can name is a
// link. Git would follow it out of the repository.
func refuseLinks(dir, selector string) error {
	repo, err := gitrepo.Discover(dir)
	if errors.Is(err, gitrepo.ErrNotRepository) {
		// Git can also resolve selectors in a bare repository.
		return nil
	}
	if err != nil {
		return err
	}
	for _, ref := range referencePlaces(selectorName(selector)) {
		var err error
		switch {
		case ref == "HEAD":
			_, _, err = headFromFiles(repo)
		case FullReference(ref):
			_, err = resolveRef(repo, ref)
		case rootReference.MatchString(ref):
			_, _, err = readLooseRef(repo.GitDir, ref)
		}
		if errors.Is(err, ErrUnsafeGitStorage) {
			return err
		}
	}
	return nil
}

// selectorName is the name or object that a selector starts from.
func selectorName(selector string) string {
	name := selector
	if end := strings.IndexAny(name, "^~:"); end >= 0 {
		name = name[:end]
	}
	name, _, _ = strings.Cut(name, "@{")
	if name == "@" {
		return "HEAD"
	}
	return name
}

// referencePlaces are the full names that Git tries for a name, in its order.
func referencePlaces(name string) []string {
	if name == "" || validObjectID(name) {
		return nil
	}
	if strings.HasPrefix(name, "refs/") {
		return []string{name}
	}
	var places []string
	if rootReference.MatchString(name) {
		places = append(places, name)
	}
	for _, rule := range referenceRules {
		places = append(places, fmt.Sprintf(rule, name))
	}
	return places
}

// referenceRules are the places where Git looks for a short reference name.
var referenceRules = []string{"refs/%s", "refs/tags/%s", "refs/heads/%s", "refs/remotes/%s", "refs/remotes/%s/HEAD"}

// Git keeps references such as HEAD and MERGE_AUTOSTASH beside its other files.
var rootReference = regexp.MustCompile(`^[A-Z][A-Z_-]*$`)

// confirmAbsent returns an error unless a selector that Git did not resolve is
// known to name nothing. rev-parse gives one answer for what is absent, cannot be
// read, or is damaged.
func confirmAbsent(ctx context.Context, dir, selector string) error {
	name := selectorName(selector)
	if validObjectID(name) {
		return confirmReadableOrMissing(ctx, dir, name)
	}
	for _, ref := range referencePlaces(name) {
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
		exists, err := referenceExists(ctx, dir, gitLine(target))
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
// is an error. Git gives that error for a name below a loose branch too, so the
// files are asked first.
func referenceExists(ctx context.Context, dir, ref string) (bool, error) {
	if repo, err := gitrepo.Discover(dir); err == nil && strings.HasPrefix(ref, "refs/") {
		if oid, known := referenceFromFiles(repo, ref); known {
			return oid != "", nil
		}
	}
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
		return false, gitFailure(ctx, "read the Git reference "+ref, out, code)
	}
}
