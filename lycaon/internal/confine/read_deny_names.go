package confine

import (
	"os"
	"slices"
	"strings"

	"github.com/lycaon/lycaon/internal/protectedpath"
)

// ReadDenyNames refuses reading files by name at any depth below some folders,
// whether they exist at launch or appear while the action runs.
type ReadDenyNames struct {
	Below []string
	// Names are basename globs.
	Names []string
	// Public are folder/name pairs the names cover but anyone may read.
	Public []string
}

// EndsInPublicFile reports whether path is one of the folder/name pairs.
func EndsInPublicFile(path string, public []string) bool {
	return slices.ContainsFunc(public, func(pair string) bool { return strings.HasSuffix(path, "/"+pair) })
}

func (n ReadDenyNames) normalized() ReadDenyNames {
	names := slices.Clone(n.Names)
	slices.Sort(names)
	public := slices.Clone(n.Public)
	slices.Sort(public)
	return ReadDenyNames{Below: normalizePathList(n.Below), Names: slices.Compact(names), Public: slices.Compact(public)}
}

func (n ReadDenyNames) clone() ReadDenyNames {
	return ReadDenyNames{Below: slices.Clone(n.Below), Names: slices.Clone(n.Names), Public: slices.Clone(n.Public)}
}

// addReadDenyNames follows every rule that reopens a folder for reading, since
// an open folder does not open these files. Only an approval of the file does.
func addReadDenyNames(rules *FilesystemRules, c Confinement) error {
	below := outermost(resolveEach(c.ReadDenyNames.Below))
	var denied []fsMatch
	for _, name := range c.ReadDenyNames.Names {
		pattern, err := protectedpath.GlobRegex(name)
		if err != nil {
			return err
		}
		for _, root := range below {
			denied = append(denied, fsMatch{subpath: root, regex: pattern, files: true, public: c.ReadDenyNames.Public, layer: FloorReadConfigured})
		}
	}
	if len(denied) == 0 {
		return nil
	}
	var approved []fsMatch
	for _, match := range approvedReads(c) {
		// The approval lifts the name, not another floor over the same path.
		if underAny(matchPath(match), below) && rules.Verdict(AccessRead, matchPath(match)).Allowed {
			approved = append(approved, match)
		}
	}
	rules.add(fsRule{op: opRead, matches: denied})
	rules.add(fsRule{op: opRead, allow: true, matches: approved})
	// A file moved to another name could be read there.
	rules.add(fsRule{op: opUnlink, matches: denied})
	rules.add(fsRule{op: opUnlink, allow: true, matches: approved})
	return nil
}

func approvedReads(c Confinement) []fsMatch {
	out := literalMatches(resolveEach(c.GrantedPaths.ReadFiles), "")
	for _, grant := range slices.Concat(c.ProtectedReadGrants, c.ProtectedWriteGrants) {
		if grant.Subtree {
			out = append(out, fsMatch{subpath: grant.ResolvedPath})
		} else {
			out = append(out, fsMatch{literal: grant.ResolvedPath})
		}
	}
	return out
}

// outermost drops folders inside another listed folder.
func outermost(paths []string) []string {
	return slices.DeleteFunc(slices.Clone(paths), func(path string) bool {
		return strictlyUnderAny(path, paths)
	})
}

func existsAsOther(path string) bool {
	info, err := os.Lstat(path)
	return err == nil && !info.Mode().IsRegular()
}
