package git

import (
	"bytes"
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

type porcelainParser struct {
	branch       string
	entries      []porcelainEntry
	renameSource bool
}

func (p *porcelainParser) record(record []byte) error {
	if p.renameSource {
		from, err := parseRepoPath(record)
		if err != nil {
			return err
		}
		p.entries[len(p.entries)-1].from = from
		p.renameSource = false
		return nil
	}
	if len(record) == 0 {
		return nil
	}
	if bytes.HasPrefix(record, []byte("## ")) {
		p.branch = string(record[3:])
		return nil
	}
	if len(record) < 4 || record[2] != ' ' {
		return fmt.Errorf("parse git status: malformed porcelain record")
	}
	path, err := parseRepoPath(record[3:])
	if err != nil {
		return err
	}
	status := string(record[:2])
	p.entries = append(p.entries, porcelainEntry{status: status, path: path})
	p.renameSource = status[0] == 'R' || status[0] == 'C' || status[1] == 'R' || status[1] == 'C'
	return nil
}

func (p *porcelainParser) finish() (string, []porcelainEntry, error) {
	if p.renameSource {
		return "", nil, fmt.Errorf("parse git status: rename source missing")
	}
	return p.branch, p.entries, nil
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

func parseRepoPath(raw []byte) (string, error) {
	if len(raw) == 0 {
		return "", fmt.Errorf("parse git path: empty path")
	}
	if !utf8.Valid(raw) {
		return "", fmt.Errorf("parse git path: non-UTF-8 path is unsupported")
	}
	if bytes.IndexByte(raw, 0) >= 0 {
		return "", fmt.Errorf("parse git path: NUL byte is unsupported")
	}
	s := string(raw)
	if strings.HasPrefix(s, "/") || strings.HasPrefix(s, `\\`) {
		return "", fmt.Errorf("parse git path: absolute path %q is unsupported", s)
	}
	if len(s) >= 2 && ((s[0] >= 'a' && s[0] <= 'z') || (s[0] >= 'A' && s[0] <= 'Z')) && s[1] == ':' &&
		(len(s) == 2 || s[2] == '/' || s[2] == '\\') {
		return "", fmt.Errorf("parse git path: drive-qualified path %q is unsupported", s)
	}
	trimmed := strings.TrimSuffix(s, "/")
	if trimmed == "" {
		return "", fmt.Errorf("parse git path: empty path")
	}
	for _, seg := range strings.FieldsFunc(trimmed, func(r rune) bool { return r == '/' || r == '\\' }) {
		if seg == "." || seg == ".." {
			return "", fmt.Errorf("parse git path: unsafe path segment in %q", s)
		}
	}
	if strings.Contains(trimmed, "//") {
		return "", fmt.Errorf("parse git path: empty path segment in %q", s)
	}
	return s, nil
}
