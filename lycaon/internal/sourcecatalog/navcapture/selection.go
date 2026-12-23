package navcapture

import "github.com/lycaon/lycaon/internal/filekind"

type rowDedupKey struct {
	rootID    string
	path      string
	contentID string
	startByte int
	endByte   int
	name      string
}

// reachSelection holds the rows and declarations one query has taken from the
// files read so far. Files enter whole: match reads one, accept takes it.
type reachSelection struct {
	role         ReachRole
	normTargets  map[string]string
	seenRows     map[rowDedupKey]struct{}
	seenFiles    map[string]struct{}
	visibleDecls map[string]int
	rows         []ReachRow
}

func newReachSelection(role ReachRole, normTargets map[string]string) reachSelection {
	return reachSelection{
		role:         role,
		normTargets:  normTargets,
		seenRows:     make(map[rowDedupKey]struct{}),
		seenFiles:    make(map[string]struct{}),
		visibleDecls: make(map[string]int, len(normTargets)),
	}
}

// fileMatches is what one file adds to a selection.
type fileMatches struct {
	rows  []ReachRow
	keys  []rowDedupKey
	decls []string
}

func (m fileMatches) bytes() int64 {
	var size int64
	for _, row := range m.rows {
		size += reachRowBytes(row)
	}
	return size
}

func (s *reachSelection) match(rootID, rel, contentID, lang string, captured FileCapture) fileMatches {
	var found fileMatches
	inFile := make(map[rowDedupKey]struct{})
	add := func(name string, line, startByte, endByte int) {
		matched, wanted := s.normTargets[filekind.NormalizeIdentifier(lang, name)]
		if !wanted {
			return
		}
		key := rowDedupKey{rootID: rootID, path: rel, contentID: contentID, startByte: startByte, endByte: endByte, name: name}
		if _, dup := s.seenRows[key]; dup {
			return
		}
		if _, dup := inFile[key]; dup {
			return
		}
		inFile[key] = struct{}{}
		found.keys = append(found.keys, key)
		found.rows = append(found.rows, ReachRow{
			RootID: rootID, Path: rel, Line: line,
			StartByte: startByte, EndByte: endByte,
			Name: name, Language: lang, MatchedName: matched,
		})
	}
	for _, def := range captured.Definitions {
		norm := filekind.NormalizeIdentifier(lang, def.Name)
		if _, wanted := s.normTargets[norm]; !wanted {
			continue
		}
		found.decls = append(found.decls, norm)
		if s.role != ReachRoleDefinition {
			continue
		}
		line := def.NameLine
		if line <= 0 {
			line = def.FirstLine
		}
		add(def.Name, line, def.StartByte, def.EndByte)
	}
	if s.role == ReachRoleCall {
		for _, call := range captured.Calls {
			add(call.Name, call.Line, call.StartByte, call.EndByte)
		}
	}
	return found
}

func (s *reachSelection) accept(found fileMatches) {
	for _, norm := range found.decls {
		s.visibleDecls[norm]++
	}
	for i, key := range found.keys {
		s.seenRows[key] = struct{}{}
		s.seenFiles[key.rootID+"\x00"+key.path] = struct{}{}
		s.rows = append(s.rows, found.rows[i])
	}
}

func (s *reachSelection) fold(rootID, rel, contentID, lang string, captured FileCapture) {
	s.accept(s.match(rootID, rel, contentID, lang, captured))
}
