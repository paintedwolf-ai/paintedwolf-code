package settings

import (
	"crypto/sha256"
	"encoding/hex"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/projectroot"
	"github.com/lycaon/lycaon/pkg/pathglob"
)

// ReadPathRules are the path rules that keep a file from a reader who has not
// been approved for it. Host text that names files the agent did not ask for,
// such as a list of callers, follows them.
type ReadPathRules struct {
	identity string
	matchAll bool
	patterns pathglob.RuleSet
	present  bool
}

// ReadPathRules returns the path rules of both layers that deny a read and, when
// asks is set, those that need a person's approval first.
func (l ApprovalRuleLayers) ReadPathRules(asks bool) ReadPathRules {
	var patterns []string
	for _, rule := range slices.Concat(l.Device, l.Project) {
		if rule.Category != ApprovalCategoryPath {
			continue
		}
		if rule.Effect == ApprovalEffectDeny || asks && rule.Effect == ApprovalEffectAsk {
			patterns = append(patterns, strings.TrimSpace(rule.Pattern))
		}
	}
	if len(patterns) == 0 {
		return ReadPathRules{}
	}
	slices.Sort(patterns)
	patterns = slices.Compact(patterns)
	sum := sha256.Sum256([]byte(strings.Join(patterns, "\x00")))
	return ReadPathRules{
		identity: hex.EncodeToString(sum[:]), present: true,
		matchAll: slices.Contains(patterns, "*"), patterns: pathglob.Compile(patterns),
	}
}

// Identity names this set of rules. It is empty when no rule withholds a file.
func (r ReadPathRules) Identity() string { return r.identity }

// Withholds reports whether a rule covers a file, or a directory with all it
// holds, under any spelling a tool call could use for it.
func (r ReadPathRules) Withholds(root projectroot.RootRef, rel string, dir bool) bool {
	if !r.present {
		return false
	}
	rel = filepath.ToSlash(rel)
	if r.matchAll || r.matches(path.Base(rel)) {
		return true
	}
	spellings := []string{rel, path.Join(filepath.ToSlash(root.Path), rel)}
	if root.Label != "" {
		spellings = append(spellings, "@"+root.Label+"/"+rel)
	}
	for _, spelling := range spellings {
		// A rule such as private/** names what the directory holds.
		if r.matches(spelling) || dir && r.matches(spelling+"/\x00") {
			return true
		}
	}
	return false
}

func (r ReadPathRules) matches(spelling string) bool {
	return r.patterns.MatchCandidate(pathglob.PrepareCandidate(spelling))
}
