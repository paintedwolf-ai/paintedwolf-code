package gitrelations

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/gitstate"
	"github.com/lycaon/lycaon/internal/recordrelations"
)

// Refs reads git_refs for the root's repository, including branches, remotes,
// tags, and a synthetic HEAD row when the actor's view is detached.
func (r *Reader) Refs(ctx context.Context, req recordrelations.Request) ([]recordrelations.GitRefsRow, []recordrelations.Incomplete, error) {
	ctx = scoped(ctx)
	if !r.matchesRootFilter(req) {
		return nil, nil, nil
	}
	if r.cfg.ViewUnavailable {
		return nil, []recordrelations.Incomplete{r.gap(recordrelations.ReasonLedgerUnavailable)}, nil
	}
	state, repo, _ := r.discover()
	if state == gitstate.RepoAbsent {
		return nil, nil, nil
	}
	gaps := r.shallowGaps(state, repo)
	if state == gitstate.RepoUnreadable {
		return nil, gaps, nil
	}

	view, err := r.resolveView(ctx, state, repo)
	if err != nil {
		return nil, nil, err
	}
	if view.unreadable {
		gaps = append(gaps, recordrelations.Incomplete{
			Reason:  recordrelations.ReasonLedgerUnavailable,
			Subject: r.cfg.RootID,
			Count:   1,
		})
		return nil, gaps, nil
	}

	var nameFilter string
	hasNameFilter := false
	if nv, ok := req.Equal["name"]; ok {
		s, isStr := nv.(string)
		if !isStr {
			return nil, gaps, nil
		}
		nameFilter = s
		hasNameFilter = true
	}

	if hasNameFilter && nameFilter == "HEAD" {
		if view.detached && view.tipSHA != "" {
			return []recordrelations.GitRefsRow{{
				RootId: r.cfg.RootID,
				Name:   "HEAD",
				Kind:   RefKindHead,
				Sha:    view.tipSHA,
				IsHead: 1,
			}}, gaps, nil
		}
		return nil, gaps, nil
	}

	// A pattern also matches the refs below it. Git keeps none below a ref that
	// exists, so the first match is the named ref or there is none.
	count := r.cfg.MaxRefs + 1
	if hasNameFilter {
		count = 1
	}
	args := []string{
		"for-each-ref",
		fmt.Sprintf("--count=%d", count),
		"--format=%(refname)%00%(objectname)%00%(HEAD)%00",
	}
	if hasNameFilter {
		if !isSafeRefPattern(nameFilter) {
			return nil, gaps, nil
		}
		args = append(args, nameFilter)
	} else {
		for _, ns := range refNamespaces {
			args = append(args, strings.TrimSuffix(ns.prefix, "/"))
		}
	}

	out, code, err := r.runBounded(ctx, repo.Root, args)
	if err != nil {
		if errors.Is(err, ErrWorkBudget) {
			return nil, nil, workLimit("git_refs", req, "name")
		}
		if isFatalError(ctx, err) {
			return nil, nil, err
		}
		gaps = append(gaps, recordrelations.Incomplete{
			Reason:  recordrelations.ReasonLedgerUnavailable,
			Subject: r.cfg.RootID,
			Count:   1,
		})
		return nil, gaps, nil
	}
	if code != 0 {
		gaps = append(gaps, recordrelations.Incomplete{
			Reason:  recordrelations.ReasonLedgerUnavailable,
			Subject: r.cfg.RootID,
			Count:   1,
		})
		return nil, gaps, nil
	}

	rows, malformed, headMoved := parseForEachRefZ(r.cfg.RootID, out, view)
	if hasNameFilter {
		rows = slices.DeleteFunc(rows, func(row recordrelations.GitRefsRow) bool { return row.Name != nameFilter })
	}
	if len(rows) > r.cfg.MaxRefs {
		return nil, nil, workLimit("git_refs", req, "name")
	}
	if malformed || headMoved {
		gaps = append(gaps, recordrelations.Incomplete{
			Reason:  recordrelations.ReasonLedgerUnavailable,
			Subject: r.cfg.RootID,
			Count:   1,
		})
	}

	if !hasNameFilter && view.detached && view.tipSHA != "" {
		if len(rows) >= r.cfg.MaxRefs {
			return nil, nil, workLimit("git_refs", req, "name")
		}
		rows = append(rows, recordrelations.GitRefsRow{
			RootId: r.cfg.RootID,
			Name:   "HEAD",
			Kind:   RefKindHead,
			Sha:    view.tipSHA,
			IsHead: 1,
		})
	}
	return rows, gaps, nil
}

func parseForEachRefZ(rootID string, raw []byte, view actorView) ([]recordrelations.GitRefsRow, bool, bool) {
	if len(raw) == 0 {
		return nil, false, false
	}
	// Each record ends with "\x00\n" from for-each-ref --format=...%00.
	records := bytes.Split(raw, []byte{'\n'})
	var rows []recordrelations.GitRefsRow
	var headMoved bool
	for i, rec := range records {
		if len(rec) == 0 && i == len(records)-1 {
			continue
		}
		rec = bytes.TrimSuffix(rec, []byte{'\r'})
		if len(rec) == 0 || rec[len(rec)-1] != 0 {
			return rows, true, headMoved
		}
		fields := bytes.Split(rec[:len(rec)-1], []byte{0})
		if len(fields) != 3 {
			return rows, true, headMoved
		}
		name := string(fields[0])
		sha := string(fields[1])
		if !isCanonicalHex(sha) {
			return rows, true, headMoved
		}
		kind, ok := refKind(name)
		if !ok {
			continue
		}
		var isHead int64
		if view.headRef != "" {
			if name == view.headRef {
				isHead = 1
			}
		} else if !view.detached && strings.TrimSpace(string(fields[2])) == "*" {
			isHead = 1
		}
		if isHead == 1 && view.tipSHA != "" && sha != view.tipSHA {
			headMoved = true
		}
		rows = append(rows, recordrelations.GitRefsRow{
			RootId: rootID,
			Name:   name,
			Kind:   kind,
			Sha:    sha,
			IsHead: isHead,

			RowUntrusted: true,
		})
	}
	return rows, false, headMoved
}

var refNamespaces = []struct {
	prefix string
	kind   string
}{
	{prefix: "refs/heads/", kind: RefKindBranch},
	{prefix: "refs/remotes/", kind: RefKindRemote},
	{prefix: "refs/tags/", kind: RefKindTag},
}

func refKind(name string) (string, bool) {
	for _, ns := range refNamespaces {
		if strings.HasPrefix(name, ns.prefix) {
			return ns.kind, true
		}
	}
	return "", false
}

func isSafeRefPattern(name string) bool {
	if name == "" || strings.HasPrefix(name, "-") || strings.ContainsAny(name, "*?[\x00\n\r") {
		return false
	}
	_, ok := refKind(name)
	return ok
}
