package git

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// from is the rename or copy source recorded after the destination.
type porcelainEntry struct {
	status string
	path   string
	from   string
}

// porcelainStatus is one read of git status. A change whose file name is not
// UTF-8 has no path to hand on, so unnamed holds its status code instead.
type porcelainStatus struct {
	branch  string
	entries []porcelainEntry
	unnamed []string
}

type porcelainParser struct {
	status porcelainStatus
	// pending is the last change, which a rename source may still complete.
	pending      porcelainEntry
	named        bool
	renameSource bool
}

func (p *porcelainParser) record(record []byte) error {
	if p.renameSource {
		from, named, err := repoPathIfNamed(record)
		if err != nil {
			return err
		}
		p.pending.from, p.named = from, p.named && named
		p.renameSource = false
		p.keep()
		return nil
	}
	if len(record) == 0 {
		return nil
	}
	if bytes.HasPrefix(record, []byte("## ")) {
		p.status.branch = string(record[3:])
		return nil
	}
	if len(record) < 4 || record[2] != ' ' {
		return fmt.Errorf("parse git status: malformed porcelain record")
	}
	path, named, err := repoPathIfNamed(record[3:])
	if err != nil {
		return err
	}
	status := string(record[:2])
	p.pending, p.named = porcelainEntry{status: status, path: path}, named
	p.renameSource = strings.ContainsAny(status, "RC")
	if !p.renameSource {
		p.keep()
	}
	return nil
}

func (p *porcelainParser) keep() {
	if p.named {
		p.status.entries = append(p.status.entries, p.pending)
	} else {
		p.status.unnamed = append(p.status.unnamed, p.pending.status)
	}
}

func (p *porcelainParser) finish() (porcelainStatus, error) {
	if p.renameSource {
		return porcelainStatus{}, fmt.Errorf("parse git status: rename source missing")
	}
	return p.status, nil
}

type numstatParser struct {
	stats       []GitDiffStatEntry
	pending     GitDiffStatEntry
	renameStage int
}

func (p *numstatParser) record(record []byte) error {
	if p.renameStage != 0 {
		path, err := parseRepoPath(record)
		if err != nil {
			return err
		}
		if p.renameStage == 1 {
			p.pending.OldPath = path
			p.renameStage = 2
			return nil
		}
		p.pending.Path = path
		p.stats = append(p.stats, p.pending)
		p.renameStage = 0
		return nil
	}
	if len(record) == 0 {
		return nil
	}
	fields := bytes.SplitN(record, []byte{'\t'}, 3)
	if len(fields) != 3 {
		return fmt.Errorf("parse git numstat: malformed record")
	}
	p.pending = GitDiffStatEntry{Insertions: parseNumstatCount(fields[0]), Deletions: parseNumstatCount(fields[1])}
	if len(fields[2]) == 0 {
		p.renameStage = 1
		return nil
	}
	path, err := parseRepoPath(fields[2])
	if err != nil {
		return err
	}
	p.pending.Path = path
	p.stats = append(p.stats, p.pending)
	return nil
}

func (p *numstatParser) finish() ([]GitDiffStatEntry, error) {
	if p.renameStage != 0 {
		return nil, fmt.Errorf("parse git numstat: rename paths missing")
	}
	return p.stats, nil
}

type rawDiffEntry struct {
	oldPath   string
	path      string
	beforeOID string
	afterOID  string
}

type rawDiffParser struct {
	entries   []rawDiffEntry
	pending   rawDiffEntry
	pathStage int
}

func normalizeDiffOID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || strings.Trim(trimmed, "0") == "" {
		return ""
	}
	return trimmed
}

func (p *rawDiffParser) record(record []byte) error {
	if p.pathStage != 0 {
		parsed, err := parseRepoPath(record)
		if err != nil {
			return err
		}
		if p.pathStage == 2 {
			p.pending.oldPath = parsed
			p.pathStage = 1
			return nil
		}
		p.pending.path = parsed
		p.entries = append(p.entries, p.pending)
		p.pending = rawDiffEntry{}
		p.pathStage = 0
		return nil
	}
	if len(record) == 0 {
		return nil
	}
	if record[0] != ':' {
		return fmt.Errorf("parse git raw diff: malformed header")
	}
	fields := strings.Fields(string(record[1:]))
	if len(fields) < 5 {
		return fmt.Errorf("parse git raw diff: short header")
	}
	p.pending = rawDiffEntry{
		beforeOID: normalizeDiffOID(fields[2]),
		afterOID:  normalizeDiffOID(fields[3]),
	}
	code := fields[4]
	if strings.HasPrefix(code, "R") || strings.HasPrefix(code, "C") {
		p.pathStage = 2
	} else {
		p.pathStage = 1
	}
	return nil
}

func (p *rawDiffParser) finish() ([]rawDiffEntry, error) {
	if p.pathStage != 0 {
		return nil, fmt.Errorf("parse git raw diff: incomplete path record")
	}
	return p.entries, nil
}

func parseNumstatCount(raw []byte) int {
	if bytes.Equal(raw, []byte{'-'}) {
		return 0
	}
	n, _ := strconv.Atoi(string(raw))
	return n
}

type lastTouchParser struct {
	result    map[string]time.Time
	current   time.Time
	firstPath bool
}

func (p *lastTouchParser) record(record []byte) error {
	if len(record) == 0 {
		return nil
	}
	if record[0] == 0x1e {
		sec, err := strconv.ParseInt(string(record[1:]), 10, 64)
		if err != nil {
			return fmt.Errorf("parse git history timestamp: %w", err)
		}
		p.current = time.Unix(sec, 0).UTC()
		p.firstPath = true
		return nil
	}
	if p.firstPath && record[0] == '\n' {
		record = record[1:]
	}
	p.firstPath = false
	path, err := parseRepoPath(record)
	if err != nil {
		return err
	}
	if p.result == nil {
		p.result = make(map[string]time.Time)
	}
	if _, seen := p.result[path]; !seen && !p.current.IsZero() {
		p.result[path] = p.current
	}
	return nil
}

// ErrUnnamedPath reports a file name that is not UTF-8. A list of changes counts
// such a file; a request that has to address it is refused.
var ErrUnnamedPath = errors.New("a changed file has a name that is not UTF-8")

func repoPathIfNamed(raw []byte) (path string, named bool, err error) {
	path, err = parseRepoPath(raw)
	if errors.Is(err, ErrUnnamedPath) {
		return "", false, nil
	}
	return path, err == nil, err
}

func parseRepoPath(raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", fmt.Errorf("parse git path: empty path")
	}
	if !utf8.Valid(raw) {
		return "", ErrUnnamedPath
	}
	return string(raw), nil
}
